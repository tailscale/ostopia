// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package chimera builds Chimera Linux (musl + FreeBSD userland + LLVM +
// dinit + apk) QCOW2 images for amd64 and arm64 by booting Chimera's official
// live ISO, installing onto a fresh virtio disk via chimera-bootstrap and
// chimera-chroot, enabling dhcpcd and sshd under dinit, and verifying headless
// SSH boot.
package chimera

import (
	"context"
	"fmt"
	"net"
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
	chimeraBuild   = "20261103"
	isoNameAMD64   = "chimera-linux-x86_64-LIVE-" + chimeraBuild + "-base.iso"
	isoSHA256AMD64 = "869abe5ac1f2384fe14f06b16673e85ff020a92f8e9d6ec9694d33f4707b2a11"
	isoNameARM64   = "chimera-linux-aarch64-LIVE-" + chimeraBuild + "-base.iso"
	isoSHA256ARM64 = "b45f052e077359d9c9366a57ada066a9700929542dfc968a3e5d7634ba09ec63"
	isoURLBase     = "https://repo.chimera-linux.org/live/" + chimeraBuild + "/"

	user     = "chimera"
	password = "admin"
)

type builder struct {
	arch string
}

// New returns the builder for the Chimera Linux amd64 guest image.
func New() ostopia.Builder { return builder{arch: "amd64"} }

// NewARM64 returns the builder for the Chimera Linux arm64 guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64"} }

func (b builder) Spec() image.Spec {
	return image.Spec{OS: "linux", Distro: "chimera", Version: "rolling", Arch: b.arch}
}

func (b builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"chimera-arm64"}
	}
	return []string{"chimera"}
}

func (b builder) Desc() string {
	return "Chimera Linux (musl, " + chimeraBuild + ")"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	isoName, isoSHA := isoNameAMD64, isoSHA256AMD64
	if b.arch == "arm64" {
		isoName, isoSHA = isoNameARM64, isoSHA256ARM64
	}
	baseISO := filepath.Join(cfg.CacheRoot, "chimera-iso", chimeraBuild, isoName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"xorriso"},
		Downloads: []ostopia.DownloadSpec{
			{Dest: baseISO, URL: isoURLBase + isoName, SHA256: isoSHA},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, b.arch, baseISO, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, arch, baseISO string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "chimera-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/%s)...", arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "linux", arch, ""); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	kernelPath, initrdPath, cmdline, err := extractISOBoot(ctx, tc, arch, baseISO, tmpDir)
	if err != nil {
		return err
	}

	work := filepath.Join(tmpDir, "disk.qcow2")
	tc.Logf("creating %s disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "qcow2", work, diskSize); err != nil {
		return fmt.Errorf("creating disk image: %w", err)
	}

	if err := install(ctx, tc, arch, tmpDir, baseISO, work, kernelPath, initrdPath, cmdline, cacherOut, ramMB, cpus); err != nil {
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

func extractISOBoot(ctx context.Context, tc *buildy.TargetContext, arch, iso, tmpDir string) (kernelPath, initrdPath, cmdline string, err error) {
	cfgPath := filepath.Join(tmpDir, "grub.cfg")
	if err := tc.Command(ctx, "xorriso", "-osirrox", "on", "-indev", iso, "-extract", "/boot/grub/grub.cfg", cfgPath); err != nil {
		return "", "", "", fmt.Errorf("extracting /boot/grub/grub.cfg: %w", err)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", "", "", err
	}
	var isoKernel, isoInitrd string
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "linux "); ok && isoKernel == "" {
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				isoKernel = filepath.Clean(fields[0])
				cmdline = strings.Join(fields[1:], " ")
			}
		} else if rest, ok := strings.CutPrefix(line, "initrd "); ok && isoInitrd == "" {
			fields := strings.Fields(rest)
			if len(fields) >= 1 {
				isoInitrd = filepath.Clean(fields[0])
			}
		}
	}
	if isoKernel == "" || isoInitrd == "" || cmdline == "" {
		return "", "", "", fmt.Errorf("could not parse /boot/grub/grub.cfg (kernel=%q initrd=%q cmdline=%q)", isoKernel, isoInitrd, cmdline)
	}
	if arch == "arm64" {
		cmdline += " console=ttyAMA0,115200"
	} else {
		cmdline += " console=ttyS0,115200"
	}
	kernelPath = filepath.Join(tmpDir, "vmlinuz")
	initrdPath = filepath.Join(tmpDir, "initrd")
	if err := tc.Command(ctx, "xorriso", "-osirrox", "on", "-indev", iso,
		"-extract", isoKernel, kernelPath,
		"-extract", isoInitrd, initrdPath); err != nil {
		return "", "", "", fmt.Errorf("extracting live kernel and initrd: %w", err)
	}
	return kernelPath, initrdPath, cmdline, nil
}

func install(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, iso, work, kernelPath, initrdPath, cmdline, cacherOut, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	signer, authorizedKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	sockPath := filepath.Join(tmpDir, "serial.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return err
	}
	defer ln.Close()

	extra := []string{
		"-kernel", kernelPath,
		"-initrd", initrdPath,
		"-append", cmdline,
		"-serial", "unix:" + sockPath,
	}

	tc.Logf("booting Chimera Linux live ISO (%s, SSH port %d)...", arch, sshPort)
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "chimera-" + arch + "-install",
		Arch:      arch,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      work,
		SeedISO:   iso,
		SSHPort:   sshPort,
		ExtraArgs: extra,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	defer vm.Kill()

	conn, err := ln.Accept()
	if err != nil {
		return fmt.Errorf("accepting serial connection: %w", err)
	}
	defer conn.Close()

	sc := qemubuild.NewSerialConsole(conn, func(format string, args ...any) {
		tc.Logf("  [live] "+format, args...)
	})

	_, defMachine, _ := qemu.DefaultsForArch(arch)
	isTCG := strings.Contains(defMachine, "accel=tcg")
	loginTimeout := 3 * time.Minute
	if isTCG {
		loginTimeout = 10 * time.Minute
	}

	if _, err := sc.Expect("login:", loginTimeout); err != nil {
		return fmt.Errorf("waiting for live login prompt: %w", err)
	}
	if err := sc.SendLine("root"); err != nil {
		return err
	}
	if _, err := sc.Expect("Password:", 30*time.Second); err != nil {
		return fmt.Errorf("waiting for live password prompt: %w", err)
	}
	if err := sc.SendLine("chimera"); err != nil {
		return err
	}
	if _, err := sc.Expect("# ", 30*time.Second); err != nil {
		return fmt.Errorf("waiting for live root shell: %w", err)
	}

	// Install the ephemeral key and start sshd in the live environment so the
	// rest of the installation runs cleanly over SSH with streaming output.
	bootSSHCmd := fmt.Sprintf(
		"mkdir -p /root/.ssh && printf '%%s\\n' %q > /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys && "+
			"mkdir -p /etc/ssh/sshd_config.d && printf 'PermitRootLogin prohibit-password\\nUseDNS no\\n' > /etc/ssh/sshd_config.d/00-live.conf && "+
			"dinitctl start sshd && echo LIVE_SSH_READY",
		authorizedKey,
	)
	if err := sc.SendLine(bootSSHCmd); err != nil {
		return err
	}
	if _, err := sc.Expect("LIVE_SSH_READY", 2*time.Minute); err != nil {
		return fmt.Errorf("starting live sshd: %w", err)
	}

	sshCli, err := qemubuild.WaitForSSH(ctx, sshPort, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 2*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("connecting live SSH: %w", err)
	}
	defer sshCli.Close()

	if err := qemubuild.SSHCopy(sshCli, cacherOut, "/tmp/cigocacher"); err != nil {
		return fmt.Errorf("copying cigocacher: %w", err)
	}

	tc.Logf("installing Chimera Linux (%s) onto /dev/vda...", arch)
	if err := qemubuild.SSHRunStdin(sshCli, "sh -eu", installScript(arch), tc.Logf); err != nil {
		return fmt.Errorf("install script failed: %w", err)
	}

	tc.Logf("shutting down live installer VM...")
	_ = qemubuild.SSHRun(sshCli, "poweroff", tc.Logf)
	sshCli.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("installer QEMU exited with: %v", err)
	}
	return nil
}

func installScript(arch string) string {
	var partScript, mountBlock, fstabBlock, grubPkgs, grubCfg, grubInstall string
	if arch == "arm64" {
		partScript = `sfdisk /dev/vda <<'EOF'
label: gpt
size=256M, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B
type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
EOF
mkfs.vfat -F 32 -n CHIMERA_EFI /dev/vda1
mkfs.ext4 -q -F -L chimera-root /dev/vda2`
		mountBlock = `mount /dev/vda2 /mnt
mkdir -p /mnt/boot/efi
mount /dev/vda1 /mnt/boot/efi`
		fstabBlock = `LABEL=chimera-root  /          ext4  defaults  0  1
LABEL=CHIMERA_EFI   /boot/efi  vfat  defaults  0  2`
		grubPkgs = "grub-arm64-efi"
		grubCfg = `GRUB_TIMEOUT=0
GRUB_TERMINAL="console"
GRUB_CMDLINE_LINUX_DEFAULT="console=ttyAMA0,115200"`
		grubInstall = `grub-install --target=arm64-efi --efi-directory=/boot/efi --bootloader-id=chimera --removable`
	} else {
		partScript = `sfdisk /dev/vda <<'EOF'
label: gpt
size=2M, type=21686148-6449-6E6F-744E-656564454649
size=256M, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B
type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
EOF
mkfs.vfat -F 32 -n CHIMERA_EFI /dev/vda2
mkfs.ext4 -q -F -L chimera-root /dev/vda3`
		mountBlock = `mount /dev/vda3 /mnt
mkdir -p /mnt/boot/efi
mount /dev/vda2 /mnt/boot/efi`
		fstabBlock = `LABEL=chimera-root  /          ext4  defaults  0  1
LABEL=CHIMERA_EFI   /boot/efi  vfat  defaults  0  2`
		grubPkgs = "grub-i386-pc grub-x86_64-efi"
		grubCfg = `GRUB_TIMEOUT=0
GRUB_TERMINAL="serial"
GRUB_SERIAL_COMMAND="serial --speed=115200 --unit=0 --word=8 --parity=no --stop=1"
GRUB_CMDLINE_LINUX_DEFAULT="console=ttyS0,115200"`
		grubInstall = `grub-install --target=i386-pc /dev/vda
grub-install --target=x86_64-efi --efi-directory=/boot/efi --bootloader-id=chimera --removable`
	}

	return fmt.Sprintf(`set -eu

# Wait for DHCP lease before apk fetches packages.
i=0
while [ $i -lt 30 ]; do
  if [ -s /etc/resolv.conf ] && ip -4 route show default | grep -q default; then
    break
  fi
  sleep 1
  i=$((i + 1))
done

%s
%s

# Bootstrap base system from the live ISO's local repository, then install
# kernel, bootloader, networking, SSH, and dev tools from Chimera's repo.
chimera-bootstrap -l /mnt

install -d /mnt/usr/local/bin
install -m 0755 /tmp/cigocacher /mnt/usr/local/bin/cigocacher

cat <<'EOF' > /mnt/etc/fstab
%s
EOF

echo 'chimera-ci' > /mnt/etc/hostname

chimera-chroot /mnt /bin/sh -eu <<'CHROOT'
apk update
apk add %s openssh dhcpcd git go curl opendoas

useradd -m -G wheel -s /bin/sh %s
printf '%s\n%s\n' | passwd %s
printf 'permit nopass :wheel\n' > /etc/doas.conf
chmod 0400 /etc/doas.conf
ln -sf /usr/bin/doas /usr/local/bin/sudo

mkdir -p /etc/profile.d
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf

# Enable dhcpcd and sshd under dinit for normal boot.
mkdir -p /etc/dinit.d/boot.d
ln -sf /usr/lib/dinit.d/dhcpcd /etc/dinit.d/boot.d/dhcpcd
ln -sf /usr/lib/dinit.d/sshd /etc/dinit.d/boot.d/sshd

cat <<'GRUBEOF' > /etc/default/grub
%s
GRUBEOF

update-initramfs -c -k all
%s
update-grub

apk cache clean || true
rm -rf /var/cache/apk/*
CHROOT

sync
umount /mnt/boot/efi
umount /mnt
`, partScript, mountBlock, fstabBlock, grubPkgs, user, password, password, user, grubCfg, grubInstall)
}

func verify(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	verifySerial := filepath.Join(tmpDir, "verify-serial.log")
	tc.Logf("booting installed Chimera Linux (%s) without ISO to verify SSH...", arch)
	start := time.Now()
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "chimera-" + arch + "-verify",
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
	timeout := 3 * time.Minute
	if strings.Contains(defMachine, "accel=tcg") {
		timeout = 10 * time.Minute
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
		"cat /etc/os-release | head -n 4",
		"go version",
		"git --version",
		"curl --version | head -n 1",
		"test -x /usr/local/bin/cigocacher",
		"doas true",
		"dinitctl list",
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
	_ = qemubuild.SSHRun(sc, "doas poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}
	vm.SerialLog = ""
	return nil
}
