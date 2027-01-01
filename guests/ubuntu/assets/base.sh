#!/usr/bin/env bash
# base.sh builds the base Ubuntu rootfs (debootstrap + provision.sh)
# and packs it into /rootfs-base.tar.zst on the container's overlay so docker
# commit captures one compressed archive instead of 100k+ small files.
# Scripts are bind-mounted at /scripts (read-only).
set -euo pipefail

if [[ ! -f /.dockerenv ]]; then
    echo "ERROR: This script must run inside a container" >&2
    exit 1
fi

CODENAME="${UBUNTU_CODENAME:-noble}"
ARCH="${UBUNTU_ARCH:-amd64}"
MIRROR="https://archive.ubuntu.com/ubuntu/"
if [[ "$ARCH" != "amd64" && "$ARCH" != "i386" ]]; then
    MIRROR="https://ports.ubuntu.com/ubuntu-ports/"
fi

echo "127.0.0.1 $(hostname)" >> /etc/hosts

echo "=== base.sh: debootstrap ($CODENAME/$ARCH) ==="
INCLUDE_PKGS="eatmydata,openssh-server,systemd,unzip,rsync,apt,curl,git,ca-certificates,gnupg,iputils-ping,sudo,iproute2"
case "$CODENAME" in
    jammy)    INCLUDE_PKGS="${INCLUDE_PKGS},libicu70" ;;
    noble)    INCLUDE_PKGS="${INCLUDE_PKGS},libicu74" ;;
    resolute) INCLUDE_PKGS="${INCLUDE_PKGS},libicu78" ;;
esac
DEBOOTSTRAP_ARGS=(--variant=minbase --arch="$ARCH" --include "$INCLUDE_PKGS")
if [[ -d /deb-cache ]]; then
    DEBOOTSTRAP_ARGS+=(--cache-dir=/deb-cache)
fi
DEBOOTSTRAP_SCRIPT=""
if [[ ! -e "/usr/share/debootstrap/scripts/$CODENAME" ]]; then
    DEBOOTSTRAP_SCRIPT="/usr/share/debootstrap/scripts/gutsy"
fi
eatmydata debootstrap "${DEBOOTSTRAP_ARGS[@]}" "$CODENAME" /scratch/rootfs "$MIRROR" ${DEBOOTSTRAP_SCRIPT:+"$DEBOOTSTRAP_SCRIPT"}

mkdir -p /scratch/rootfs/mnt/scripts
mount --bind /scripts /scratch/rootfs/mnt/scripts
mount --bind /proc /scratch/rootfs/proc
mount --bind /sys /scratch/rootfs/sys
mount --bind /dev /scratch/rootfs/dev
mount --bind /dev/pts /scratch/rootfs/dev/pts

if [[ -d /deb-cache ]]; then
    mkdir -p /deb-cache/partial
    mount --bind /deb-cache /scratch/rootfs/var/cache/apt/archives
fi

echo "=== base.sh: running provision.sh in chroot ==="
chroot /scratch/rootfs /bin/bash /mnt/scripts/provision.sh
echo "=== base.sh: provision.sh done ==="

echo "=== base.sh: unmounting bind mounts ==="
if [[ -d /deb-cache ]]; then
    umount /scratch/rootfs/var/cache/apt/archives
fi
umount /scratch/rootfs/dev/pts
umount /scratch/rootfs/dev
umount /scratch/rootfs/sys
umount /scratch/rootfs/proc
umount /scratch/rootfs/mnt/scripts
rmdir /scratch/rootfs/mnt/scripts

echo "=== base.sh: packing rootfs tar.zst ==="
tar --zstd --xattrs -cf /rootfs-base.tar.zst -C /scratch/rootfs .
echo "=== base.sh: done ($(du -sh /rootfs-base.tar.zst | cut -f1)) ==="
