// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package haiku builds a Haiku (x86_64) QCOW2 image for CI VMs booting under
// both legacy BIOS (QEMU SeaBIOS) and UEFI (including AWS Nitro Sandboxes).
//
// Haiku publishes only anyboot ISOs and its Installer is GUI-only. This
// builder pre-initializes a GPT disk with a FAT32 EFI System Partition and a
// Haiku BFS partition, boots the pinned R1/beta6 ISO in QEMU, uses QMP pixel
// checks and input events to dismiss FirstBootPrompt, open Terminal, and start
// sshd via a local HTTP bootstrap script, then installs Haiku onto the
// virtio-scsi disk over SSH. It then boots the installed disk to run pkgman
// full-sync, reboots so the updated kernel (with the SOCK_NONBLOCK fix)
// activates, installs Nitro Sandbox PCI and VirtIO kernel add-on overrides,
// refreshes the UEFI bootloader, verifies UDP read deadlines, configures
// password SSH, verifies a clean cold boot, and compacts the final QCOW2.
package haiku

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

//go:embed nitro_pci.c
var nitroPCISource []byte

const (
	haikuVersion = "r1beta6"
	isoName      = "haiku-" + haikuVersion + "-x86_64-anyboot.iso"
	isoURL       = "https://haiku-release.cdn.haiku-os.org/" + haikuVersion + "/" + isoName
	isoSHA256    = "bb7743474fd175aea511be1799764ba054465285bbdf54c4722ca61d1fb4f5c9"

	// sshUser and sshPass are the CI guest's login credentials. Haiku is
	// single-user (uid 0 is "user").
	sshUser = "user"
	sshPass = "admin"

	// slirpHost is the host's address as seen from QEMU user networking.
	slirpHost = "10.0.2.2"

	// screenW and screenH are the dimensions of Haiku's VESA display on QEMU's
	// standard VGA.
	screenW = 1280
	screenH = 800
)

// haikuBlue is Haiku's default desktop background color (#336698).
var haikuBlue = qemubuild.RGB{R: 51, G: 102, B: 152}

var spec = image.Spec{OS: "haiku", Version: haikuVersion, Arch: "amd64"}

type builder struct{}

// New returns the builder for the Haiku x86_64 CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"haiku"} }
func (builder) Desc() string      { return "Haiku " + haikuVersion + " x86_64 QEMU guest image" }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "haiku-iso", haikuVersion)
	baseISO := filepath.Join(cacheDir, isoName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"gcc"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:   baseISO,
				URL:    isoURL,
				SHA256: isoSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, baseISO, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseISO string, vd *ostopia.VersionDir) error {
	absISO, err := filepath.Abs(baseISO)
	if err != nil {
		return err
	}
	absOutput := filepath.Join(vd.Dir, "disk.qcow2")

	tmpDir, err := os.MkdirTemp("", "haiku-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	signer, pubKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return fmt.Errorf("generating ephemeral SSH key: %w", err)
	}

	x86PCIAddon, err := buildNitroPCIAddon(tmpDir)
	if err != nil {
		return fmt.Errorf("building Haiku x86 PCI add-on: %w", err)
	}

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	diskBytes, err := parseDiskSize(diskSize)
	if err != nil {
		return fmt.Errorf("invalid disk-size %q: %w", diskSize, err)
	}
	rawDisk := filepath.Join(tmpDir, "disk.raw")
	rawFile, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	if err := rawFile.Truncate(diskBytes); err != nil {
		rawFile.Close()
		return err
	}
	if err := writeHaikuGPT(rawFile, diskBytes); err != nil {
		rawFile.Close()
		return fmt.Errorf("writing GPT partition table: %w", err)
	}
	if err := rawFile.Close(); err != nil {
		return err
	}

	work := filepath.Join(tmpDir, "work.qcow2")
	tc.Logf("creating %s GPT disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-f", "raw", "-O", "qcow2", rawDisk, work); err != nil {
		return fmt.Errorf("creating GPT disk image: %w", err)
	}
	_ = os.Remove(rawDisk)

	if err := install(ctx, tc, tmpDir, absISO, work, ramMB, cpus, pubKey, signer); err != nil {
		return fmt.Errorf("installing Haiku: %w", err)
	}
	if err := updatePackages(ctx, tc, tmpDir, work, ramMB, cpus, signer); err != nil {
		return fmt.Errorf("updating Haiku packages: %w", err)
	}
	if err := configure(ctx, tc, tmpDir, work, ramMB, cpus, x86PCIAddon, signer); err != nil {
		return fmt.Errorf("configuring Haiku: %w", err)
	}
	if err := verify(ctx, tc, tmpDir, work, ramMB, cpus); err != nil {
		return fmt.Errorf("verifying Haiku: %w", err)
	}

	tc.Logf("compacting final QCOW2 image...")
	if err := qemubuild.CompactQCOW2(ctx, tc, work, absOutput); err != nil {
		return fmt.Errorf("compacting QCOW2 image: %w", err)
	}

	if fi, err := os.Stat(absOutput); err == nil {
		tc.Logf("done: %s (%s)", absOutput, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

// install boots the live ISO, uses QMP to open Terminal and start sshd,
// installs Haiku onto the target disk over SSH, and shuts down cleanly.
func install(ctx context.Context, tc *buildy.TargetContext, tmpDir, absISO, absOutput, ramMB, cpus, pubKey string, signer ssh.Signer) error {
	// Serve a tiny bootstrap script to the live ISO over QEMU user networking.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	httpPort := ln.Addr().(*net.TCPAddr).Port
	bootstrapScript := fmt.Sprintf(`#!/bin/sh
set -e
mkdir -p /boot/home/config/settings/ssh
printf '%%s\n' %q > /boot/home/config/settings/ssh/authorized_keys
ssh-keygen -A
/boot/system/bin/sshd -D &
`, strings.TrimSpace(pubKey))
	mux := http.NewServeMux()
	mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
		tc.Logf("http: %s %s", r.Method, r.URL)
		_, _ = io.WriteString(w, bootstrapScript)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	qmpSock := filepath.Join(tmpDir, "qmp.sock")
	ppmPath := filepath.Join(tmpDir, "screen.ppm")
	serialLog := filepath.Join(tmpDir, "install-serial.log")

	tc.Logf("booting Haiku live ISO...")
	args := []string{
		"-name", "haiku-install",
		"-machine", qemu.Machine,
		"-machine", "vmport=off",
		"-cpu", qemu.CPU + ",enforce",
		"-nodefaults",
		"-smp", cpus,
		"-m", ramMB,
		"-device", "virtio-scsi-pci,id=scsi0",
		"-drive", fmt.Sprintf("file=%s,if=none,id=hd0,format=qcow2,cache=writeback", absOutput),
		"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
		"-drive", fmt.Sprintf("file=%s,if=none,id=cd0,format=raw,readonly=on", absISO),
		"-device", "ide-cd,drive=cd0,bootindex=1",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-net-pci,netdev=net0",
		"-device", "VGA",
		"-device", "qemu-xhci",
		"-device", "usb-tablet",
		"-device", "usb-kbd",
		"-display", "none",
		"-qmp", fmt.Sprintf("unix:%s,server=on,wait=off", qmpSock),
		"-serial", "file:" + serialLog,
	}
	vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	killed := false
	killVM := func() {
		if !killed {
			killed = true
			vm.Kill()
		}
	}
	defer killVM()

	q, err := qemubuild.DialQMP(qmpSock, vm.Done)
	if err != nil {
		return fmt.Errorf("connecting to QMP: %w", err)
	}
	defer q.Close()

	// Step 1: Wait for FirstBootPrompt (blue background and yellow window tab).
	if err := q.WaitScreen(ppmPath, "FirstBootPrompt", 3*time.Minute, vm.Done, tc.Logf, func(img qemubuild.PPMImage) bool {
		if img.W != screenW || img.H != screenH {
			return false
		}
		tab := img.At(350, 170)
		return img.At(10, 10).Near(haikuBlue, 5) && tab.R > 200 && tab.G > 150 && tab.B < 100
	}); err != nil {
		return err
	}
	// "Try Haiku" is the default button on FirstBootPrompt.
	if err := q.SendKey("ret"); err != nil {
		return fmt.Errorf("sending Enter to FirstBootPrompt: %w", err)
	}

	// Step 2: Wait for Desktop (center is Haiku blue, top-right Deskbar is grey).
	if err := q.WaitScreen(ppmPath, "Desktop", 2*time.Minute, vm.Done, tc.Logf, func(img qemubuild.PPMImage) bool {
		if img.W != screenW || img.H != screenH {
			return false
		}
		return img.At(600, 350).Near(haikuBlue, 5) && !img.At(1200, 12).Near(haikuBlue, 10)
	}); err != nil {
		return err
	}

	// Step 3: Click the Haiku leaf in Deskbar to open its menu.
	if err := q.Click(1210, 12, screenW, screenH); err != nil {
		return fmt.Errorf("clicking Deskbar leaf: %w", err)
	}
	if err := q.WaitScreen(ppmPath, "Deskbar menu", 30*time.Second, vm.Done, tc.Logf, func(img qemubuild.PPMImage) bool {
		return !img.At(1050, 225).Near(haikuBlue, 10)
	}); err != nil {
		return err
	}

	// Step 4: Hover over Applications to open its submenu.
	if err := q.Move(1050, 225, screenW, screenH); err != nil {
		return fmt.Errorf("hovering Applications: %w", err)
	}
	if err := q.WaitScreen(ppmPath, "Applications submenu", 30*time.Second, vm.Done, tc.Logf, func(img qemubuild.PPMImage) bool {
		return !img.At(900, 726).Near(haikuBlue, 10)
	}); err != nil {
		return err
	}

	// Step 5: Click Terminal in the Applications submenu.
	if err := q.Click(900, 726, screenW, screenH); err != nil {
		return fmt.Errorf("clicking Terminal: %w", err)
	}
	if err := q.WaitScreen(ppmPath, "Terminal window", 30*time.Second, vm.Done, tc.Logf, func(img qemubuild.PPMImage) bool {
		return img.At(300, 300).Near(qemubuild.RGB{R: 255, G: 255, B: 255}, 5)
	}); err != nil {
		return err
	}
	time.Sleep(time.Second)

	// Step 6: Fetch and run the sshd bootstrap script. Avoid quotes and dead
	// keys because FirstBootPrompt defaults to US-International.
	bootstrapCmd := fmt.Sprintf("until curl -fsSL %s:%d/b|sh;do sleep 1;done\n", slirpHost, httpPort)
	tc.Logf("qmp: typing bootstrap command")
	if err := q.TypeASCII(bootstrapCmd); err != nil {
		return fmt.Errorf("typing bootstrap command: %w", err)
	}

	sc, err := waitForSSHKey(ctx, fmt.Sprintf("127.0.0.1:%d", sshPort), sshUser, signer, 3*time.Minute, vm.Done, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available on live ISO: %w", err)
	}

	tc.Logf("installing Haiku onto target disk over SSH...")
	if err := qemubuild.SSHRun(sc, installScript, tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("install script failed: %w", err)
	}

	tc.Logf("shutting down live ISO VM...")
	_ = qemubuild.SSHRun(sc, "shutdown", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("QEMU exited with error: %v", err)
	}
	killed = true
	return nil
}

// installScript formats the GPT disk's EFI System Partition (FAT32 with
// haiku_loader.efi as \EFI\BOOT\BOOTX64.EFI) and Haiku BFS partition, copies
// the system and home directories from the live ISO, configures SSH and kernel
// settings, and writes both the BFS boot sector and GPT-aware MBR boot code.
const installScript = `set -eu
DISKS=$(find /dev/disk/scsi -name raw)
DISK_COUNT=$(printf '%s\n' "$DISKS" | wc -l)
if [ "$DISK_COUNT" -ne 1 ] || [ -z "$DISKS" ]; then
	echo "expected exactly 1 SCSI raw disk, found: $DISKS" >&2
	exit 1
fi
DISK=$DISKS
PART_DIR=${DISK%/raw}
ESP_PART="$PART_DIR/0"
BFS_PART="$PART_DIR/1"
echo "Installing to $DISK (ESP=$ESP_PART, BFS=$BFS_PART)"

mkfs -q -t fat "$ESP_PART" EFI
mkdir -p /esp
mount -t fat "$ESP_PART" /esp
mkdir -p /esp/EFI/BOOT
cp /boot/system/data/platform_loaders/haiku_loader.efi /esp/EFI/BOOT/BOOTX64.EFI
sync
unmount /esp

mkfs -q -t bfs -o 'block_size 4096' "$BFS_PART" Haiku
mkdir -p /target
mount -t bfs "$BFS_PART" /target

mkdir -p /target/system/packages /target/home/config
copyattr -d -r /boot/system/packages/*.hpkg /target/system/packages/
for d in cache non-packaged settings var; do
	copyattr -d -r "/boot/system/$d" /target/system/
done
rm -f /target/system/var/swap /target/system/var/log/syslog*
rm -rf /target/system/cache/tmp/*

for d in Desktop mail; do
	copyattr -d -r "/boot/home/$d" /target/home/
done
rm -f /target/home/Desktop/Installer
for d in cache non-packaged packages settings var; do
	copyattr -d -r "/boot/home/config/$d" /target/home/config/
done

# Configure SSH for CI guestlet access (uid 0 "user" with password auth).
printf '\nPermitRootLogin yes\nUseDNS no\n' >> /target/system/settings/ssh/sshd_config

# Use plain US keymap (no dead keys) and a predictable hostname.
cp /boot/system/data/Keymaps/US /target/home/config/settings/Key_map
echo haiku-ci > /target/system/settings/network/hostname

# Enable COM1 serial debug output so ciguestlet logs boot progress.
sed -i 's/^serial_debug_output false/serial_debug_output true/' /target/home/config/settings/kernel/drivers/kernel

# Disable virtual memory so Haiku does not create a multi-GB swap file on boot.
printf 'vm off\n' > /target/home/config/settings/kernel/drivers/virtual_memory

makebootable /target
echo yes | writembr "$DISK"
sync
unmount /target
`

// startInstalledQEMU boots the installed Haiku disk image with SSH forwarded
// to sshPort.
func startInstalledQEMU(ctx context.Context, tc *buildy.TargetContext, name, absOutput, ramMB, cpus, serialLog string, sshPort int, noReboot bool) (*qemubuild.VM, error) {
	args := []string{
		"-name", name,
		"-machine", qemu.Machine,
		"-machine", "vmport=off",
		"-cpu", qemu.CPU + ",enforce",
		"-nodefaults",
		"-smp", cpus,
		"-m", ramMB,
		"-device", "virtio-scsi-pci,id=scsi0",
		"-drive", fmt.Sprintf("file=%s,if=none,id=hd0,format=qcow2,cache=writeback", absOutput),
		"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-net-pci,netdev=net0",
		"-device", "VGA",
		"-device", "virtio-rng-pci",
		"-device", "qemu-xhci",
		"-device", "usb-tablet",
		"-device", "usb-kbd",
		"-serial", "file:" + serialLog,
		"-display", "none",
	}
	if noReboot {
		args = append(args, "-no-reboot")
	}
	return qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, "", tc.Output(), tc.Logf)
}

// logSerialTail logs the last 40 lines of serialLog when an installed Haiku
// boot fails.
func logSerialTail(serialLog string, logf func(string, ...any)) {
	b, err := os.ReadFile(serialLog)
	if err != nil || len(b) == 0 {
		return
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	logf("Console (last %d lines):\n%s", len(lines), strings.Join(lines, "\n"))
}

// updatePackages boots the installed system, updates all R1/beta6 packages
// (pulling in the SOCK_NONBLOCK kernel fix), installs golang/git/rsync, and
// reboots so the updated kernel activates.
func updatePackages(ctx context.Context, tc *buildy.TargetContext, tmpDir, absOutput, ramMB, cpus string, signer ssh.Signer) (retErr error) {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "update-serial.log")
	tc.Logf("booting installed Haiku to update packages...")
	vm, err := startInstalledQEMU(ctx, tc, "haiku-update", absOutput, ramMB, cpus, serialLog, sshPort, true)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			vm.Kill()
			logSerialTail(serialLog, tc.Logf)
		}
	}()

	sc, err := waitForSSHKey(ctx, fmt.Sprintf("127.0.0.1:%d", sshPort), sshUser, signer, 5*time.Minute, vm.Done, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available: %w", err)
	}

	updateCmds := []string{
		"uname -a",
		"pkgman refresh",
		"pkgman full-sync -y",
		"pkgman install -y golang git rsync",
	}
	for _, c := range updateCmds {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			return fmt.Errorf("update command %q failed: %w", c, err)
		}
	}

	tc.Logf("rebooting VM to activate updated packages...")
	_ = qemubuild.SSHRun(sc, "sync && shutdown -r", tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("QEMU exited with error: %v", err)
	}
	return nil
}

// configure boots the updated system, verifies the SOCK_NONBLOCK fix,
// installs the Nitro Sandbox PCI and VirtIO kernel add-on overrides, refreshes
// the UEFI bootloader on the EFI System Partition, configures the Go
// environment and password SSH, and shuts down cleanly.
func configure(ctx context.Context, tc *buildy.TargetContext, tmpDir, absOutput, ramMB, cpus string, x86PCIAddon []byte, signer ssh.Signer) (retErr error) {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "configure-serial.log")
	tc.Logf("booting updated Haiku for final configuration...")
	vm, err := startInstalledQEMU(ctx, tc, "haiku-configure", absOutput, ramMB, cpus, serialLog, sshPort, false)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			vm.Kill()
			logSerialTail(serialLog, tc.Logf)
		}
	}()

	sc, err := waitForSSHKey(ctx, fmt.Sprintf("127.0.0.1:%d", sshPort), sshUser, signer, 5*time.Minute, vm.Done, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available after reboot: %w", err)
	}

	origVirtioPCI, err := sshRead(sc, "/boot/system/add-ons/kernel/busses/virtio/virtio_pci")
	if err != nil {
		sc.Close()
		return fmt.Errorf("reading guest virtio_pci add-on: %w", err)
	}
	patchedVirtioPCI, err := patchVirtioPCI32BitMMIO(origVirtioPCI)
	if err != nil {
		sc.Close()
		return fmt.Errorf("patching virtio_pci add-on: %w", err)
	}

	if err := qemubuild.SSHRun(sc, "mkdir -p "+
		"/boot/home/config/non-packaged/add-ons/kernel/busses/pci "+
		"/boot/home/config/non-packaged/add-ons/kernel/busses/virtio "+
		"/boot/home/config/non-packaged/add-ons/kernel/boot", tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("creating non-packaged kernel add-on dirs: %w", err)
	}
	for _, dst := range []string{
		"/boot/home/config/non-packaged/add-ons/kernel/busses/pci/x86",
		"/boot/home/config/non-packaged/add-ons/kernel/boot/x86",
	} {
		if err := qemubuild.SSHWrite(sc, x86PCIAddon, dst); err != nil {
			sc.Close()
			return fmt.Errorf("writing %s: %w", dst, err)
		}
	}
	for _, dst := range []string{
		"/boot/home/config/non-packaged/add-ons/kernel/busses/virtio/virtio_pci",
		"/boot/home/config/non-packaged/add-ons/kernel/boot/virtio_pci",
	} {
		if err := qemubuild.SSHWrite(sc, patchedVirtioPCI, dst); err != nil {
			sc.Close()
			return fmt.Errorf("writing %s: %w", dst, err)
		}
	}

	if err := qemubuild.SSHWrite(sc, []byte(deadlineTestGo), "/tmp/deadline_check.go"); err != nil {
		sc.Close()
		return fmt.Errorf("writing deadline check: %w", err)
	}

	// Upstream Go publishes no Haiku toolchains, so always use HaikuPorts' go.
	const goEnvScript = "export GOTOOLCHAIN=local\n"
	if err := qemubuild.SSHWrite(sc, []byte(goEnvScript), "/boot/system/settings/etc/profile.d/go.sh"); err != nil {
		sc.Close()
		return fmt.Errorf("writing profile.d/go.sh: %w", err)
	}
	if err := qemubuild.SSHWrite(sc, []byte(goEnvScript), "/boot/home/config/settings/boot/UserSetupEnvironment"); err != nil {
		sc.Close()
		return fmt.Errorf("writing UserSetupEnvironment: %w", err)
	}

	setupCmds := []string{
		"chmod 0755 " +
			"/boot/home/config/non-packaged/add-ons/kernel/busses/pci/x86 " +
			"/boot/home/config/non-packaged/add-ons/kernel/boot/x86 " +
			"/boot/home/config/non-packaged/add-ons/kernel/busses/virtio/virtio_pci " +
			"/boot/home/config/non-packaged/add-ons/kernel/boot/virtio_pci",
		// Refresh \EFI\BOOT\BOOTX64.EFI on the ESP from the updated package set.
		// This removes the existing file first because haiku_loader.efi is 0444,
		// which maps to FAT read-only.
		`DISK=$(find /dev/disk/scsi -name raw) && ESP="${DISK%/raw}/0" && mkdir -p /esp && mount -t fat "$ESP" /esp && mkdir -p /esp/EFI/BOOT && rm -f /esp/EFI/BOOT/BOOTX64.EFI && cp /boot/system/data/platform_loaders/haiku_loader.efi /esp/EFI/BOOT/BOOTX64.EFI && sync && unmount /esp && rmdir /esp`,
		"uname -a",
		"go version",
		// Confirm the SOCK_NONBLOCK kernel fix: UDP read deadlines must fire.
		// Build first so cold stdlib compilation does not race the runtime timeout.
		"GOTOOLCHAIN=local go build -o /tmp/deadline_check /tmp/deadline_check.go && timeout 10 /tmp/deadline_check",
		"rm -f /tmp/deadline_check /tmp/deadline_check.go",
		// Confirm swap is disabled and timezone is UTC/GMT.
		"test ! -e /boot/system/var/swap",
		"date",
		// Remove old package activation backups and temporary files.
		"rm -rf /boot/system/packages/administrative/state_* /boot/system/cache/tmp/* /boot/system/var/log/syslog*",
	}
	for _, c := range setupCmds {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			return fmt.Errorf("setup command %q failed: %w", c, err)
		}
	}

	tc.Logf("setting %q password...", sshUser)
	if err := setPasswordOverPTY(sc, sshPass); err != nil {
		sc.Close()
		return fmt.Errorf("setting password: %w", err)
	}

	// Remove the ephemeral build key so the image matches other CI guests.
	if err := qemubuild.SSHRun(sc, "rm -f /boot/home/config/settings/ssh/authorized_keys", tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("removing ephemeral authorized_keys: %w", err)
	}
	sc.Close()

	// Verify password login works as ciguestlet will connect.
	tc.Logf("verifying password SSH login...")
	pwSC, err := waitForSSHPassword(ctx, fmt.Sprintf("127.0.0.1:%d", sshPort), sshUser, sshPass, time.Minute, vm.Done, tc.Logf)
	if err != nil {
		return fmt.Errorf("password SSH login failed: %w", err)
	}
	if err := qemubuild.SSHRun(pwSC, `bash -lc 'go version && echo "GOTOOLCHAIN=$GOTOOLCHAIN"'`, tc.Logf); err != nil {
		pwSC.Close()
		return fmt.Errorf("verifying login shell environment: %w", err)
	}

	tc.Logf("shutting down VM...")
	_ = qemubuild.SSHRun(pwSC, "sync && shutdown", tc.Logf)
	pwSC.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("QEMU exited with error: %v", err)
	}
	return nil
}

// verify cold-boots the configured disk image to confirm the GPT BIOS boot
// path, custom kernel add-ons, and password SSH all work together.
func verify(ctx context.Context, tc *buildy.TargetContext, tmpDir, work, ramMB, cpus string) (retErr error) {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "verify-serial.log")
	tc.Logf("booting final Haiku image to verify...")
	start := time.Now()
	vm, err := startInstalledQEMU(ctx, tc, "haiku-verify", work, ramMB, cpus, serialLog, sshPort, false)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			vm.Kill()
			logSerialTail(serialLog, tc.Logf)
		}
	}()

	sc, err := waitForSSHPassword(ctx, fmt.Sprintf("127.0.0.1:%d", sshPort), sshUser, sshPass, 5*time.Minute, vm.Done, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available on final verification boot: %w", err)
	}
	tc.Logf("SSH ready after %v", time.Since(start).Round(time.Millisecond))
	if err := qemubuild.SSHRun(sc, `bash -lc 'uname -a && go version && df -h /boot'`, tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("verification command failed: %w", err)
	}
	_ = qemubuild.SSHRun(sc, "rm -f /boot/system/var/log/syslog* && sync && shutdown", tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("QEMU exited with error: %v", err)
	}
	return nil
}

// deadlineTestGo verifies that UDP read deadlines fire on Haiku, which failed
// before Haiku commit 99fee83ce1 (hrev59866+101) fixed SOCK_NONBLOCK.
const deadlineTestGo = `package main

import (
	"fmt"
	"net"
	"os"
	"time"
)

func main() {
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer c.Close()
	if err := c.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	t0 := time.Now()
	_, _, err = c.ReadFrom(make([]byte, 64))
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		fmt.Fprintf(os.Stderr, "expected timeout error, got %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("UDP read deadline fired in %v\n", time.Since(t0).Round(time.Millisecond))
}
`

func waitForSSHKey(ctx context.Context, addr, user string, signer ssh.Signer, timeout time.Duration, qemuDone <-chan error, logf func(string, ...any)) (*ssh.Client, error) {
	return waitForSSH(ctx, addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}, timeout, qemuDone, logf)
}

func waitForSSHPassword(ctx context.Context, addr, user, pass string, timeout time.Duration, qemuDone <-chan error, logf func(string, ...any)) (*ssh.Client, error) {
	return waitForSSH(ctx, addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.Password(pass)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}, timeout, qemuDone, logf)
}

func waitForSSH(ctx context.Context, addr string, cfg *ssh.ClientConfig, timeout time.Duration, qemuDone <-chan error, logf func(string, ...any)) (*ssh.Client, error) {
	if logf != nil {
		logf("waiting for SSH at %s...", addr)
	}
	deadline := time.Now().Add(timeout)
	var err error
	for time.Now().Before(deadline) {
		select {
		case qerr := <-qemuDone:
			return nil, fmt.Errorf("QEMU exited while waiting for SSH: %v", qerr)
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		var sc *ssh.Client
		sc, err = ssh.Dial("tcp", addr, cfg)
		if err == nil {
			if logf != nil {
				logf("SSH connected")
			}
			return sc, nil
		}
		select {
		case qerr := <-qemuDone:
			return nil, fmt.Errorf("QEMU exited while waiting for SSH: %v", qerr)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("not available after %v: %w", timeout, err)
}

// setPasswordOverPTY runs Haiku's interactive passwd(1) over an SSH PTY to set
// the current user's password to pass.
func setPasswordOverPTY(sc *ssh.Client, pass string) error {
	sess, err := sc.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	if err := sess.RequestPty("vt100", 24, 80, ssh.TerminalModes{}); err != nil {
		return fmt.Errorf("RequestPty: %w", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return err
	}
	if err := sess.Start("passwd"); err != nil {
		return fmt.Errorf("starting passwd: %w", err)
	}
	// Read until each password prompt's ':' and send the password twice.
	readUntilColon := func() error {
		var buf [1]byte
		for {
			_, err := stdout.Read(buf[:])
			if err != nil {
				return err
			}
			if buf[0] == ':' {
				return nil
			}
		}
	}
	for range 2 {
		if err := readUntilColon(); err != nil {
			return fmt.Errorf("waiting for passwd prompt: %w", err)
		}
		if _, err := io.WriteString(stdin, pass+"\n"); err != nil {
			return err
		}
	}
	// Drain remaining output so passwd exits cleanly.
	_, _ = io.Copy(io.Discard, stdout)
	return sess.Wait()
}

// sshRead reads guest file src over a single SSH session.
func sshRead(sc *ssh.Client, src string) ([]byte, error) {
	sess, err := sc.NewSession()
	if err != nil {
		return nil, fmt.Errorf("creating session: %w", err)
	}
	defer sess.Close()
	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr
	if err := sess.Run("cat " + src); err != nil {
		return nil, errors.Join(err, errors.New(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// buildNitroPCIAddon compiles nitro_pci.c into a freestanding x86_64 Haiku
// kernel add-on ELF shared object using the host C compiler.
func buildNitroPCIAddon(tmpDir string) ([]byte, error) {
	const kernelStub = `
void dprintf(const char *fmt, ...);
void dprintf(const char *fmt, ...) { (void)fmt; }
void acquire_spinlock(volatile int *lock);
void acquire_spinlock(volatile int *lock) { (void)lock; }
int strcmp(const char *a, const char *b);
int strcmp(const char *a, const char *b) { (void)a; (void)b; return 0; }
int _Z19ioapic_routing_initv(void);
int _Z19ioapic_routing_initv(void) { return 0; }
`
	const kernelVer = `
KERNEL_BASE {
global:
    dprintf;
    acquire_spinlock;
    strcmp;
    _Z19ioapic_routing_initv;
};
`
	stubC := filepath.Join(tmpDir, "haiku_kernel_stub.c")
	verScript := filepath.Join(tmpDir, "haiku_kernel.ver")
	stubSO := filepath.Join(tmpDir, "haiku_kernel.so")
	pciC := filepath.Join(tmpDir, "nitro_pci.c")
	pciOut := filepath.Join(tmpDir, "x86_pci")

	if err := os.WriteFile(stubC, []byte(kernelStub), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(verScript, []byte(kernelVer), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(pciC, nitroPCISource, 0o600); err != nil {
		return nil, err
	}

	buildStub := exec.Command("gcc",
		"-shared", "-nostdlib", "-fPIC",
		"-Wl,--soname,objects/haiku/x86_64/release/system/kernel/kernel.so",
		"-Wl,--version-script,"+verScript,
		"-o", stubSO, stubC,
	)
	if out, err := buildStub.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("linking kernel.so stub: %w: %s", err, bytes.TrimSpace(out))
	}

	// Haiku's bootloader ELFLoader expects SysV DT_HASH and exactly two PT_LOAD
	// segments (one executable text+rodata segment and one writable data segment).
	buildAddon := exec.Command("gcc",
		"-shared", "-nostdlib", "-fPIC", "-O2",
		"-Wall", "-Wextra", "-Werror",
		"-mno-avx", "-mno-sse2", "-msse",
		"-fno-asynchronous-unwind-tables",
		"-fcf-protection=none",
		"-Wl,--hash-style=sysv",
		"-Wl,-z,noseparate-code",
		"-Wl,-z,norelro",
		"-Wl,--build-id=none",
		"-Wl,-soname,x86",
		"-o", pciOut, pciC, stubSO,
	)
	if out, err := buildAddon.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("compiling nitro_pci.c: %w: %s", err, bytes.TrimSpace(out))
	}
	return os.ReadFile(pciOut)
}

// virtioPCISetupQueueOrig is the 41-byte sequence in Haiku's x86_64 virtio_pci
// setup_queue() that writes 64-bit queue_desc (+0x20), queue_driver (+0x28),
// and queue_device (+0x30) fields using single 8-byte MOVQ MMIO instructions.
var virtioPCISetupQueueOrig = []byte{
	0x48, 0x8b, 0x57, 0x38, // mov rdx, [rdi+0x38]
	0x4c, 0x89, 0x62, 0x20, // mov [rdx+0x20], r12
	0x48, 0x8b, 0x57, 0x38, // mov rdx, [rdi+0x38]
	0x48, 0x89, 0x4a, 0x28, // mov [rdx+0x28], rcx
	0x48, 0x8b, 0x57, 0x38, // mov rdx, [rdi+0x38]
	0xb9, 0x01, 0x00, 0x00, 0x00, // mov ecx, 1
	0x4c, 0x89, 0x42, 0x30, // mov [rdx+0x30], r8
	0x48, 0x8b, 0x57, 0x38, // mov rdx, [rdi+0x38]
	0x66, 0x89, 0x4a, 0x1c, // mov [rdx+0x1c], cx
	0x48, 0x8b, 0x57, 0x38, // mov rdx, [rdi+0x38]
}

// virtioPCISetupQueueRepl replaces virtioPCISetupQueueOrig with pairs of 32-bit
// MOVL MMIO writes (per VirtIO 1.0 section 4.1.3.1), since AWS Nitro Sandboxes
// reject 8-byte MMIO accesses on virtio_pci_common_cfg.
var virtioPCISetupQueueRepl = []byte{
	0x44, 0x89, 0x62, 0x20, // mov [rdx+0x20], r12d
	0x49, 0xc1, 0xec, 0x20, // shr r12, 32
	0x44, 0x89, 0x62, 0x24, // mov [rdx+0x24], r12d
	0x89, 0x4a, 0x28, // mov [rdx+0x28], ecx
	0x48, 0xc1, 0xe9, 0x20, // shr rcx, 32
	0x89, 0x4a, 0x2c, // mov [rdx+0x2c], ecx
	0x44, 0x89, 0x42, 0x30, // mov [rdx+0x30], r8d
	0x49, 0xc1, 0xe8, 0x20, // shr r8, 32
	0x44, 0x89, 0x42, 0x34, // mov [rdx+0x34], r8d
	0x66, 0xc7, 0x42, 0x1c, 0x01, 0x00, // mov word ptr [rdx+0x1c], 1
	0x90, // nop
}

// patchVirtioPCI32BitMMIO splits 64-bit MMIO writes in Haiku's virtio_pci
// setup_queue() into 32-bit low/high pairs.
func patchVirtioPCI32BitMMIO(src []byte) ([]byte, error) {
	if len(virtioPCISetupQueueOrig) != len(virtioPCISetupQueueRepl) {
		return nil, errors.New("internal error: virtio_pci patch length mismatch")
	}
	if n := bytes.Count(src, virtioPCISetupQueueOrig); n != 1 {
		return nil, fmt.Errorf("expected 1 match for virtio_pci setup_queue MMIO sequence, got %d", n)
	}
	out := bytes.Clone(src)
	off := bytes.Index(out, virtioPCISetupQueueOrig)
	copy(out[off:], virtioPCISetupQueueRepl)
	return out, nil
}

// parseDiskSize parses a byte size with an optional K, M, or G suffix.
func parseDiskSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty size")
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'G', 'g':
		mult = 1 << 30
		s = s[:len(s)-1]
	case 'M', 'm':
		mult = 1 << 20
		s = s[:len(s)-1]
	case 'K', 'k':
		mult = 1 << 10
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n * mult, nil
}

// gptGUIDESP and gptGUIDHaikuBFS are the mixed-endian GPT partition type GUIDs
// for an EFI System Partition (C12A7328-F81F-11D2-BA4B-00A0C93EC93B) and a
// Haiku BFS partition (42465331-3BA3-10F1-802A-4861696B7521).
var (
	gptGUIDESP      = [16]byte{0x28, 0x73, 0x2a, 0xc1, 0x1f, 0xf8, 0xd2, 0x11, 0xba, 0x4b, 0x00, 0xa0, 0xc9, 0x3e, 0xc9, 0x3b}
	gptGUIDHaikuBFS = [16]byte{0x31, 0x53, 0x46, 0x42, 0xa3, 0x3b, 0xf1, 0x10, 0x80, 0x2a, 0x48, 0x61, 0x69, 0x6b, 0x75, 0x21}
)

// writeHaikuGPT writes a protective MBR plus primary and backup GPT headers
// with a 64 MiB EFI System Partition followed by a Haiku BFS partition.
func writeHaikuGPT(w io.WriterAt, totalBytes int64) error {
	const (
		sectorSize = 512
		minBytes   = 128 << 20
		espStart   = 2048
		espSectors = (64 << 20) / sectorSize
		espEnd     = espStart + espSectors - 1
		bfsStart   = espEnd + 1
	)
	if totalBytes < minBytes || totalBytes%sectorSize != 0 {
		return fmt.Errorf("disk size %d must be at least %d and a multiple of %d", totalBytes, minBytes, sectorSize)
	}
	totalLBAs := uint64(totalBytes / sectorSize)
	firstUsable := uint64(34)
	lastUsable := totalLBAs - 34
	bfsEnd := ((lastUsable + 1) &^ 7) - 1
	if bfsEnd <= bfsStart {
		return fmt.Errorf("disk too small for BFS partition: bfsStart=%d bfsEnd=%d", bfsStart, bfsEnd)
	}

	var mbr [sectorSize]byte
	mbr[446+2] = 0x02 // CHS start sector
	mbr[446+4] = 0xee // GPT protective partition
	mbr[446+5] = 0xff
	mbr[446+6] = 0xff
	mbr[446+7] = 0xff
	binary.LittleEndian.PutUint32(mbr[446+8:], 1)
	pmbrSectors := totalLBAs - 1
	if pmbrSectors > 0xffffffff {
		pmbrSectors = 0xffffffff
	}
	binary.LittleEndian.PutUint32(mbr[446+12:], uint32(pmbrSectors))
	mbr[510] = 0x55
	mbr[511] = 0xaa
	if _, err := w.WriteAt(mbr[:], 0); err != nil {
		return err
	}

	newGUID := func() ([16]byte, error) {
		var g [16]byte
		if _, err := rand.Read(g[:]); err != nil {
			return g, err
		}
		g[6] = (g[6] & 0x0f) | 0x40
		g[8] = (g[8] & 0x3f) | 0x80
		return g, nil
	}
	diskGUID, err := newGUID()
	if err != nil {
		return err
	}
	espPartGUID, err := newGUID()
	if err != nil {
		return err
	}
	bfsPartGUID, err := newGUID()
	if err != nil {
		return err
	}

	const numEntries = 128
	const entrySize = 128
	entries := make([]byte, numEntries*entrySize)
	putEntry := func(idx int, typeGUID, partGUID [16]byte, startLBA, endLBA uint64, name string) {
		ent := entries[idx*entrySize : (idx+1)*entrySize]
		copy(ent[0:16], typeGUID[:])
		copy(ent[16:32], partGUID[:])
		binary.LittleEndian.PutUint64(ent[32:40], startLBA)
		binary.LittleEndian.PutUint64(ent[40:48], endLBA)
		for i, u := range utf16.Encode([]rune(name)) {
			if 56+i*2+2 > entrySize {
				break
			}
			binary.LittleEndian.PutUint16(ent[56+i*2:], u)
		}
	}
	putEntry(0, gptGUIDESP, espPartGUID, espStart, espEnd, "EFI System")
	putEntry(1, gptGUIDHaikuBFS, bfsPartGUID, bfsStart, bfsEnd, "Haiku")
	entriesCRC := crc32.ChecksumIEEE(entries)

	makeHeader := func(myLBA, altLBA, entriesLBA uint64) [sectorSize]byte {
		var hdr [sectorSize]byte
		copy(hdr[0:8], "EFI PART")
		binary.LittleEndian.PutUint32(hdr[8:12], 0x00010000)
		binary.LittleEndian.PutUint32(hdr[12:16], 92)
		binary.LittleEndian.PutUint64(hdr[24:32], myLBA)
		binary.LittleEndian.PutUint64(hdr[32:40], altLBA)
		binary.LittleEndian.PutUint64(hdr[40:48], firstUsable)
		binary.LittleEndian.PutUint64(hdr[48:56], lastUsable)
		copy(hdr[56:72], diskGUID[:])
		binary.LittleEndian.PutUint64(hdr[72:80], entriesLBA)
		binary.LittleEndian.PutUint32(hdr[80:84], numEntries)
		binary.LittleEndian.PutUint32(hdr[84:88], entrySize)
		binary.LittleEndian.PutUint32(hdr[88:92], entriesCRC)
		binary.LittleEndian.PutUint32(hdr[16:20], crc32.ChecksumIEEE(hdr[:92]))
		return hdr
	}

	priHdr := makeHeader(1, totalLBAs-1, 2)
	if _, err := w.WriteAt(priHdr[:], sectorSize); err != nil {
		return err
	}
	if _, err := w.WriteAt(entries, 2*sectorSize); err != nil {
		return err
	}
	backupEntriesLBA := totalLBAs - 33
	if _, err := w.WriteAt(entries, int64(backupEntriesLBA)*sectorSize); err != nil {
		return err
	}
	altHdr := makeHeader(totalLBAs-1, 1, backupEntriesLBA)
	if _, err := w.WriteAt(altHdr[:], int64(totalLBAs-1)*sectorSize); err != nil {
		return err
	}
	return nil
}
