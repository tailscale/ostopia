// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package guix builds GNU Guix System QCOW2 images (amd64 and arm64) by
// booting Guix's official VM image, reconfiguring it declaratively via
// "guix system reconfigure /etc/config.scm" (Shepherd + dhcpcd + nscd +
// OpenSSH + serial console + dev packages + cigocacher), garbage-collecting
// the old desktop generation, and verifying headless SSH boot.
package guix

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	guixVersion     = "1.5.0"
	imgNameAMD64    = "guix-system-vm-image-" + guixVersion + ".x86_64-linux.qcow2"
	imgSHA256AMD64  = "3f4ee9039d0c72a360d2fa3e936cb0230155cfb8ed30b3656782d18aebeb7fea"
	imgNameARM64    = "guix-system-vm-image-" + guixVersion + ".aarch64-linux.qcow2"
	imgSHA256ARM64  = "5af764b7f5e60ab3c51d760c91ae981e08613b33b59697725ba9284b446c9bf4"
	imgURLBase      = "https://ftp.gnu.org/gnu/guix/"
	user            = "guix"
	password        = "admin"
	stage1Marker    = "OSTOPIA_GUIX_STAGE1"
	setupDoneMarker = "OSTOPIA_GUIX_DONE"
	setupFailMarker = "OSTOPIA_GUIX_FAIL"
)

type builder struct {
	arch string
}

// New returns the builder for the GNU Guix amd64 guest image.
func New() ostopia.Builder { return builder{arch: "amd64"} }

// NewARM64 returns the builder for the GNU Guix arm64 guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64"} }

func (b builder) Spec() image.Spec {
	return image.Spec{OS: "linux", Distro: "guix", Version: guixVersion, Arch: b.arch}
}

func (b builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"guix-arm64", "guix-" + guixVersion + "-arm64"}
	}
	return []string{"guix", "guix-" + guixVersion}
}

func (b builder) Desc() string {
	return "GNU Guix " + guixVersion
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	imgName, imgSHA := imgNameAMD64, imgSHA256AMD64
	if b.arch == "arm64" {
		imgName, imgSHA = imgNameARM64, imgSHA256ARM64
	}
	baseImg := filepath.Join(cfg.CacheRoot, "guix-image", guixVersion, imgName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"xorriso"},
		Downloads: []ostopia.DownloadSpec{
			{Dest: baseImg, URL: imgURLBase + imgName, SHA256: imgSHA},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, b.arch, baseImg, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, arch, baseImg string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "guix-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/%s)...", arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "linux", arch, ""); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	// Create a writable COW overlay backed by the cached upstream zstd qcow2
	// so the cache stays immutable and we avoid copying 1.4 GiB upfront.
	work := filepath.Join(tmpDir, "work.qcow2")
	tc.Logf("creating writable overlay over %s...", baseImg)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", baseImg, work); err != nil {
		return fmt.Errorf("creating overlay: %w", err)
	}

	seedISO, err := buildSeedISO(ctx, tmpDir, arch, cacherOut)
	if err != nil {
		return err
	}

	if err := reconfigure(ctx, tc, arch, tmpDir, work, seedISO, ramMB, cpus); err != nil {
		return err
	}
	if err := verify(ctx, tc, arch, tmpDir, work, ramMB, cpus); err != nil {
		return err
	}

	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	tc.Logf("compacting zstd qcow2 -> %s", outDisk)
	if err := qemubuild.CompactQCOW2(ctx, tc, work, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	return nil
}

func buildSeedISO(ctx context.Context, tmpDir, arch, cacherBin string) (string, error) {
	seedDir := filepath.Join(tmpDir, "seed")
	if err := os.MkdirAll(seedDir, 0755); err != nil {
		return "", err
	}
	if err := qemubuild.CopyFile(cacherBin, filepath.Join(seedDir, "cigocacher")); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "config.scm"), []byte(guixConfigSCM(arch)), 0644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "setup.sh"), []byte(guixSetupScript(arch)), 0755); err != nil {
		return "", err
	}
	iso := filepath.Join(tmpDir, "seed.iso")
	cmd := exec.CommandContext(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-o", iso, "-V", "OSTOPIA", "-J", "-r", seedDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("xorriso failed: %w\n%s", err, out)
	}
	return iso, nil
}

func serialDevForArch(arch string) string {
	if arch == "arm64" {
		return "ttyAMA0"
	}
	return "ttyS0"
}

func guixConfigSCM(arch string) string {
	tty := serialDevForArch(arch)
	bootloaderBlock := `(bootloader (bootloader-configuration
               (bootloader grub-bootloader)
               (targets '("/dev/vda"))
               (timeout 0)
               (theme #f)
               (serial-unit 0)
               (serial-speed 115200)
               (terminal-inputs '(serial))
               (terminal-outputs '(serial))))`
	fsBlock := `(file-systems (cons (file-system
                        (mount-point "/")
                        (device (file-system-label "Guix_image"))
                        (type "ext4"))
                      %base-file-systems))`
	if arch == "arm64" {
		bootloaderBlock = `(bootloader (bootloader-configuration
               (bootloader grub-efi-removable-bootloader)
               (targets '("/boot/efi"))
               (timeout 0)
               (theme #f)
               (terminal-outputs '(console))))`
		fsBlock = `(file-systems (cons* (file-system
                         (mount-point "/boot/efi")
                         (device (file-system-label "GNU-ESP"))
                         (type "vfat"))
                       (file-system
                         (mount-point "/")
                         (device (file-system-label "Guix_image"))
                         (type "ext4"))
                       %base-file-systems))`
	}

	return fmt.Sprintf(`;; Declarative GNU Guix System configuration for OStopia CI guests.
(use-modules (gnu)
             (guix))
(use-service-modules networking ssh)
(use-package-modules curl golang version-control)

(operating-system
  (host-name "guix-ci")
  (timezone "Etc/UTC")
  (locale "en_US.utf8")

  (kernel-arguments (cons* "console=%s,115200" %%default-kernel-arguments))
  (firmware '())

  %s
  %s

  (users (cons (user-account
                (name %q)
                (comment "OStopia CI")
                (password (crypt %q "$6$ostopia"))
                (group "users")
                (supplementary-groups '("wheel" "netdev")))
               %%base-user-accounts))

  (sudoers-file (plain-file "sudoers" "\
root ALL=(ALL) ALL
%%wheel ALL=(ALL) NOPASSWD: ALL\n"))

  (packages
   (append (list curl git-minimal go)
           %%base-packages))

  (services
   (append (list (service agetty-service-type
                          (agetty-configuration
                           (extra-options '("-L"))
                           (baud-rate "115200")
                           (tty %q)))
                 (service dhcpcd-service-type)
                 (service openssh-service-type
                          (openssh-configuration
                           (password-authentication? #t)
                           (permit-root-login #f)
                           (extra-content "UseDNS no\n"))))
           %%base-services)))
`, tty, bootloaderBlock, fsBlock, user, password, tty)
}

func guixSetupScript(arch string) string {
	tty := "/dev/" + serialDevForArch(arch)
	return fmt.Sprintf(`#!/bin/sh
set -eu
exec >%s 2>&1
on_err() {
  rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "%s (exit=$rc)"
    sync
    halt
  fi
}
trap on_err EXIT
echo "%s"

# Wait for dhcpcd to acquire a lease and DNS before fetching Guix substitutes.
i=0
while [ $i -lt 30 ]; do
  if [ -s /etc/resolv.conf ] && ip -4 route show default | grep -q default; then
    break
  fi
  sleep 1
  i=$((i + 1))
done
ip -4 addr show || true
cat /etc/resolv.conf || true

cp /mnt/s/config.scm /etc/config.scm

# Ensure /boot/efi exists on arm64 before reconfiguring.
if [ "%s" = "arm64" ]; then
  mkdir -p /boot/efi
  mountpoint -q /boot/efi || mount -L GNU-ESP /boot/efi
fi

echo "running guix system reconfigure /etc/config.scm..."
guix system reconfigure /etc/config.scm

mkdir -p /usr/local/bin
install -m 0755 /mnt/s/cigocacher /usr/local/bin/cigocacher

mkdir -p /home/%s
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /home/%s/.bashrc
printf '[ -f ~/.bashrc ] && . ~/.bashrc\n' > /home/%s/.bash_profile
chown -R %s:users /home/%s

sync
echo "%s"
trap - EXIT
halt
`, tty, setupFailMarker, stage1Marker, arch, user, user, user, user, user, setupDoneMarker)
}

func reconfigure(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, seedISO, ramMB, cpus string) error {
	qmpSock := filepath.Join(tmpDir, "qmp.sock")
	serialLog := filepath.Join(tmpDir, "serial.log")

	extra := []string{
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", "user,id=net0",
	}
	if arch == "arm64" {
		extra = append(extra,
			"-device", "virtio-gpu-pci",
			"-device", "qemu-xhci",
			"-device", "usb-kbd",
		)
	} else {
		extra = append(extra, "-device", "VGA")
	}

	tc.Logf("booting Guix %s (%s) base VM for declarative reconfigure...", guixVersion, arch)
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "guix-" + arch + "-build",
		Arch:      arch,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      work,
		SeedISO:   seedISO,
		SerialLog: serialLog,
		ExtraArgs: extra,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	defer vm.Kill()

	qmp, err := qemubuild.DialQMP(qmpSock, vm.Done)
	if err != nil {
		return fmt.Errorf("connecting QMP: %w", err)
	}
	defer qmp.Close()

	_, defMachine, _ := qemu.DefaultsForArch(arch)
	isTCG := strings.Contains(defMachine, "accel=tcg")
	initialWait := 12 * time.Second
	retryInterval := 10 * time.Second
	stage1Timeout := 5 * time.Minute
	totalTimeout := 30 * time.Minute
	if isTCG {
		initialWait = 35 * time.Second
		retryInterval = 20 * time.Second
		stage1Timeout = 15 * time.Minute
		totalTimeout = 60 * time.Minute
	}

	// Stream serial.log lines to tc.Logf as setup.sh runs.
	var tailOffset int64
	flushSerial := func() string {
		f, err := os.Open(serialLog)
		if err != nil {
			return ""
		}
		defer f.Close()
		all, err := io.ReadAll(f)
		if err != nil {
			return ""
		}
		if int64(len(all)) > tailOffset {
			chunk := string(all[tailOffset:])
			tailOffset = int64(len(all))
			for line := range strings.SplitSeq(strings.TrimRight(chunk, "\n"), "\n") {
				if idx := strings.LastIndexByte(line, '\r'); idx >= 0 {
					line = line[idx+1:]
				}
				if line != "" {
					tc.Logf("    %s", line)
				}
			}
		}
		return string(all)
	}

	select {
	case err := <-vm.Done:
		return fmt.Errorf("VM exited early during boot: %v", err)
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(initialWait):
	}

	// Switch to tty2, log in as passwordless root, and launch /mnt/s/setup.sh.
	// Retry until setup.sh emits stage1Marker on the serial console.
	stage1Deadline := time.Now().Add(stage1Timeout)
	for {
		if strings.Contains(flushSerial(), stage1Marker) {
			tc.Logf("Guix setup script started on serial console")
			break
		}
		if time.Now().After(stage1Deadline) {
			return fmt.Errorf("timed out after %v waiting for Guix %s on serial", stage1Timeout, stage1Marker)
		}
		select {
		case err := <-vm.Done:
			flushSerial()
			return fmt.Errorf("VM exited before setup started: %v", err)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		tc.Logf("sending ctrl-alt-f2 + root login + setup trigger via QMP...")
		if err := sendKeyCombo(qmp, "ctrl-alt-f2"); err != nil {
			return fmt.Errorf("sending ctrl-alt-f2: %w", err)
		}
		time.Sleep(800 * time.Millisecond)
		if err := sendText(qmp, "root\n"); err != nil {
			return fmt.Errorf("sending root login: %w", err)
		}
		time.Sleep(1200 * time.Millisecond)
		if err := sendText(qmp, "mkdir -p /mnt/s && mount /dev/sr0 /mnt/s && sh /mnt/s/setup.sh\n"); err != nil {
			return fmt.Errorf("sending setup command: %w", err)
		}
		select {
		case err := <-vm.Done:
			if strings.Contains(flushSerial(), setupDoneMarker) {
				return nil
			}
			return fmt.Errorf("VM exited unexpectedly: %v", err)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}

	// Stream serial output until setup.sh completes and halts the VM.
	deadline := time.Now().Add(totalTimeout)
	for time.Now().Before(deadline) {
		data := flushSerial()
		if strings.Contains(data, setupFailMarker) {
			return fmt.Errorf("Guix setup script failed (see serial output above)")
		}
		if strings.Contains(data, setupDoneMarker) {
			tc.Logf("Guix reconfigure finished; waiting for VM poweroff...")
			if err := vm.Wait(3 * time.Minute); err != nil {
				tc.Logf("QEMU exited with: %v", err)
			}
			flushSerial()
			vm.SerialLog = ""
			return nil
		}
		select {
		case err := <-vm.Done:
			data = flushSerial()
			if strings.Contains(data, setupDoneMarker) {
				return nil
			}
			return fmt.Errorf("Guix reconfigure exited early without completion marker: %v", err)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	flushSerial()
	return fmt.Errorf("Guix reconfigure timed out after %v", totalTimeout)
}

func verify(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("booting reconfigured Guix %s (%s) headlessly to verify SSH...", guixVersion, arch)
	start := time.Now()
	verifySerial := filepath.Join(tmpDir, "verify-serial.log")
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "guix-" + arch + "-verify",
		Arch:      arch,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      work,
		SSHPort:   sshPort,
		SerialLog: verifySerial,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	defer vm.Kill()

	_, defMachine, _ := qemu.DefaultsForArch(arch)
	timeout := 90 * time.Second
	if strings.Contains(defMachine, "accel=tcg") {
		timeout = 12 * time.Minute
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, user, []ssh.AuthMethod{ssh.Password(password)}, timeout, tc.Logf)
	if err != nil {
		if b, rerr := os.ReadFile(verifySerial); rerr == nil && len(b) > 0 {
			tc.Logf("verify serial log:\n%s", string(b))
		}
		vm.SerialLog = ""
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	checks := []string{
		"uname -a",
		"guix --version | head -n 1",
		"go version",
		"git --version",
		"curl --version | head -n 1",
		"test -x /usr/local/bin/cigocacher",
		"sudo true",
		"sudo herd status",
		"df -h /",
		"cat /etc/resolv.conf",
	}
	for _, c := range checks {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}
	// Now that the guest is booted into generation 2 (without Xfce), delete
	// generation 1 and garbage-collect the desktop store items, preserving the
	// headless serial grub.cfg written by reconfigure.
	tc.Logf("pruning old desktop generation and garbage-collecting /gnu/store...")
	gcCmd := `sudo sh -eu -c '
cp /boot/grub/grub.cfg /tmp/grub.cfg.headless
guix system delete-generations 1 || true
guix gc || true
mv /tmp/grub.cfg.headless /boot/grub/grub.cfg
df -h /
'`
	if err := qemubuild.SSHRun(sc, gcCmd, tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("guix gc: %w", err)
	}
	_ = qemubuild.SSHRun(sc, "sudo halt", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}
	return nil
}

func sendKeyCombo(qmp *qemubuild.QMPClient, combo string) error {
	parts := strings.Split(combo, "-")
	keys := make([]map[string]string, 0, len(parts))
	for _, p := range parts {
		keys = append(keys, map[string]string{"type": "qcode", "data": p})
	}
	_, err := qmp.Cmd("send-key", map[string]any{
		"keys":      keys,
		"hold-time": 20,
	})
	return err
}

func sendText(qmp *qemubuild.QMPClient, s string) error {
	for _, ch := range s {
		var combo string
		switch ch {
		case ' ':
			combo = "spc"
		case '\n':
			combo = "ret"
		case '-':
			combo = "minus"
		case '=':
			combo = "equal"
		case '/':
			combo = "slash"
		case '.':
			combo = "dot"
		case '_':
			combo = "shift-minus"
		case '&':
			combo = "shift-7"
		case ';':
			combo = "semicolon"
		case ':':
			combo = "shift-semicolon"
		case '\'':
			combo = "apostrophe"
		case '"':
			combo = "shift-apostrophe"
		case '>':
			combo = "shift-dot"
		case '<':
			combo = "shift-comma"
		default:
			if ch >= 'A' && ch <= 'Z' {
				combo = "shift-" + strings.ToLower(string(ch))
			} else {
				combo = string(ch)
			}
		}
		if err := sendKeyCombo(qmp, combo); err != nil {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil
}
