// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/guests/ubuntu"
)

//go:embed assets/kernel-config-android
var aospKernelConfigAndroid []byte

const (
	aospKernelVersion  = "6.18.71"
	aospKernelTarball  = "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-" + aospKernelVersion + ".tar.xz"
	aospDockerImageTag = "ostopia-aosp-build:1"
)

// aospPatchKernelPy applies the minimal upstream Linux 6.18 compatibility
// tweaks needed by Android 14-17 Cuttlefish userspace across QEMU, thv-kvm,
// and AWS Nitro:
//  1. DRM_RENDER_ALLOW on dumb-buffer ioctls so minigbm's virtgpu_dumb and
//     vkms dumb backends work on /dev/dri/renderD128 alongside hwcomposer-3.
//  2. ASHMEM_GET_SIZE / PIN / UNPIN compat ioctls on mm/shmem.c so Android 16+
//     libcutils has_memfd_support() succeeds without out-of-tree /dev/ashmem.
//  3. Expose DRIVER_RENDER, RGBA/BGRA 32-bit plane formats, and driver name
//     "vkms" on drivers/gpu/drm/tiny/bochs.c so Cuttlefish minigbm and
//     drm_hwcomposer render directly onto thv-kvm's Bochs display (1234:1111)
//     without affecting virtio_gpu on QEMU or Nitro.
const aospPatchKernelPy = `#!/usr/bin/env python3
drm_path = "drivers/gpu/drm/drm_ioctl.c"
drm = open(drm_path).read()
for fn in (
    ("DRM_IOCTL_MODE_CREATE_DUMB", "drm_mode_create_dumb_ioctl"),
    ("DRM_IOCTL_MODE_MAP_DUMB", "drm_mode_mmap_dumb_ioctl"),
    ("DRM_IOCTL_MODE_DESTROY_DUMB", "drm_mode_destroy_dumb_ioctl"),
):
    old = f"DRM_IOCTL_DEF({fn[0]}, {fn[1]}, 0)"
    new = f"DRM_IOCTL_DEF({fn[0]}, {fn[1]}, DRM_RENDER_ALLOW)"
    assert old in drm, f"missing {old} in {drm_path}"
    drm = drm.replace(old, new, 1)
open(drm_path, "w").write(drm)

shmem_path = "mm/shmem.c"
shmem = open(shmem_path).read()
needle = "static const struct file_operations shmem_file_operations = {\n"
assert needle in shmem, f"missing {needle!r} in {shmem_path}"
compat_fn = """/* Android 16+ libcutils ashmem-memfd compat ioctls. */
static long shmem_ashmem_compat_ioctl(struct file *file, unsigned int cmd, unsigned long arg)
{
\tswitch (cmd) {
\tcase 0x7704: /* ASHMEM_GET_SIZE */
\t\treturn i_size_read(file_inode(file));
\tcase 0x7706: /* ASHMEM_GET_PROT_MASK */
\t\treturn 0x7; /* PROT_READ | PROT_WRITE | PROT_EXEC */
\tcase 0x7707: /* ASHMEM_PIN */
\tcase 0x7708: /* ASHMEM_UNPIN */
\tcase 0x7709: /* ASHMEM_GET_PIN_STATUS */
\t\treturn 0;
\tdefault:
\t\treturn -ENOTTY;
\t}
}

"""
shmem = shmem.replace(needle, compat_fn + needle + "\t.unlocked_ioctl\t= shmem_ashmem_compat_ioctl,\n", 1)
open(shmem_path, "w").write(shmem)

bochs_path = "drivers/gpu/drm/tiny/bochs.c"
bochs = open(bochs_path).read()
for old, new in (
    (
        "\tcase DRM_FORMAT_XRGB8888:\n",
        "\tcase DRM_FORMAT_XRGB8888:\n\tcase DRM_FORMAT_ARGB8888:\n\tcase DRM_FORMAT_ABGR8888:\n\tcase DRM_FORMAT_XBGR8888:\n",
    ),
    (
        "static const uint32_t bochs_primary_plane_formats[] = {\n\tDRM_FORMAT_XRGB8888,\n\tDRM_FORMAT_BGRX8888,\n};",
        "static const uint32_t bochs_primary_plane_formats[] = {\n\tDRM_FORMAT_XRGB8888,\n\tDRM_FORMAT_ARGB8888,\n\tDRM_FORMAT_ABGR8888,\n\tDRM_FORMAT_XBGR8888,\n\tDRM_FORMAT_BGRX8888,\n};",
    ),
    (
        "\t.driver_features\t= DRIVER_GEM | DRIVER_MODESET | DRIVER_ATOMIC,\n",
        "\t.driver_features\t= DRIVER_GEM | DRIVER_MODESET | DRIVER_ATOMIC | DRIVER_RENDER,\n",
    ),
    (
        '\t.name\t\t\t= "bochs-drm",\n',
        '\t.name\t\t\t= "vkms",\n',
    ),
    (
        "\tdrm_connector_attach_edid_property(connector);\n",
        "\t/* Omit empty EDID=0 property so Android 14 RanchuHwc loadEdid succeeds without EDID. */\n",
    ),
    (
        "\treturn drm_atomic_helper_check_crtc_primary_plane(crtc_state);\n",
        "\treturn 0;\n",
    ),
):
    assert old in bochs, f"missing {old!r} in {bochs_path}"
    bochs = bochs.replace(old, new, 1)
open(bochs_path, "w").write(bochs)
`

const aospBuildDockerfile = `FROM ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential gcc-aarch64-linux-gnu gcc-x86-64-linux-gnu \
    bc bison flex dwarves curl ca-certificates xz-utils kmod cpio \
    libelf-dev libssl-dev openssl libdw-dev python3 erofs-utils \
    && rm -rf /var/lib/apt/lists/*
`

func ensureAOSPDockerImage(ctx context.Context, tc *buildy.TargetContext) error {
	dir, err := os.MkdirTemp("", "ostopia-aosp-docker-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(aospBuildDockerfile), 0o644); err != nil {
		return err
	}
	return tc.Command(ctx, "docker", "build", "-q", "-t", aospDockerImageTag, dir)
}

// ensureAOSPKernel builds (or reuses from cacheDir) the shared vanilla Linux
// 6.18.71 Android kernel (bzImage on amd64, Image on arm64, both EFI-stub
// enabled for direct boot across QEMU, thv-kvm, and AWS Nitro).
func ensureAOSPKernel(ctx context.Context, tc *buildy.TargetContext, cacheRoot, arch string) (kernelPath string, err error) {
	baseCfg, addCfg, archAddCfg, err := ubuntu.KernelConfigFiles(arch)
	if err != nil {
		return "", fmt.Errorf("loading ubuntu kernel config for %s: %w", arch, err)
	}
	h := sha256.New()
	h.Write([]byte(aospKernelVersion + ":" + arch + ":bzImage\n"))
	h.Write(baseCfg)
	h.Write(addCfg)
	h.Write(archAddCfg)
	h.Write(aospKernelConfigAndroid)
	h.Write([]byte(aospPatchKernelPy))
	tag := fmt.Sprintf("%s-%s-%x", aospKernelVersion, arch, h.Sum(nil)[:6])

	kDir := filepath.Join(cacheRoot, "android-aosp-kernel", tag)
	kernelPath = filepath.Join(kDir, "kernel")
	if _, err := os.Stat(kernelPath); err == nil {
		tc.Logf("reusing cached Android AOSP %s kernel in %s", arch, kDir)
		return kernelPath, nil
	}

	if err := ensureAOSPDockerImage(ctx, tc); err != nil {
		return "", fmt.Errorf("building AOSP Docker image: %w", err)
	}

	workDir, err := os.MkdirTemp("", "ostopia-aosp-kbuild-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)

	inDir := filepath.Join(workDir, "in")
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	var mergedCfg []byte
	mergedCfg = append(mergedCfg, baseCfg...)
	mergedCfg = append(mergedCfg, '\n')
	mergedCfg = append(mergedCfg, addCfg...)
	mergedCfg = append(mergedCfg, '\n')
	mergedCfg = append(mergedCfg, archAddCfg...)
	mergedCfg = append(mergedCfg, '\n')
	mergedCfg = append(mergedCfg, aospKernelConfigAndroid...)
	if err := os.WriteFile(filepath.Join(inDir, "dotconfig"), mergedCfg, 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(inDir, "patch_kernel.py"), []byte(aospPatchKernelPy), 0o755); err != nil {
		return "", err
	}

	buildScript := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
mkdir -p /build && cd /build
curl -fsSL --retry 3 %q -o linux.tar.xz
tar xf linux.tar.xz && rm linux.tar.xz
cd linux-%s
python3 /in/patch_kernel.py
cp /in/dotconfig .config

HOST_ARCH="$(uname -m)"
if [ %q = "arm64" ]; then
    KARCH=arm64
    CC_PREFIX=""
    if [ "$HOST_ARCH" != "aarch64" ]; then
        CC_PREFIX="aarch64-linux-gnu-"
    fi
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" olddefconfig
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" -j"$(nproc)" Image
    cp arch/arm64/boot/Image /out/kernel
else
    KARCH=x86_64
    CC_PREFIX=""
    if [ "$HOST_ARCH" != "x86_64" ]; then
        CC_PREFIX="x86_64-linux-gnu-"
    fi
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" olddefconfig
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" -j"$(nproc)" bzImage
    cp arch/x86/boot/bzImage /out/kernel
fi
chmod 644 /out/kernel
`, aospKernelTarball, aospKernelVersion, arch)

	if err := os.WriteFile(filepath.Join(inDir, "build.sh"), []byte(buildScript), 0o755); err != nil {
		return "", err
	}

	tc.Logf("compiling Linux %s Android kernel (%s) in Docker...", aospKernelVersion, arch)
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", inDir+":/in:ro",
		"-v", outDir+":/out",
		aospDockerImageTag, "bash", "/in/build.sh"); err != nil {
		return "", fmt.Errorf("compiling AOSP kernel (%s): %w", arch, err)
	}

	if err := os.MkdirAll(kDir, 0o755); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(outDir, "kernel"))
	if err != nil {
		return "", err
	}
	tmp := kernelPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, kernelPath); err != nil {
		return "", err
	}
	return kernelPath, nil
}

// extractEROFSFile reads a single file (such as "build.prop" or
// "etc/build.prop") out of an EROFS filesystem image using fsck.erofs inside
// the AOSP Docker helper container so the host needs no erofs-utils package.
func extractEROFSFile(ctx context.Context, tc *buildy.TargetContext, erofsImgPath, relPath string) ([]byte, error) {
	if err := ensureAOSPDockerImage(ctx, tc); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("", "ostopia-erofs-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	absImg, err := filepath.Abs(erofsImgPath)
	if err != nil {
		return nil, err
	}
	cmd := fmt.Sprintf("fsck.erofs --extract=/tmp/ex --no-preserve /in/part.img >/dev/null && cp /tmp/ex/%s /out/file && chmod 644 /out/file", relPath)
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", absImg+":/in/part.img:ro",
		"-v", tmpDir+":/out",
		aospDockerImageTag, "bash", "-c", cmd); err != nil {
		return nil, fmt.Errorf("fsck.erofs /%s from %s: %w", relPath, erofsImgPath, err)
	}
	return os.ReadFile(filepath.Join(tmpDir, "file"))
}
