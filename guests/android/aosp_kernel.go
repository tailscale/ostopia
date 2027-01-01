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

//go:embed assets/kernel-config-android515
var aosp515KernelConfig []byte

//go:embed assets/xt_quota2.c
var aosp515XtQuota2C []byte

//go:embed assets/xt_quota2.h
var aosp515XtQuota2H []byte

const (
	aospKernelVersion    = "6.18.71"
	aospKernelTarball    = "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-" + aospKernelVersion + ".tar.xz"
	aosp515KernelVersion = "5.15.227"
	aosp515KernelTarball = "https://cdn.kernel.org/pub/linux/kernel/v5.x/linux-" + aosp515KernelVersion + ".tar.xz"
	aospDockerImageTag   = "ostopia-aosp-build:1"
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

// aosp515PatchKernelPy applies minimal Android 11/12/13 compatibility patches
// to upstream Linux 5.15 LTS. It enables DRM_RENDER_ALLOW on dumb-buffer
// ioctls for minigbm virtgpu_dumb on renderD128, adds the AOSP android13-5.15
// xt_quota2 netfilter match required by Android 12/13 netd, and converts
// drivers/gpu/drm/tiny/bochs.c from DRM_GEM_VRAM_DRIVER (which lacks DMA-BUF
// PRIME export and is capped at 16 MiB VRAM) to DRM_GEM_SHMEM_DRIVER_OPS with
// DRIVER_RENDER, RGBA/BGRA formats, and the "virtio_gpu" driver name so
// thv-kvm's Bochs display (1234:1111) works with Android 11/12/13 minigbm and
// SurfaceFlinger RenderEngine.
const aosp515PatchKernelPy = `#!/usr/bin/env python3
import re, shutil

drm_path = "drivers/gpu/drm/drm_ioctl.c"
drm = open(drm_path).read()
for ioctl_name, fn_name in (
    ("DRM_IOCTL_MODE_CREATE_DUMB", "drm_mode_create_dumb_ioctl"),
    ("DRM_IOCTL_MODE_MAP_DUMB", "drm_mode_mmap_dumb_ioctl"),
    ("DRM_IOCTL_MODE_DESTROY_DUMB", "drm_mode_destroy_dumb_ioctl"),
):
    pat = re.compile(rf"DRM_IOCTL_DEF\({ioctl_name},\s*{fn_name},\s*([^)]+)\)")
    m = pat.search(drm)
    assert m, f"missing {ioctl_name} in {drm_path}"
    flags = m.group(1).strip()
    if "DRM_RENDER_ALLOW" not in flags:
        new_flags = "DRM_RENDER_ALLOW" if flags == "0" else f"{flags} | DRM_RENDER_ALLOW"
        drm = drm[:m.start()] + f"DRM_IOCTL_DEF({ioctl_name}, {fn_name}, {new_flags})" + drm[m.end():]
open(drm_path, "w").write(drm)

shutil.copyfile("/in/xt_quota2.c", "net/netfilter/xt_quota2.c")
shutil.copyfile("/in/xt_quota2.h", "include/linux/netfilter/xt_quota2.h")

kcfg_path = "net/netfilter/Kconfig"
kcfg = open(kcfg_path).read()
if "NETFILTER_XT_MATCH_QUOTA2" not in kcfg:
    needle = "config NETFILTER_XT_MATCH_QUOTA\n"
    assert needle in kcfg, f"missing {needle!r} in {kcfg_path}"
    snippet = """config NETFILTER_XT_MATCH_QUOTA2
	tristate '"quota2" match support'
	depends on NETFILTER_ADVANCED
	help
	  This option adds the Android xt_quota2 netfilter match.

config NETFILTER_XT_MATCH_QUOTA2_LOG
	bool '"quota2" NFLOG support'
	depends on NETFILTER_XT_MATCH_QUOTA2
	default y
	help
	  Enable netlink notifications on quota2 expiry.

"""
    kcfg = kcfg.replace(needle, snippet + needle, 1)
    open(kcfg_path, "w").write(kcfg)

mk_path = "net/netfilter/Makefile"
mk = open(mk_path).read()
if "xt_quota2.o" not in mk:
    needle = "obj-$(CONFIG_NETFILTER_XT_MATCH_QUOTA) += xt_quota.o\n"
    assert needle in mk, f"missing {needle!r} in {mk_path}"
    mk = mk.replace(needle, needle + "obj-$(CONFIG_NETFILTER_XT_MATCH_QUOTA2) += xt_quota2.o\n", 1)
    open(mk_path, "w").write(mk)

tiny_kcfg_path = "drivers/gpu/drm/tiny/Kconfig"
tiny_kcfg = open(tiny_kcfg_path).read()
old_bk = "config DRM_BOCHS\n\ttristate \"DRM Support for bochs dispi vga interface (qemu stdvga)\"\n\tdepends on DRM && PCI && MMU\n\tselect DRM_KMS_HELPER\n"
assert old_bk in tiny_kcfg, f"missing DRM_BOCHS in {tiny_kcfg_path}"
if "select DRM_GEM_SHMEM_HELPER" not in tiny_kcfg.split(old_bk, 1)[1].split("config ", 1)[0]:
    tiny_kcfg = tiny_kcfg.replace(old_bk, old_bk + "\tselect DRM_GEM_SHMEM_HELPER\n", 1)
    open(tiny_kcfg_path, "w").write(tiny_kcfg)

bochs_path = "drivers/gpu/drm/tiny/bochs.c"
bochs = open(bochs_path).read()
for old, new in (
    (
        "#include <drm/drm_gem_vram_helper.h>\n",
        "#include <linux/dma-buf-map.h>\n#include <drm/drm_damage_helper.h>\n#include <drm/drm_format_helper.h>\n#include <drm/drm_gem_atomic_helper.h>\n#include <drm/drm_gem_shmem_helper.h>\n",
    ),
    (
        "\tcase DRM_FORMAT_XRGB8888:\n",
        "\tcase DRM_FORMAT_XRGB8888:\n\tcase DRM_FORMAT_ARGB8888:\n\tcase DRM_FORMAT_ABGR8888:\n\tcase DRM_FORMAT_XBGR8888:\n",
    ),
    (
        "static const uint32_t bochs_formats[] = {\n\tDRM_FORMAT_XRGB8888,\n\tDRM_FORMAT_BGRX8888,\n};",
        "static const uint32_t bochs_formats[] = {\n\tDRM_FORMAT_XRGB8888,\n\tDRM_FORMAT_ARGB8888,\n\tDRM_FORMAT_ABGR8888,\n\tDRM_FORMAT_XBGR8888,\n\tDRM_FORMAT_BGRX8888,\n};",
    ),
    (
        """static void bochs_plane_update(struct bochs_device *bochs, struct drm_plane_state *state)
{
\tstruct drm_gem_vram_object *gbo;
\ts64 gpu_addr;

\tif (!state->fb || !bochs->stride)
\t\treturn;

\tgbo = drm_gem_vram_of_gem(state->fb->obj[0]);
\tgpu_addr = drm_gem_vram_offset(gbo);
\tif (WARN_ON_ONCE(gpu_addr < 0))
\t\treturn; /* Bug: we didn't pin the BO to VRAM in prepare_fb. */

\tbochs_hw_setbase(bochs,
\t\t\t state->crtc_x,
\t\t\t state->crtc_y,
\t\t\t state->fb->pitches[0],
\t\t\t state->fb->offsets[0] + gpu_addr);
\tbochs_hw_setformat(bochs, state->fb->format);
}""",
        """static void bochs_plane_update(struct bochs_device *bochs, struct drm_plane_state *state)
{
\tstruct drm_shadow_plane_state *shadow_plane_state = to_drm_shadow_plane_state(state);
\tstruct drm_framebuffer *fb = state->fb;
\tstruct drm_rect rect;
\tint idx;

\tif (!fb || !bochs->stride || !bochs->fb_map)
\t\treturn;
\tif (!drm_dev_enter(bochs->dev, &idx))
\t\treturn;

\tbochs_hw_setbase(bochs, state->crtc_x, state->crtc_y, fb->pitches[0], 0);
\tbochs_hw_setformat(bochs, fb->format);
\trect.x1 = 0;
\trect.y1 = 0;
\trect.x2 = min_t(int, fb->width, bochs->xres);
\trect.y2 = min_t(int, fb->height, bochs->yres);
\tif (shadow_plane_state->data[0].vaddr && rect.x2 > 0 && rect.y2 > 0)
\t\tdrm_fb_memcpy_dstclip(bochs->fb_map, fb->pitches[0],
\t\t\t\t      shadow_plane_state->data[0].vaddr, fb, &rect);
\tdrm_dev_exit(idx);
}""",
    ),
    (
        "\t.prepare_fb = drm_gem_vram_simple_display_pipe_prepare_fb,\n\t.cleanup_fb = drm_gem_vram_simple_display_pipe_cleanup_fb,\n",
        "\tDRM_GEM_SIMPLE_DISPLAY_PIPE_SHADOW_PLANE_FUNCS,\n",
    ),
    (
        "\tif (mode_cmd->pixel_format != DRM_FORMAT_XRGB8888 &&\n\t    mode_cmd->pixel_format != DRM_FORMAT_BGRX8888)\n",
        "\tif (mode_cmd->pixel_format != DRM_FORMAT_XRGB8888 &&\n\t    mode_cmd->pixel_format != DRM_FORMAT_ARGB8888 &&\n\t    mode_cmd->pixel_format != DRM_FORMAT_ABGR8888 &&\n\t    mode_cmd->pixel_format != DRM_FORMAT_XBGR8888 &&\n\t    mode_cmd->pixel_format != DRM_FORMAT_BGRX8888)\n",
    ),
    (
        "\t.mode_valid = drm_vram_helper_mode_valid,\n",
        "",
    ),
    (
        "\tret = drmm_vram_helper_init(dev, bochs->fb_base, bochs->fb_size);\n\tif (ret)\n\t\treturn ret;\n",
        "",
    ),
    (
        "\t.driver_features\t= DRIVER_GEM | DRIVER_MODESET | DRIVER_ATOMIC,\n",
        "\t.driver_features\t= DRIVER_GEM | DRIVER_MODESET | DRIVER_ATOMIC | DRIVER_RENDER,\n",
    ),
    (
        '\t.name\t\t\t= "bochs-drm",\n',
        '\t.name\t\t\t= "virtio_gpu",\n',
    ),
    (
        "\tDRM_GEM_VRAM_DRIVER,\n",
        "\tDRM_GEM_SHMEM_DRIVER_OPS,\n",
    ),
):
    assert old in bochs, f"missing {old!r} in {bochs_path}"
    bochs = bochs.replace(old, new, 1)
open(bochs_path, "w").write(bochs)
`

// ensureAOSP515Kernel builds (or returns from cache) the shared Linux 5.15 LTS
// Android kernel for Android 11, 12, and 13 (amd64 bzImage or arm64 Image).
func ensureAOSP515Kernel(ctx context.Context, tc *buildy.TargetContext, cacheRoot, arch string) (string, error) {
	h := sha256.New()
	h.Write([]byte(aosp515KernelVersion + ":" + arch + "\n"))
	h.Write(aosp515KernelConfig)
	h.Write([]byte(aosp515PatchKernelPy))
	h.Write(aosp515XtQuota2C)
	h.Write(aosp515XtQuota2H)
	tag := fmt.Sprintf("%s-%s-%x", aosp515KernelVersion, arch, h.Sum(nil)[:6])

	kDir := filepath.Join(cacheRoot, "android-aosp-kernel", tag)
	kernelPath := filepath.Join(kDir, "kernel")
	if _, err := os.Stat(kernelPath); err == nil {
		tc.Logf("reusing cached Android 5.15 %s kernel in %s", arch, kDir)
		return kernelPath, nil
	}

	if err := ensureAOSPDockerImage(ctx, tc); err != nil {
		return "", fmt.Errorf("building AOSP Docker image: %w", err)
	}

	workDir, err := os.MkdirTemp("", "ostopia-aosp515-kbuild-*")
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
	for name, data := range map[string][]byte{
		"config-a515":   aosp515KernelConfig,
		"patch_k515.py": []byte(aosp515PatchKernelPy),
		"xt_quota2.c":   aosp515XtQuota2C,
		"xt_quota2.h":   aosp515XtQuota2H,
	} {
		if err := os.WriteFile(filepath.Join(inDir, name), data, 0o644); err != nil {
			return "", err
		}
	}

	buildScript := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
mkdir -p /build && cd /build
curl -fsSL --retry 3 %q -o linux.tar.xz
tar xf linux.tar.xz && rm linux.tar.xz
cd linux-%s
python3 /in/patch_k515.py

HOST_ARCH="$(uname -m)"
if [ %q = "arm64" ]; then
    KARCH=arm64
    CC_PREFIX=""
    if [ "$HOST_ARCH" != "aarch64" ]; then
        CC_PREFIX="aarch64-linux-gnu-"
    fi
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" defconfig
    cat /in/config-a515 >> .config
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" olddefconfig
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" -j"$(nproc)" Image
    cp arch/arm64/boot/Image /out/kernel
else
    KARCH=x86_64
    CC_PREFIX=""
    if [ "$HOST_ARCH" != "x86_64" ]; then
        CC_PREFIX="x86_64-linux-gnu-"
    fi
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" defconfig
    cat /in/config-a515 >> .config
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" olddefconfig
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" -j"$(nproc)" bzImage
    cp arch/x86/boot/bzImage /out/kernel
fi
chmod 644 /out/kernel
`, aosp515KernelTarball, aosp515KernelVersion, arch)

	if err := os.WriteFile(filepath.Join(inDir, "build.sh"), []byte(buildScript), 0o755); err != nil {
		return "", err
	}

	tc.Logf("compiling Linux %s Android 11-13 kernel (%s) in Docker...", aosp515KernelVersion, arch)
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", inDir+":/in:ro",
		"-v", outDir+":/out",
		aospDockerImageTag, "bash", "/in/build.sh"); err != nil {
		return "", fmt.Errorf("compiling Android 5.15 kernel (%s): %w", arch, err)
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
