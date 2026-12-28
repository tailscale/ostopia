// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package void builds Void Linux QCOW2 images (amd64 and arm64, glibc and
// musl) for QEMU-based CI VMs by booting Void's official glibc live ISO under
// QEMU and installing base-system onto a fresh virtio disk with xbps-install.
//
// The musl variants bootstrap directly from the glibc live ISO by pointing
// XBPS_ARCH at the musl architecture and the musl repository, so no separate
// musl ISO is needed. On aarch64 the kernel package is installed explicitly
// because base-system does not pull one in.
//
// It keeps Void Linux's standard runit and dhcpcd networking stack, installs
// common dev packages and cigocacher, configures SSH password auth for the
// void user, and verifies the installed disk by booting it without the ISO.
package void

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

const (
	voidBuild      = "20250202"
	isoNameAMD64   = "void-live-x86_64-" + voidBuild + "-base.iso"
	isoSHA256AMD64 = "0f7439f500740f62dd18972cae448cec7d8a85032c7eb8f1bf946100d9a92161"
	isoNameARM64   = "void-live-aarch64-" + voidBuild + "-base.iso"
	isoSHA256ARM64 = "29516e4c7085a49c2e288aafe143d402a6bcda7271f711f1559ad0c1b9cc1a79"
	isoURLBase     = "https://repo-default.voidlinux.org/live/" + voidBuild + "/"

	// user and password are the CI guest's login credentials.
	user     = "void"
	password = "admin"

	// voidRepo* are Void Linux's default repositories per arch and libc.
	voidRepoAMD64 = "https://repo-default.voidlinux.org/current"
	voidRepoARM64 = "https://repo-default.voidlinux.org/current/aarch64"
	voidRepoMusl  = "https://repo-default.voidlinux.org/current/musl"
)

type builder struct {
	arch string
	libc string // "glibc" (default) or "musl"
}

// New returns the builder for the Void Linux amd64 QEMU CI guest image.
func New() ostopia.Builder { return builder{arch: "amd64", libc: "glibc"} }

// NewARM64 returns the builder for the Void Linux arm64 QEMU CI guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64", libc: "glibc"} }

// NewMusl returns the builder for the Void Linux musl amd64 QEMU CI guest
// image.
func NewMusl() ostopia.Builder { return builder{arch: "amd64", libc: "musl"} }

// NewMuslARM64 returns the builder for the Void Linux musl arm64 QEMU CI
// guest image.
func NewMuslARM64() ostopia.Builder { return builder{arch: "arm64", libc: "musl"} }

func (b builder) Spec() image.Spec {
	distro := "void"
	if b.libc == "musl" {
		distro = "void-musl"
	}
	return image.Spec{OS: "linux", Distro: distro, Version: "rolling", Arch: b.arch}
}

func (b builder) Aliases() []string {
	suffix := ""
	if b.arch == "arm64" {
		suffix = "-arm64"
	}
	if b.libc == "musl" {
		return []string{"void-musl" + suffix}
	}
	return []string{"void" + suffix}
}

func (b builder) Desc() string {
	if b.libc == "musl" {
		return "Void Linux musl (" + voidBuild + ")"
	}
	return "Void Linux (glibc, " + voidBuild + ")"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	isoName, isoSHA := isoNameAMD64, isoSHA256AMD64
	if b.arch == "arm64" {
		isoName, isoSHA = isoNameARM64, isoSHA256ARM64
	}
	baseISO := filepath.Join(cfg.CacheRoot, "void-iso", voidBuild, isoName)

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
			return buildImage(ctx, tc, cfg, b.arch, b.libc, baseISO, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, arch, libc, baseISO string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "void-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "4096")
	if libc == "musl" {
		// The foreign-arch musl bootstrap pulls a second libc's worth of
		// package metadata into the installer VM on top of the glibc live
		// environment, so give it more headroom than the glibc build.
		ramMB = cfg.ExtraOr("ram", "6144")
	}
	cpus := cfg.ExtraOr("cpus", "4")

	// Cross-compile cigocacher (the GOCACHEPROG client) for the guest before
	// touching QEMU so any compile error fails fast.
	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/%s)", arch)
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

	if err := install(ctx, tc, arch, libc, tmpDir, baseISO, work, kernelPath, initrdPath, cmdline, cacherOut, ramMB, cpus); err != nil {
		return err
	}
	if err := verify(ctx, tc, arch, tmpDir, work, ramMB, cpus); err != nil {
		return err
	}

	// Rewrite the image without the space that deleted files left.
	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	if err := qemubuild.CompactQCOW2(ctx, tc, work, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	return nil
}

// extractISOBoot reads isolinux.cfg (amd64) or /boot/grub/grub_void.cfg (arm64)
// from iso, extracts the live kernel and initrd into tmpDir, and returns their
// paths along with a serial-console kernel command line.
func extractISOBoot(ctx context.Context, tc *buildy.TargetContext, arch, iso, tmpDir string) (kernelPath, initrdPath, cmdline string, err error) {
	if arch == "arm64" {
		cfgPath := filepath.Join(tmpDir, "grub_void.cfg")
		if err := tc.Command(ctx, "xorriso", "-osirrox", "on", "-indev", iso, "-extract", "/boot/grub/grub_void.cfg", cfgPath); err != nil {
			return "", "", "", fmt.Errorf("extracting /boot/grub/grub_void.cfg: %w", err)
		}
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			return "", "", "", err
		}
		// Collapse backslash line continuations used in Void's grub_void.cfg.
		joined := strings.ReplaceAll(string(b), "\\\n", " ")
		var isoKernel, isoInitrd string
		for line := range strings.SplitSeq(joined, "\n") {
			line = strings.TrimSpace(line)
			if rest, ok := strings.CutPrefix(line, "linux "); ok && isoKernel == "" {
				fields := strings.Fields(rest)
				if len(fields) >= 2 {
					k := fields[0]
					if i := strings.Index(k, ")"); i >= 0 {
						k = k[i+1:]
					}
					isoKernel = filepath.Clean(k)
					cmdline = strings.Join(fields[1:], " ")
					// Void's live initrd 02-getty-serial.sh enables agetty for
					// ttyS0, hvc0, or hvsi0 (not ttyAMA0), so use virtio hvc0.
					cmdline += " console=hvc0"
				}
			} else if rest, ok := strings.CutPrefix(line, "initrd "); ok && isoInitrd == "" {
				fields := strings.Fields(rest)
				if len(fields) >= 1 {
					in := fields[0]
					if i := strings.Index(in, ")"); i >= 0 {
						in = in[i+1:]
					}
					isoInitrd = filepath.Clean(in)
				}
			}
		}
		if isoKernel == "" || isoInitrd == "" || cmdline == "" {
			return "", "", "", fmt.Errorf("could not parse grub_void.cfg from %s (kernel=%q initrd=%q cmdline=%q)", iso, isoKernel, isoInitrd, cmdline)
		}
		kernelPath = filepath.Join(tmpDir, "vmlinux")
		initrdPath = filepath.Join(tmpDir, "initrd")
		if err := tc.Command(ctx, "xorriso", "-osirrox", "on", "-indev", iso,
			"-extract", isoKernel, kernelPath,
			"-extract", isoInitrd, initrdPath); err != nil {
			return "", "", "", fmt.Errorf("extracting arm64 live kernel and initrd: %w", err)
		}
		return kernelPath, initrdPath, cmdline, nil
	}

	cfgPath := filepath.Join(tmpDir, "isolinux.cfg")
	if err := tc.Command(ctx, "xorriso", "-osirrox", "on", "-indev", iso, "-extract", "/boot/isolinux/isolinux.cfg", cfgPath); err != nil {
		return "", "", "", fmt.Errorf("extracting isolinux.cfg: %w", err)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", "", "", err
	}
	var isoKernel, isoInitrd string
	inLinux := false
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "LABEL "); ok {
			inLinux = strings.TrimSpace(rest) == "linux"
			continue
		}
		if !inLinux {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "KERNEL "); ok {
			isoKernel = filepath.Clean(strings.TrimSpace(rest))
		} else if rest, ok := strings.CutPrefix(line, "APPEND "); ok {
			var parts []string
			for tok := range strings.FieldsSeq(rest) {
				if v, ok := strings.CutPrefix(tok, "initrd="); ok {
					isoInitrd = filepath.Clean(v)
					continue
				}
				parts = append(parts, tok)
			}
			parts = append(parts, "console=ttyS0,115200n8")
			cmdline = strings.Join(parts, " ")
		}
	}
	if isoKernel == "" || isoInitrd == "" || cmdline == "" {
		return "", "", "", fmt.Errorf("could not parse linux entry from %s (kernel=%q initrd=%q cmdline=%q)", iso, isoKernel, isoInitrd, cmdline)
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

// install boots the Void Linux live ISO, enables temporary root SSH over the
// serial console, and installs Void Linux onto /dev/vda over SSH.
func install(ctx context.Context, tc *buildy.TargetContext, arch, libc, tmpDir, baseISO, work, kernelPath, initrdPath, cmdline, cacherOut, ramMB, cpus string) error {
	signer, authorizedKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	var isoArgs []string
	if arch == "arm64" {
		isoArgs = []string{
			"-device", "virtio-scsi-pci,id=scsi-iso",
			"-drive", fmt.Sprintf("file=%s,format=raw,media=cdrom,readonly=on,if=none,id=cd0", baseISO),
			"-device", "scsi-cd,drive=cd0,bus=scsi-iso.0",
		}
	} else {
		isoArgs = []string{"-cdrom", baseISO}
	}
	extra := append(isoArgs,
		"-kernel", kernelPath,
		"-initrd", initrdPath,
		"-append", cmdline,
	)

	vm, port, err := startVM(ctx, tc, arch, tmpDir, "void-install", work, ramMB, cpus, extra, false)
	if err != nil {
		return err
	}
	defer vm.kill()
	con := vm.con

	// Log in as root (default live ISO password: "voidlinux") on serial console.
	if _, err := con.waitFor(ctx, "void-live login:", 12*time.Minute); err != nil {
		return err
	}
	if err := con.send("root"); err != nil {
		return err
	}
	if _, err := con.waitFor(ctx, "Password:", 30*time.Second); err != nil {
		return err
	}
	if err := con.send("voidlinux"); err != nil {
		return err
	}
	if _, err := con.waitFor(ctx, "#", 30*time.Second); err != nil {
		return err
	}

	for _, cmd := range []string{
		"mkdir -p /root/.ssh && chmod 700 /root/.ssh",
		fmt.Sprintf("printf '%%s\\n' '%s' > /root/.ssh/authorized_keys && chmod 600 /root/.ssh/authorized_keys", authorizedKey),
		"ln -sf /etc/sv/sshd /var/service/sshd",
	} {
		if err := con.run(ctx, cmd); err != nil {
			return err
		}
	}

	sc, err := qemubuild.WaitForSSH(ctx, port, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 3*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH to installer not available: %w", err)
	}
	defer sc.Close()

	if err := qemubuild.SSHCopy(sc, cacherOut, "/tmp/cigocacher"); err != nil {
		return fmt.Errorf("copying cigocacher: %w", err)
	}

	repo := voidRepoAMD64
	xbpsArch := "x86_64"
	grubPkgs := "grub grub-x86_64-efi"
	grubCfg := `GRUB_DEFAULT=0
GRUB_TIMEOUT=0
GRUB_DISTRIBUTOR="Void"
GRUB_CMDLINE_LINUX_DEFAULT="console=tty0 console=ttyS0,115200n8"
GRUB_TERMINAL_INPUT="serial console"
GRUB_TERMINAL_OUTPUT="serial"
GRUB_SERIAL_COMMAND="serial --speed=115200 --unit=0 --word=8 --parity=no --stop=1"`
	gettySvc := "agetty-ttyS0"
	grubInstallCmds := `grub-install --target=i386-pc /dev/vda
grub-install --target=x86_64-efi --efi-directory=/boot/efi --removable --no-nvram`
	if arch == "arm64" {
		repo = voidRepoARM64
		xbpsArch = "aarch64"
		// Void's aarch64 base-system omits a kernel package (unlike x86_64),
		// for both glibc and musl.
		grubPkgs = "linux grub-arm64-efi"
		grubCfg = `GRUB_DEFAULT=0
GRUB_TIMEOUT=0
GRUB_DISTRIBUTOR="Void"
GRUB_CMDLINE_LINUX_DEFAULT="console=tty0 console=ttyAMA0,115200n8"
GRUB_TERMINAL_INPUT="console"
GRUB_TERMINAL_OUTPUT="console"`
		gettySvc = "agetty-ttyAMA0"
		grubInstallCmds = `grub-install --target=arm64-efi --efi-directory=/boot/efi --removable --no-nvram`
	}
	if libc == "musl" {
		// Bootstrap the musl rootfs directly from the glibc live ISO: xbps
		// installs packages for XBPS_ARCH into the target root regardless of
		// the installer's own libc. Void publishes the aarch64-musl package
		// index inside the current/aarch64 repository, so only x86_64-musl
		// switches to the separate musl repository.
		if arch == "amd64" {
			repo = voidRepoMusl
		}
		xbpsArch += "-musl"
	}

	installScript := `
set -euo pipefail

if ! command -v mkfs.vfat >/dev/null 2>&1; then
	xbps-install -S -y -R ` + repo + ` dosfstools
fi

# Partition /dev/vda as GPT with a BIOS boot partition, a FAT32 EFI System
# Partition, and an ext4 root partition so both SeaBIOS and UEFI boot it.
sfdisk /dev/vda << 'SFEOF'
label: gpt
size=1MiB, type=21686148-6449-6E6F-744E-656564454649
size=100MiB, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B
type=0FC63DAF-8483-4772-8E79-3D69D8477DE4
SFEOF
udevadm settle || sleep 2
mkfs.vfat -F 32 -n EFI /dev/vda2
mkfs.ext4 -F -L void /dev/vda3
udevadm settle || sleep 2

mount -t ext4 /dev/vda3 /mnt
mkdir -p /mnt/boot/efi
mount -t vfat /dev/vda2 /mnt/boot/efi

# Trust Void's official package signing keys from the live ISO and install
# base-system plus BIOS+UEFI GRUB, OpenSSH, and common dev tools.
mkdir -p /mnt/var/db/xbps/keys
cp /var/db/xbps/keys/* /mnt/var/db/xbps/keys/
XBPS_ARCH=` + xbpsArch + ` xbps-install -S -y -r /mnt -R ` + repo + ` \
	base-system ` + grubPkgs + ` dosfstools openssh git go curl sudo

install -d /mnt/usr/local/bin /mnt/etc/profile.d
install -m 0755 /tmp/cigocacher /mnt/usr/local/bin/cigocacher
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /mnt/etc/profile.d/cigocacher.sh

echo 'void-ci' > /mnt/etc/hostname
cat > /mnt/etc/fstab << 'FSTABEOF'
LABEL=void / ext4 defaults 0 1
LABEL=EFI /boot/efi vfat umask=0077 0 2
tmpfs /tmp tmpfs defaults,nosuid,nodev 0 0
FSTABEOF

sed -i 's/^#TIMEZONE=.*/TIMEZONE="UTC"/' /mnt/etc/rc.conf
# glibc locales configuration; musl does not ship libc-locales.
if [ -f /mnt/etc/default/libc-locales ]; then
	sed -i 's/^#en_US.UTF-8 UTF-8/en_US.UTF-8 UTF-8/' /mnt/etc/default/libc-locales
	echo 'LANG=en_US.UTF-8' > /mnt/etc/locale.conf
fi

# Configure GRUB with a zero timeout and serial console (no gfxterm, since
# ciguestlet runs QEMU with -nodefaults and no VGA device).
cat > /mnt/etc/default/grub << 'GRUBEOF'
` + grubCfg + `
GRUBEOF

# Configure OpenSSH for password auth as the CI user, without reverse DNS
# lookups or root login.
sed -i -E \
	-e 's/^#?PasswordAuthentication .*/PasswordAuthentication yes/' \
	-e 's/^#?UseDNS .*/UseDNS no/' \
	-e 's/^#?PermitRootLogin .*/PermitRootLogin no/' \
	/mnt/etc/ssh/sshd_config
grep -q '^PasswordAuthentication yes' /mnt/etc/ssh/sshd_config || echo 'PasswordAuthentication yes' >> /mnt/etc/ssh/sshd_config
grep -q '^UseDNS no' /mnt/etc/ssh/sshd_config || echo 'UseDNS no' >> /mnt/etc/ssh/sshd_config
grep -q '^PermitRootLogin no' /mnt/etc/ssh/sshd_config || echo 'PermitRootLogin no' >> /mnt/etc/ssh/sshd_config

# Mount virtual filesystems and finish configuration inside the chroot.
for fs in dev proc sys run; do
	mount --rbind "/$fs" "/mnt/$fs"
	mount --make-rslave "/mnt/$fs"
done
cp /etc/resolv.conf /mnt/etc/resolv.conf

chroot /mnt /bin/bash -euo pipefail << 'CHROOTEOF'
# Reconfigure all installed packages first so shadow, PAM, locales, and dracut
# are set up before creating the user and setting its password.
xbps-reconfigure -fa

useradd -m -G wheel -s /bin/bash ` + user + `
printf '%s:%s\n' '` + user + `' '` + password + `' | chpasswd -c SHA512
grep -q '^` + user + `:\$' /etc/shadow
echo '` + user + ` ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

# Enable Void Linux's standard runit services: dhcpcd for networking, sshd,
# and serial getty on ttyS0.
ln -sf /etc/sv/dhcpcd /etc/runit/runsvdir/default/dhcpcd
ln -sf /etc/sv/sshd /etc/runit/runsvdir/default/sshd
if [ -d /etc/sv/` + gettySvc + ` ]; then
	ln -sf /etc/sv/` + gettySvc + ` /etc/runit/runsvdir/default/` + gettySvc + `
fi

` + grubInstallCmds + `
update-grub
rm -rf /var/cache/xbps/*
CHROOTEOF

for fs in run sys proc dev; do
	umount -R "/mnt/$fs" || true
done
umount /mnt/boot/efi
umount /mnt
sync
`
	tc.Logf("installing Void Linux onto /dev/vda...")
	if err := qemubuild.SSHRunStdin(sc, "bash", installScript, tc.Logf); err != nil {
		return fmt.Errorf("Void Linux install failed: %w", err)
	}

	tc.Logf("shutting down installer VM...")
	_ = qemubuild.SSHRun(sc, "poweroff", tc.Logf)
	sc.Close()
	return vm.wait(ctx, 3*time.Minute)
}

// verify boots the installed disk image without the ISO and checks SSH,
// runit/dhcpcd networking, and installed tools.
func verify(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, ramMB, cpus string) error {
	tc.Logf("booting installed Void Linux (%s) to verify...", arch)
	start := time.Now()
	vm, port, err := startVM(ctx, tc, arch, tmpDir, "void-verify", work, ramMB, cpus, nil, true)
	if err != nil {
		return err
	}
	defer vm.kill()

	sc, err := qemubuild.WaitForSSH(ctx, port, user, []ssh.AuthMethod{ssh.Password(password)}, 10*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available after install: %w", err)
	}
	defer sc.Close()

	tc.Logf("SSH ready after %v", time.Since(start).Round(time.Millisecond))
	for _, c := range []string{
		"cat /etc/os-release",
		"uname -r",
		"df -h /",
		"go version",
		"git --version",
		"sudo true",
		"sudo sv status dhcpcd sshd",
		"ip -4 addr show",
		"cat /etc/resolv.conf",
	} {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			return fmt.Errorf("check %q failed: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo poweroff", tc.Logf)
	sc.Close()
	return vm.wait(ctx, 3*time.Minute)
}

// buildVM is a running build VM paired with its serial console.
type buildVM struct {
	vm      *qemubuild.VM
	con     *console
	logf    func(string, ...any)
	stopped bool
}

// startVM boots work in QEMU with extra arguments and connects to its serial
// console.
func startVM(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, name, work, ramMB, cpus string, extra []string, useUEFI bool) (*buildVM, int, error) {
	port, err := qemubuild.FreeTCPPort()
	if err != nil {
		return nil, 0, err
	}
	sock := filepath.Join(tmpDir, name+".sock")
	tc.Logf("booting %s (%s)...", name, arch)
	bin, machine, cpu := qemu.BootDefaultsForArch(arch)
	args := []string{
		"-name", name,
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", work),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
		"-chardev", fmt.Sprintf("socket,id=ser0,path=%s,server=on,wait=on", sock),
		"-display", "none",
	}
	if arch == "arm64" && !useUEFI {
		args = append(args,
			"-device", "virtio-serial-pci",
			"-device", "virtconsole,chardev=ser0",
		)
	} else {
		args = append(args, "-serial", "chardev:ser0")
	}
	if arch == "arm64" && useUEFI {
		fw := qemu.FindARM64Firmware()
		if fw == "" {
			return nil, 0, fmt.Errorf("arm64 UEFI firmware not found (install qemu-efi-aarch64)")
		}
		args = append(args, "-bios", fw)
	}
	args = append(args, extra...)
	vm, err := qemubuild.StartRawVM(ctx, bin, args, "", tc.Output(), tc.Logf)
	if err != nil {
		return nil, 0, err
	}
	bv := &buildVM{vm: vm, logf: tc.Logf}
	for {
		c, err := net.Dial("unix", sock)
		if err == nil {
			bv.con = newConsole(c, tc.Logf)
			return bv, port, nil
		}
		select {
		case err := <-vm.Done:
			bv.stopped = true
			return nil, 0, fmt.Errorf("QEMU exited before its console connected: %v", err)
		case <-ctx.Done():
			bv.kill()
			return nil, 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// wait waits up to timeout for the VM to power off.
func (v *buildVM) wait(ctx context.Context, timeout time.Duration) error {
	if v.stopped {
		return nil
	}
	select {
	case err := <-v.vm.Done:
		v.stopped = true
		if v.con != nil {
			_ = v.con.Close()
		}
		if err != nil {
			v.logf("QEMU exited with error: %v", err)
		}
		return nil
	case <-ctx.Done():
		v.kill()
		return ctx.Err()
	case <-time.After(timeout):
		v.kill()
		return fmt.Errorf("VM did not power off within %v", timeout)
	}
}

// kill stops QEMU and waits for it to exit.
func (v *buildVM) kill() {
	if v.stopped {
		return
	}
	v.vm.Kill()
	<-v.vm.Done
	v.stopped = true
	if v.con != nil {
		_ = v.con.Close()
	}
}

// console is a guest's serial console.
type console struct {
	c    net.Conn
	logf func(string, ...any)

	mu   sync.Mutex
	cond *sync.Cond
	buf  bytes.Buffer // output since the last send
	err  error        // read error, once set
}

func newConsole(c net.Conn, logf func(string, ...any)) *console {
	con := &console{c: c, logf: logf}
	con.cond = sync.NewCond(&con.mu)
	go con.read()
	return con
}

func (con *console) Close() error { return con.c.Close() }

func (con *console) read() {
	br := bufio.NewReader(con.c)
	var line []byte
	for {
		b, err := br.ReadByte()
		con.mu.Lock()
		if err != nil {
			con.err = err
			con.cond.Broadcast()
			con.mu.Unlock()
			return
		}
		con.buf.WriteByte(b)
		con.cond.Broadcast()
		con.mu.Unlock()
		switch b {
		case '\n':
			con.logf("console: %s", strings.TrimRight(string(line), "\r"))
			line = line[:0]
		default:
			line = append(line, b)
		}
	}
}

// send types s and Enter, discarding the output so far.
func (con *console) send(s string) error {
	con.mu.Lock()
	con.buf.Reset()
	con.mu.Unlock()
	if _, err := io.WriteString(con.c, s+"\r"); err != nil {
		return fmt.Errorf("writing to console: %w", err)
	}
	return nil
}

// waitFor waits up to timeout for the console to print substr since the last
// send, and returns that output.
func (con *console) waitFor(ctx context.Context, substr string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() {
		con.mu.Lock()
		con.cond.Broadcast()
		con.mu.Unlock()
	})
	defer timer.Stop()
	stop := context.AfterFunc(ctx, func() {
		con.mu.Lock()
		con.cond.Broadcast()
		con.mu.Unlock()
	})
	defer stop()

	con.mu.Lock()
	defer con.mu.Unlock()
	for !bytes.Contains(con.buf.Bytes(), []byte(substr)) {
		if con.err != nil {
			return "", fmt.Errorf("waiting for %q on the console: %w", substr, con.err)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("waiting for %q on the console: timed out after %v", substr, timeout)
		}
		con.cond.Wait()
	}
	return con.buf.String(), nil
}

// run runs cmd at the serial console's shell and returns an error if it exits
// non-zero.
func (con *console) run(ctx context.Context, cmd string) error {
	const marker = "__CIDONE__"
	con.logf("  console$ %s", cmd)
	// Split the marker in shell syntax so the echoed command line does not
	// match waitFor before cmd actually finishes.
	if err := con.send(cmd + `; echo "__CIDONE""__ $?"`); err != nil {
		return err
	}
	out, err := con.waitFor(ctx, marker+" ", 2*time.Minute)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(out[strings.LastIndex(out, marker+" "):], "\n") {
		if time.Now().After(deadline) {
			return fmt.Errorf("console command %q: timed out waiting for status newline", cmd)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		con.mu.Lock()
		out = con.buf.String()
		readErr := con.err
		con.mu.Unlock()
		if readErr != nil && !strings.Contains(out[strings.LastIndex(out, marker+" "):], "\n") {
			return fmt.Errorf("console command %q: %w", cmd, readErr)
		}
	}
	i := strings.LastIndex(out, marker+" ")
	rest := out[i+len(marker)+1:]
	status := strings.TrimSpace(strings.SplitN(rest, "\n", 2)[0])
	if status != "0" {
		return fmt.Errorf("console command %q failed: status %q", cmd, status)
	}
	return nil
}
