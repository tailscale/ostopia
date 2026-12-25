#!/usr/bin/env bash
# build.sh builds the Nitro Sandbox host kernel as a .deb file in the
# directory $1. It does the AWS steps (see README.md), with the config of
# the Ubuntu linux-aws kernel. The Makefile runs it as root in an
# ubuntu:24.04 container, and sets the variables. It also writes the build
# metadata to manifest.json.
set -euo pipefail
out=$1

# The kernel config and the .deb file are for the architecture of the
# container. Make sure that it is the one in the .deb file name. The
# variable is not ARCH, because the kernel make reads ARCH from the
# environment, and the kernel name for amd64 is x86.
if [ "$(dpkg --print-architecture)" != "$DEB_ARCH" ]; then
    echo "container is $(dpkg --print-architecture), not $DEB_ARCH" >&2
    exit 1
fi

apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    bc bison build-essential ca-certificates cpio curl debhelper dpkg-dev \
    flex gawk kmod libdw-dev libelf-dev libssl-dev python3 rsync xz-utils zstd >/dev/null
mkdir -p /build
cd /build

# The ci-linux hosts run the Ubuntu linux-aws kernel. Its config is in its
# linux-modules package.
ubuntu=$(apt-cache depends linux-image-aws | grep -oP 'Depends: linux-image-\K[0-9]\S*')
apt-get download -qq "linux-modules-$ubuntu"
dpkg-deb --fsys-tarfile linux-modules-*.deb | tar -xO "./boot/config-$ubuntu" > ubuntu.config

curl -fsSLO "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-$KERNEL_VERSION.tar.xz"
echo "$KERNEL_SHA256  linux-$KERNEL_VERSION.tar.xz" | sha256sum -c
# PATCHES is a list of <commit>:<sha256>. Get all patches and check them
# before the kernel source changes.
mkdir patches
for p in $PATCHES; do
    commit=${p%%:*}
    curl -fsSL -o "patches/$commit.patch" "$AL_COMMIT/$commit.patch"
    echo "${p#*:}  patches/$commit.patch" | sha256sum -c
done
tar xf "linux-$KERNEL_VERSION.tar.xz"
cd "linux-$KERNEL_VERSION"
for p in $PATCHES; do
    patch -p1 -s < "../patches/${p%%:*}.patch"
done

cp ../ubuntu.config .config
# The Ubuntu config can be for a newer kernel. Since Linux 7.0, NFSv4.1 is
# always on, and the config has no NFS_V4_1. In 6.18, NFS_V4_1 is off by
# default and NFS_V4_2 needs it. Thus make olddefconfig removes both, and
# the S3 Files mount (NFSv4.2) fails with "incorrect mount option".
scripts/config -e VIRT_DRIVERS -e NITRO_ENCLAVES --set-val CMA_AREAS 20 \
    -m VSOCKETS -m VIRTIO_VSOCKETS -m VHOST_VSOCK -e NFS_V4_1 -e NFS_V4_2
# The Ubuntu config refers to certificates that only the Ubuntu kernel
# source has. Debug info makes the build slower. The "-nitro" release name
# makes the kernel easy to find on a host.
scripts/config --set-str SYSTEM_TRUSTED_KEYS "" --set-str SYSTEM_REVOCATION_KEYS "" \
    -d DEBUG_INFO_DWARF5 -e DEBUG_INFO_NONE --set-str LOCALVERSION -nitro
make olddefconfig
# Without VIRT_DRIVERS, make olddefconfig removes NITRO_ENCLAVES, and does
# not tell.
grep -qx CONFIG_NITRO_ENCLAVES=y .config
# make olddefconfig also removes NFS_V4_2 without NFS_V4_1, and does not tell.
grep -qx CONFIG_NFS_V4_2=y .config

# The package version has the build time, so that a new build replaces an
# old one.
KDEB_PKGVERSION="$KERNEL_VERSION-$(date -u +%Y%m%d%H%M%S)" make -j"$(nproc)" bindeb-pkg
cp ../linux-image-"$KERNEL_VERSION"-nitro_*_"$DEB_ARCH".deb "$out/$DEB"

cat > "$out/manifest.json" <<EOF
{
  "version": "$VERSION",
  "timestamp": "$TIMESTAMP",
  "gitHash": "$GIT_HASH",
  "buildURL": "$BUILD_URL",
  "arch": "$DEB_ARCH",
  "kernelVersion": "$KERNEL_VERSION",
  "kernelSHA256": "$KERNEL_SHA256",
  "patchBaseURL": "$AL_COMMIT",
  "patches": [$(for p in $PATCHES; do printf '%s{"commit": "%s", "sha256": "%s"}' "${sep:-}" "${p%%:*}" "${p#*:}"; sep=', '; done)],
  "ubuntuConfig": "linux-modules-$ubuntu",
  "deb": "$DEB",
  "debSHA256": "$(sha256sum "$out/$DEB" | cut -d' ' -f1)"
}
EOF
chown "$HOST_UID:$HOST_GID" "$out"/*
