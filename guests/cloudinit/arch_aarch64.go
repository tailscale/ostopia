// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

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
	archARM64TarballName = "ArchLinuxARM-aarch64-latest.tar.gz"
	archARM64TarballURL  = "http://os.archlinuxarm.org/os/" + archARM64TarballName
	archARM64DockerImage = "ubuntu:24.04"
)

type archARM64Builder struct{}

// ArchARM64 returns the builder for the Arch Linux ARM (arm64) UEFI CI guest image.
func ArchARM64() ostopia.Builder { return archARM64Builder{} }

func (archARM64Builder) Spec() image.Spec {
	return image.Spec{OS: "linux", Distro: "arch", Version: "rolling", Arch: "arm64"}
}

func (archARM64Builder) Aliases() []string {
	return []string{"arch-arm64", "arch-rolling-arm64"}
}

func (archARM64Builder) Desc() string {
	return "Arch Linux ARM"
}

func (b archARM64Builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	tarball := filepath.Join(cfg.CacheRoot, "arch-image", "arm64", archARM64TarballName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"docker", "sfdisk", "mkfs.fat"},
		Downloads: []ostopia.DownloadSpec{{
			Dest: tarball,
			URL:  archARM64TarballURL,
		}},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildArchARM64(ctx, tc, cfg, tarball, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildArchARM64(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, tarball, outQCOW2 string) error {
	aavmf := qemu.FindARM64Firmware()
	if aavmf == "" {
		return fmt.Errorf("AAVMF arm64 UEFI firmware not found (install qemu-efi-aarch64)")
	}

	tmpDir, err := os.MkdirTemp("", "arch-arm64-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Cross-compile cigocacher for linux/arm64 before assembling the rootfs.
	cigocacherBin := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/arm64)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cigocacherBin, "linux", "arm64", ""); err != nil {
		return fmt.Errorf("building cigocacher: %w", err)
	}

	signer, pubKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return fmt.Errorf("generating ephemeral SSH key: %w", err)
	}
	pubKeyPath := filepath.Join(tmpDir, "bootstrap_key.pub")
	if err := os.WriteFile(pubKeyPath, []byte(pubKey), 0o644); err != nil {
		return err
	}

	// Unpack the Arch Linux ARM tarball and populate root.ext4 inside a
	// container so root ownership, SUID bits, and symlinks are preserved
	// without requiring host sudo.
	tc.Logf("unpacking %s and building initial ext4 rootfs in %s...", filepath.Base(tarball), archARM64DockerImage)
	unpackScript := `set -eu
mkdir -p /tmp/rootfs
tar --warning=no-unknown-keyword -xzpf /in/rootfs.tar.gz -C /tmp/rootfs

cp /tmp/rootfs/boot/Image /work/Image
cp /tmp/rootfs/boot/initramfs-linux.img /work/initramfs-linux.img

mkdir -p /tmp/rootfs/boot/efi /tmp/rootfs/usr/local/bin /tmp/rootfs/root/.ssh \
  /tmp/rootfs/etc/systemd/network /tmp/rootfs/etc/ssh/sshd_config.d \
  /tmp/rootfs/etc/systemd/system/multi-user.target.wants

install -m 0755 /work/cigocacher /tmp/rootfs/usr/local/bin/cigocacher
install -m 0600 /work/bootstrap_key.pub /tmp/rootfs/root/.ssh/authorized_keys
chmod 0700 /tmp/rootfs/root/.ssh

cat > /tmp/rootfs/etc/fstab << 'EOF'
LABEL=arch-root  /          ext4  defaults,noatime  0 1
LABEL=ARCH-EFI   /boot/efi  vfat  defaults,umask=0077  0 2
EOF

cat > /tmp/rootfs/etc/systemd/network/20-wired.network << 'EOF'
[Match]
Type=ether

[Network]
DHCP=yes
EOF

cat > /tmp/rootfs/etc/ssh/sshd_config.d/10-ci.conf << 'EOF'
PermitRootLogin prohibit-password
UseDNS no
EOF

ln -sf /usr/lib/systemd/system/sshd.service /tmp/rootfs/etc/systemd/system/multi-user.target.wants/sshd.service
ln -sf /usr/lib/systemd/system/systemd-networkd.service /tmp/rootfs/etc/systemd/system/multi-user.target.wants/systemd-networkd.service
ln -sf /usr/lib/systemd/system/systemd-resolved.service /tmp/rootfs/etc/systemd/system/multi-user.target.wants/systemd-resolved.service
echo arch-ci > /tmp/rootfs/etc/hostname

mke2fs -q -t ext4 -F -L arch-root -d /tmp/rootfs /work/root.ext4 4G
chown "$HOST_UID:$HOST_GID" /work/Image /work/initramfs-linux.img /work/root.ext4
`
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-e", fmt.Sprintf("HOST_UID=%d", os.Getuid()),
		"-e", fmt.Sprintf("HOST_GID=%d", os.Getgid()),
		"-v", tarball+":/in/rootfs.tar.gz:ro",
		"-v", tmpDir+":/work",
		archARM64DockerImage, "bash", "-c", unpackScript,
	); err != nil {
		return fmt.Errorf("unpacking Arch Linux ARM rootfs: %w", err)
	}

	// Build a 512 MiB FAT32 EFI System Partition and assemble the 20 GiB GPT
	// raw disk image.
	const (
		espStartSector  = 2048
		espSectors      = 1048576 // 512 MiB
		rootStartSector = espStartSector + espSectors
		diskSizeBytes   = 20 << 30
	)
	espImg := filepath.Join(tmpDir, "esp.fat")
	if err := createSparseFile(espImg, espSectors*512); err != nil {
		return err
	}
	if err := tc.Command(ctx, "mkfs.fat", "-F", "32", "-n", "ARCH-EFI", espImg); err != nil {
		return fmt.Errorf("mkfs.fat ESP: %w", err)
	}

	rawDisk := filepath.Join(tmpDir, "disk.raw")
	if err := createSparseFile(rawDisk, diskSizeBytes); err != nil {
		return err
	}
	sfdiskScript := fmt.Sprintf(
		"label: gpt\nstart=%d, size=%d, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name=\"EFI\"\nstart=%d, type=0FC63DAF-8483-4772-8E79-3D69D8477DE4, name=\"arch-root\"\n",
		espStartSector, espSectors, rootStartSector,
	)
	sfdiskCmd := exec.CommandContext(ctx, "sfdisk", "--quiet", rawDisk)
	sfdiskCmd.Stdin = strings.NewReader(sfdiskScript)
	if out, err := sfdiskCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("partitioning raw disk with sfdisk: %w\n%s", err, out)
	}
	tc.Logf("writing ESP and rootfs partitions into 20 GiB GPT disk...")
	if err := copySparseAtOffset(espImg, rawDisk, espStartSector*512); err != nil {
		return fmt.Errorf("copying ESP into disk: %w", err)
	}
	if err := copySparseAtOffset(filepath.Join(tmpDir, "root.ext4"), rawDisk, rootStartSector*512); err != nil {
		return fmt.Errorf("copying rootfs into disk: %w", err)
	}
	_ = os.Remove(filepath.Join(tmpDir, "root.ext4"))
	_ = os.Remove(espImg)

	bin, machine, cpu := qemu.BootDefaultsForArch("arm64")
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "2")
	isTCG := strings.Contains(machine, "accel=tcg")
	bootTimeout := 3 * time.Minute
	if isTCG {
		bootTimeout = 8 * time.Minute
	}

	// Stage 1 boots the extracted Arch ARM kernel directly so we can resize
	// the rootfs, run pacman-key/pacman -Syu, install GRUB arm64-efi into the
	// ESP, and configure the arch CI user.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	s1Log := filepath.Join(tmpDir, "stage1.log")
	s1Args := []string{
		"-name", "arch-arm64-stage1",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-kernel", filepath.Join(tmpDir, "Image"),
		"-initrd", filepath.Join(tmpDir, "initramfs-linux.img"),
		"-append", "root=LABEL=arch-root rw console=ttyAMA0,115200",
		"-device", "virtio-rng-pci",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=hd0,cache=writeback", rawDisk),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-serial", "file:" + s1Log,
		"-display", "none",
	}
	tc.Logf("Stage 1: booting Arch Linux ARM via direct kernel (SSH port %d)...", sshPort)
	vm1, err := qemubuild.StartRawVM(ctx, bin, s1Args, s1Log, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting Stage 1 VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, bootTimeout, tc.Logf)
	if err != nil {
		vm1.Kill()
		return fmt.Errorf("Stage 1 SSH wait: %w", err)
	}

	tc.Logf("Stage 1: running Arch Linux ARM provisioning script...")
	if err := qemubuild.SSHRunStdin(sc, "bash -euo pipefail", archARM64SetupScript, tc.Logf); err != nil {
		sc.Close()
		vm1.Kill()
		return fmt.Errorf("Stage 1 setup script: %w", err)
	}
	_ = qemubuild.SSHRun(sc, "sync && systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm1.Wait(2 * time.Minute); err != nil {
		vm1.Kill()
	}

	// Convert and compact the raw disk to the final QCOW2 output.
	tc.Logf("converting and compacting disk to %s...", outQCOW2)
	if err := qemubuild.CompactQCOW2(ctx, tc, rawDisk, outQCOW2); err != nil {
		return fmt.Errorf("compacting qcow2: %w", err)
	}

	// Stage 2 verifies a clean UEFI boot through AAVMF (no -kernel/-initrd)
	// and runs the standard Arch Linux verification commands over SSH.
	vPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	s2Log := filepath.Join(tmpDir, "stage2.log")
	s2Args := []string{
		"-name", "arch-arm64-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", aavmf),
		"-device", "virtio-rng-pci",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", outQCOW2),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", vPort),
		"-serial", "file:" + s2Log,
		"-display", "none",
	}
	tc.Logf("Stage 2: verifying UEFI boot over SSH (port %d)...", vPort)
	vm2, err := qemubuild.StartRawVM(ctx, bin, s2Args, s2Log, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting Stage 2 verify VM: %w", err)
	}
	vsc, err := qemubuild.WaitForSSH(ctx, vPort, "arch", []ssh.AuthMethod{ssh.Password("admin")}, bootTimeout, tc.Logf)
	if err != nil {
		vm2.Kill()
		return fmt.Errorf("Stage 2 UEFI SSH verify: %w", err)
	}
	for _, cmd := range []string{
		"cat /etc/os-release",
		"uname -m | grep -x aarch64",
		"df -h /",
		"go version",
		"git --version",
		"sudo true",
		"systemctl is-active systemd-networkd systemd-resolved",
		"networkctl status --no-pager",
	} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(vsc, cmd, tc.Logf); err != nil {
			vsc.Close()
			vm2.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	_ = qemubuild.SSHRun(vsc, "sudo systemctl poweroff", tc.Logf)
	vsc.Close()
	if err := vm2.Wait(2 * time.Minute); err != nil {
		vm2.Kill()
	}
	return nil
}

func createSparseFile(path string, size int64) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func copySparseAtOffset(srcPath, dstPath string, dstOffset int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer dst.Close()

	buf := make([]byte, 1<<20)
	var pos int64
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			allZero := true
			for _, b := range buf[:n] {
				if b != 0 {
					allZero = false
					break
				}
			}
			if !allZero {
				if _, werr := dst.WriteAt(buf[:n], dstOffset+pos); werr != nil {
					return werr
				}
			}
			pos += int64(n)
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

const archARM64SetupScript = `
resize2fs /dev/vda2
mountpoint -q /boot/efi || mount -L ARCH-EFI /boot/efi

pacman-key --init
pacman-key --populate archlinuxarm
pacman -Syu --noconfirm git go curl sudo grub efibootmgr

# Ensure VirtIO PCI storage and network drivers are always included in the
# initramfs so the image boots identically across QEMU, thv-kvm, thv-hvf,
# and AWS Graviton Nitro Sandboxes.
if grep -q '^MODULES=' /etc/mkinitcpio.conf; then
	sed -i 's/^MODULES=.*/MODULES=(virtio_pci virtio_blk virtio_net)/' /etc/mkinitcpio.conf
else
	echo 'MODULES=(virtio_pci virtio_blk virtio_net)' >> /etc/mkinitcpio.conf
fi
mkinitcpio -P

# Create the standard arch CI user and remove the default alarm user.
if ! id -u arch >/dev/null 2>&1; then
	useradd -m -s /bin/bash -G wheel arch
fi
echo 'arch:admin' | chpasswd
if id -u alarm >/dev/null 2>&1; then
	userdel -r alarm || true
fi
mkdir -p /etc/sudoers.d
echo 'arch ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

mkdir -p /etc/profile.d
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

systemctl enable systemd-networkd systemd-resolved sshd

# Install GRUB arm64-efi to the removable EFI fallback path so UEFI firmware
# boots without relying on persistent NVRAM BootOrder entries. Leave the
# kernel cmdline free of hardcoded console= so ACPI SPCR selects ttyAMA0 on
# QEMU/KVM/HVF and ttyS0 on AWS Graviton Nitro automatically.
grub-install --target=arm64-efi --efi-directory=/boot/efi --bootloader-id=ARCH --removable --no-nvram
if [ -f /etc/default/grub ]; then
	sed -i -E 's/^#?GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	sed -i -E 's/^#?GRUB_CMDLINE_LINUX_DEFAULT=.*/GRUB_CMDLINE_LINUX_DEFAULT=""/' /etc/default/grub
fi
grub-mkconfig -o /boot/grub/grub.cfg
test -s /boot/efi/EFI/BOOT/BOOTAA64.EFI

rm -rf /var/cache/pacman/pkg/*
mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /root/.ssh/authorized_keys /home/arch/.ssh/authorized_keys
`
