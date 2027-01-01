// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

const debian386DockerTag = "ostopia-debian-386-build:1"

const debian386Dockerfile = `FROM debian:bookworm
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    debootstrap e2fsprogs qemu-utils cpio gzip xz-utils ca-certificates \
    && rm -rf /var/lib/apt/lists/*
`

const debian386BuildScript = `#!/bin/bash
set -euo pipefail

ROOT=/tmp/rootfs
rm -rf "$ROOT"
mkdir -p "$ROOT"

echo "Running debootstrap (i386 bookworm)..."
debootstrap --arch=i386 --variant=minbase \
  --include=systemd-sysv,systemd-resolved,openssh-server,sudo,git,curl,ca-certificates,iproute2,iputils-ping,kmod,udev,dbus,initramfs-tools,linux-image-686,e2fsprogs,util-linux,procps,netbase,locales,tzdata \
  bookworm "$ROOT" http://deb.debian.org/debian

# Bake VirtIO and ext4 drivers directly into the initramfs so direct-kernel
# boots mount /dev/vda immediately across QEMU, thv-kvm, thv-nitro, and WHPX.
cat > "$ROOT/etc/initramfs-tools/modules" <<'EOF'
virtio
virtio_ring
virtio_pci
virtio_blk
virtio_net
ext4
EOF
sed -i 's/^COMPRESS=.*/COMPRESS=gzip/' "$ROOT/etc/initramfs-tools/initramfs.conf" || true
echo 'COMPRESS=gzip' >> "$ROOT/etc/initramfs-tools/initramfs.conf"

# Configure networking (systemd-networkd DHCP on VirtIO NIC), DNS, hostname,
# fstab, serial console, SSH, sudo, and cigocacher.
echo "debian-386" > "$ROOT/etc/hostname"
cat > "$ROOT/etc/hosts" <<'EOF'
127.0.0.1 localhost
127.0.1.1 debian-386
::1 localhost ip6-localhost ip6-loopback
EOF

cat > "$ROOT/etc/fstab" <<'EOF'
/dev/vda / ext4 defaults,noatime 0 1
EOF

mkdir -p "$ROOT/etc/systemd/network"
cat > "$ROOT/etc/systemd/network/10-dhcp.network" <<'EOF'
[Match]
Name=en* eth*

[Network]
DHCP=yes
EOF

cat > "$ROOT/etc/ssh/sshd_config.d/99-ostopia.conf" <<'EOF'
PasswordAuthentication yes
KbdInteractiveAuthentication yes
PermitRootLogin yes
UseDNS no
EOF

install -m 0755 /in/cigocacher "$ROOT/usr/local/bin/cigocacher"
mkdir -p "$ROOT/etc/profile.d"
cat > "$ROOT/etc/profile.d/cigocacher.sh" <<'EOF'
export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"
EOF

# Finish system configuration inside the i386 chroot (x86_64 host kernels run
# i386 userland natively).
mount -t proc proc "$ROOT/proc"
mount -t sysfs sys "$ROOT/sys"
mount --bind /dev "$ROOT/dev"
cleanup() {
  umount "$ROOT/dev" 2>/dev/null || true
  umount "$ROOT/sys" 2>/dev/null || true
  umount "$ROOT/proc" 2>/dev/null || true
}
trap cleanup EXIT

chroot "$ROOT" /bin/bash -euo pipefail <<'CHROOT'
export DEBIAN_FRONTEND=noninteractive
echo "en_US.UTF-8 UTF-8" > /etc/locale.gen
locale-gen
echo "LANG=en_US.UTF-8" > /etc/default/locale

useradd -m -s /bin/bash -G sudo debian
echo "debian:admin" | chpasswd
echo "root:admin" | chpasswd
echo "debian ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/debian
chmod 0440 /etc/sudoers.d/debian

systemctl enable systemd-networkd.service
systemctl enable systemd-resolved.service
systemctl enable ssh.service
systemctl enable serial-getty@ttyS0.service

ln -sf /run/systemd/resolve/stub-resolv.conf /etc/resolv.conf
mkdir -p /run/sshd
ssh-keygen -A

update-initramfs -u -k all
apt-get clean
rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*
CHROOT

cleanup
trap - EXIT

KVER=$(ls "$ROOT/boot"/vmlinuz-* | sort | tail -n 1)
IVER=$(ls "$ROOT/boot"/initrd.img-* | sort | tail -n 1)
cp "$KVER" /out/kernel
cp "$IVER" /out/initrd.img
chmod 0644 /out/kernel /out/initrd.img

echo "Building 4G sparse ext4 rootfs via mke2fs -d..."
truncate -s 4G /tmp/rootfs.ext4
mke2fs -q -t ext4 -L rootfs -d "$ROOT" -F /tmp/rootfs.ext4
e2fsck -f -p /tmp/rootfs.ext4 || true

echo "Converting ext4 image to cluster-compressed zstd disk.qcow2..."
qemu-img convert -c -f raw -O qcow2 -o cluster_size=65536,compression_type=zstd /tmp/rootfs.ext4 /out/disk.qcow2
chmod 0644 /out/disk.qcow2
rm -f /tmp/rootfs.ext4
rm -rf "$ROOT"
`

type debian386Builder struct {
	softfloat bool
}

// Debian12_386 returns the builder for the Debian 12 (bookworm) 32-bit x86
// (i386) server image with modern host CPU features.
func Debian12_386() ostopia.Builder { return debian386Builder{softfloat: false} }

// Debian12Softfloat386 returns the minimal i686 (no-SSE/SSE2) variant that
// shares the Debian 12 (bookworm) i386 image bytes while masking SIMD features.
func Debian12Softfloat386() ostopia.Builder { return debian386Builder{softfloat: true} }

func (b debian386Builder) Spec() image.Spec {
	if b.softfloat {
		return image.Spec{OS: "linux", Distro: "debian-softfloat", Version: "12", Arch: "386"}
	}
	return image.Spec{OS: "linux", Distro: "debian", Version: "12", Arch: "386"}
}

func (b debian386Builder) Aliases() []string {
	if b.softfloat {
		return []string{"debian-softfloat", "debian-softfloat-386", "debian-12-softfloat", "debian-i686"}
	}
	return []string{"debian-386", "debian-12-386", "debian-bookworm-386", "debian-i386"}
}

func (b debian386Builder) Desc() string {
	if b.softfloat {
		return "Debian 12 (bookworm) 386 softfloat (minimal i686, no SSE/SSE2; shares linux-debian-12-386 image)"
	}
	return "Debian 12 (bookworm) 386 (i686 kernel + GO386=softfloat cigocacher)"
}

func (b debian386Builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	if b.softfloat {
		// This variant shares the built disk, kernel, and initrd of
		// linux-debian-12-386 via vmboot.Profile.ImageSpec; delegate build/push
		// targets to the base spec so callers never emit duplicate images.
		base := Debian12_386()
		spec := b.Spec()
		bd.Target("build", &buildy.Target{
			Desc:      fmt.Sprintf("Build shared base image %s for %s", base.Spec().ID(), spec.ID()),
			AlwaysRun: true,
			Run: func(ctx context.Context, tc *buildy.TargetContext) error {
				sub := buildy.New()
				if err := base.Register(sub, cfg); err != nil {
					return err
				}
				return sub.Execute(ctx, buildy.RunOptions{Verbose: true}, "build")
			},
		})
		bd.Target("push", &buildy.Target{
			Desc:      fmt.Sprintf("Push shared base image %s for %s", base.Spec().ID(), spec.ID()),
			AlwaysRun: true,
			Run: func(ctx context.Context, tc *buildy.TargetContext) error {
				sub := buildy.New()
				if err := base.Register(sub, cfg); err != nil {
					return err
				}
				return sub.Execute(ctx, buildy.RunOptions{Verbose: true}, "push")
			},
		})
		return nil
	}

	spec := b.Spec()
	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"docker"},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: "kernel",
			InitrdFile: "initrd.img",
		},
		UploadFiles: []string{"disk.qcow2", "kernel", "initrd.img"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildDebian12_386(ctx, tc, cfg, vd)
		},
	})
	return nil
}

func buildDebian12_386(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, vd *ostopia.VersionDir) error {
	work, err := os.MkdirTemp("", "ostopia-debian386-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	dockerDir := filepath.Join(work, "docker")
	inDir := filepath.Join(work, "in")
	if err := os.MkdirAll(dockerDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dockerDir, "Dockerfile"), []byte(debian386Dockerfile), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inDir, "build.sh"), []byte(debian386BuildScript), 0o755); err != nil {
		return err
	}

	tc.Logf("building Debian 12 i386 Docker build image %s...", debian386DockerTag)
	if err := tc.Command(ctx, "docker", "build", "-q", "-t", debian386DockerTag, dockerDir); err != nil {
		return fmt.Errorf("docker build %s: %w", debian386DockerTag, err)
	}

	cacherBin := filepath.Join(inDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/386, GO386=softfloat)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherBin, "linux", "386", "-s -w"); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	tc.Logf("assembling Debian 12 (bookworm) i386 rootfs + kernel + initrd in Docker...")
	if err := tc.Command(ctx, "docker", "run", "--rm", "--privileged",
		"-v", inDir+":/in:ro",
		"-v", vd.Dir+":/out",
		debian386DockerTag, "bash", "/in/build.sh"); err != nil {
		return fmt.Errorf("building Debian 12 i386 image: %w", err)
	}
	return nil
}
