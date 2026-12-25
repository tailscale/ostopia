// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package haiku builds a Haiku (x86_64) QCOW2 image for QEMU-based CI VMs.
//
// Haiku publishes only anyboot ISOs and its Installer is GUI-only. This
// builder boots the pinned R1/beta6 ISO in QEMU, uses QMP pixel checks and
// input events to dismiss FirstBootPrompt, open Terminal, and start sshd via a
// local HTTP bootstrap script, then installs Haiku onto the blank virtio-scsi
// disk over SSH. It then boots the installed disk to run pkgman full-sync,
// reboots so the updated kernel (with the SOCK_NONBLOCK fix) activates,
// verifies UDP read deadlines, configures password SSH, and shuts down cleanly.
package haiku

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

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
		Spec: spec,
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

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	tc.Logf("creating %s disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "qcow2", absOutput, diskSize); err != nil {
		return fmt.Errorf("creating disk image: %w", err)
	}

	if err := install(ctx, tc, tmpDir, absISO, absOutput, ramMB, cpus, pubKey, signer); err != nil {
		return fmt.Errorf("installing Haiku: %w", err)
	}
	if err := updatePackages(ctx, tc, tmpDir, absOutput, ramMB, cpus, signer); err != nil {
		return fmt.Errorf("updating Haiku packages: %w", err)
	}
	if err := configure(ctx, tc, tmpDir, absOutput, ramMB, cpus, signer); err != nil {
		return fmt.Errorf("configuring Haiku: %w", err)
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

// installScript initializes the target virtio-scsi disk as BFS, copies the
// Haiku system and home directories from the live ISO, configures SSH and
// kernel settings, and writes the BFS boot sector.
const installScript = `set -eu
DISKS=$(find /dev/disk/scsi -name raw)
DISK_COUNT=$(printf '%s\n' "$DISKS" | wc -l)
if [ "$DISK_COUNT" -ne 1 ] || [ -z "$DISKS" ]; then
	echo "expected exactly 1 SCSI raw disk, found: $DISKS" >&2
	exit 1
fi
DISK=$DISKS
echo "Installing to $DISK"

mkfs -q -t bfs -o 'block_size 4096' "$DISK" Haiku
mkdir -p /target
mount -t bfs "$DISK" /target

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
// configures the Go environment and password SSH, and shuts down cleanly.
func configure(ctx context.Context, tc *buildy.TargetContext, tmpDir, absOutput, ramMB, cpus string, signer ssh.Signer) (retErr error) {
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
