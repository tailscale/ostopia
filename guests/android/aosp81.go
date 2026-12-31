// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

//go:embed assets/kernel-config-android81
var aosp81KernelConfig []byte

const (
	// This vanilla Linux 5.15 LTS kernel provides staging ashmem and cgroup v1
	// hierarchies expected by Android 8.1 (API 27) over modern VirtIO 1.0 PCI.
	aosp81KernelVersion = "5.15.227"
	aosp81KernelTarball = "https://cdn.kernel.org/pub/linux/kernel/v5.x/linux-" + aosp81KernelVersion + ".tar.xz"

	// These official Google Android 8.1.0 (API 27) SDK system images provide
	// the base system, vendor, and ramdisk partitions.
	sdk27AMD64Name   = "x86_64-27_r01.zip"
	sdk27AMD64URL    = "https://dl.google.com/android/repository/sys-img/android/" + sdk27AMD64Name
	sdk27AMD64SHA256 = "40b5a99b4515c32e06ffd7df4939befb22b83f4df9c6b122b8eea2cfeef553e4"
	sdk27ARM64Name   = "arm64-v8a-27_r02.zip"
	sdk27ARM64URL    = "https://dl.google.com/android/repository/sys-img/android/" + sdk27ARM64Name
	sdk27ARM64SHA256 = "5e079c20e557c6e0191932aea2e832a340b7ed66fbfa8b87f6141517cc73992c"

	// This official Google Android 10 (API 29) arm64 SDK image supplies the
	// 64-bit arm64 SwiftShader EGL/GLES libraries missing from API 27 arm64.
	sdk29ARM64Name   = "arm64-v8a-29_r08.zip"
	sdk29ARM64URL    = "https://dl.google.com/android/repository/sys-img/android/" + sdk29ARM64Name
	sdk29ARM64SHA256 = "7fd1610e16a69ac2e202278e82077de134ce404fe099d872019f69f3a340acdd"
)

const aosp81FstabEarly = `/dev/block/vda1 /system ext4 ro wait
/dev/block/vda2 /vendor ext4 ro wait
`

const aosp81FstabMain = `/dev/block/vda3 /cache ext4 noatime,nosuid,nodev,errors=panic wait
/dev/block/vda4 /data ext4 noatime,nosuid,nodev,errors=panic wait,check,quota
`

const aosp81InitZygote64 = `service zygote /system/bin/app_process64 -Xzygote /system/bin --zygote --start-system-server --socket-name=zygote
    class main
    priority -20
    user root
    group root readproc
    socket zygote stream 660 root system
    onrestart write /sys/android_power/request_state wake
    onrestart write /sys/power/state on
    onrestart restart audioserver
    onrestart restart cameraserver
    onrestart restart media
    onrestart restart netd
    onrestart restart wificond
    writepid /dev/cpuset/foreground/tasks
`

const aosp81InitRanchuRC = `on early-init
    mount debugfs debugfs /sys/kernel/debug mode=755
    setprop ro.hardware.gralloc default
    setprop ro.hardware.egl swiftshader
    setprop ro.sf.lcd_density 320
    setprop ro.opengles.version 131072
    setprop debug.sf.nobootanimation 1
    setprop ro.setupwizard.mode DISABLED
    setprop ro.adb.secure 0
    setprop persist.adb.tcp.port 5555
    setprop service.adb.tcp.port 5555

on fs
    mount_all /fstab.ranchu

on init
    symlink /system/bin /bin
    symlink /data/var /var

on post-fs-data
    setprop vold.post_fs_data_done 1
    mkdir /data/var 0755 root root
    mkdir /data/var/run 0755 root root
    mkdir /data/var/run/netns 0755 root root
    mkdir /data/misc/wifi 0770 wifi wifi
    mkdir /data/misc/wifi/sockets 0770 wifi wifi
    mkdir /data/misc/dhcp 0770 dhcp dhcp
    chown dhcp dhcp /data/misc/dhcp
    start cisshd

on boot
    chown root system /sys/power/wake_lock
    chown root system /sys/power/wake_unlock
    write /sys/power/wake_lock emulator_wake_lock
    setprop ro.radio.use-ppp no
    setprop ro.radio.noril yes
    setprop ro.build.product generic
    setprop ro.product.device generic
    setprop ro.hardware.audio.primary goldfish
    setprop status.battery.state Slow
    setprop status.battery.level 100
    setprop ro.hwui.texture_cache_size 72
    setprop ro.hwui.layer_cache_size 48
    setprop ro.hwui.r_buffer_cache_size 8
    setprop ro.hwui.path_cache_size 32
    setprop ro.hwui.gradient_cache_size 1
    setprop ro.hwui.drop_shadow_cache_size 6
    setprop ro.hwui.texture_cache_flushrate 0.4
    setprop ro.hwui.text_small_cache_width 1024
    setprop ro.hwui.text_small_cache_height 1024
    setprop ro.hwui.text_large_cache_width 2048
    setprop ro.hwui.text_large_cache_height 1024
    start dhcpclient_def
    start adbd

service cisshd /system/bin/cisshd --listen=:22 --user=android --password=admin --home=/data/local/tmp
    class core
    user root
    group root
    seclabel u:r:su:s0
    setenv HOSTNAME android
    disabled

service dhcpclient_def /vendor/bin/dhcpclient -i eth0
    user root
    group root
    disabled
`

var aosp81DropHALs = []string{
	"android.hardware.sensors",
	"android.hardware.power",
	"android.hardware.gnss",
	"android.hardware.radio",
	"android.hardware.radio.deprecated",
	"android.hardware.biometrics.fingerprint",
	"android.hardware.camera.provider",
}

var aosp81SwiftShaderLibs = []string{
	"libEGL_swiftshader.so",
	"libGLESv1_CM_swiftshader.so",
	"libGLESv2_swiftshader.so",
}

var aosp81HALBlockRE = regexp.MustCompile(`(?s)\s*<hal\b[^>]*>.*?</hal>`)

type aosp81Builder struct {
	arch string // "amd64" or "arm64"
}

// NewAOSP81 returns the builder for the Android 8.1 (Oreo) AOSP amd64 image.
func NewAOSP81() ostopia.Builder { return aosp81Builder{arch: "amd64"} }

// NewAOSP81ARM64 returns the builder for the Android 8.1 (Oreo) AOSP arm64 image.
func NewAOSP81ARM64() ostopia.Builder { return aosp81Builder{arch: "arm64"} }

func (b aosp81Builder) Spec() image.Spec {
	return image.Spec{OS: "android", Distro: "aosp", Version: "8.1", Arch: b.arch}
}

func (b aosp81Builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"android-8.1-arm64", "android-aosp-8.1-arm64", "aosp-8.1-arm64"}
	}
	return []string{"android-8.1", "android-aosp-8.1", "aosp-8.1"}
}

func (b aosp81Builder) Desc() string {
	return fmt.Sprintf("Android 8.1 (Oreo) AOSP (%s)", b.arch)
}

func (b aosp81Builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	cacheDir := filepath.Join(cfg.CacheRoot, "android-aosp")

	var sdk27, sdk29 ostopia.DownloadSpec
	if b.arch == "arm64" {
		sdk27 = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, sdk27ARM64Name), URL: sdk27ARM64URL, SHA256: sdk27ARM64SHA256}
		sdk29 = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, sdk29ARM64Name), URL: sdk29ARM64URL, SHA256: sdk29ARM64SHA256}
	} else {
		sdk27 = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, sdk27AMD64Name), URL: sdk27AMD64URL, SHA256: sdk27AMD64SHA256}
	}
	downloads := []ostopia.DownloadSpec{sdk27}
	if sdk29.URL != "" {
		downloads = append(downloads, sdk29)
	}

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"docker", "mke2fs", "debugfs", "e2fsck", "resize2fs"},
		Downloads:    downloads,
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: "kernel",
			InitrdFile: "initrd.img",
		},
		UploadFiles: []string{"disk.qcow2", "kernel", "initrd.img"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return b.build(ctx, tc, cfg, sdk27.Dest, sdk29.Dest, vd)
		},
	})
	return nil
}

// ensureAOSP81Kernel compiles or reuses the cached vanilla Linux 5.15.227 LTS
// kernel for Android 8.1 (bzImage on amd64, Image on arm64).
func ensureAOSP81Kernel(ctx context.Context, tc *buildy.TargetContext, cacheRoot, arch string) (string, error) {
	h := sha256.New()
	h.Write([]byte(aosp81KernelVersion + ":" + arch + "\n"))
	h.Write(aosp81KernelConfig)
	tag := fmt.Sprintf("%s-%s-%x", aosp81KernelVersion, arch, h.Sum(nil)[:6])

	kDir := filepath.Join(cacheRoot, "android-aosp-kernel", tag)
	kernelPath := filepath.Join(kDir, "kernel")
	if _, err := os.Stat(kernelPath); err == nil {
		tc.Logf("reusing cached Android 8.1 %s kernel in %s", arch, kDir)
		return kernelPath, nil
	}

	if err := ensureAOSPDockerImage(ctx, tc); err != nil {
		return "", fmt.Errorf("building AOSP Docker image: %w", err)
	}

	workDir, err := os.MkdirTemp("", "ostopia-aosp81-kbuild-*")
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
	if err := os.WriteFile(filepath.Join(inDir, "config-a81"), aosp81KernelConfig, 0o644); err != nil {
		return "", err
	}

	buildScript := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
mkdir -p /build && cd /build
curl -fsSL --retry 3 %q -o linux.tar.xz
tar xf linux.tar.xz && rm linux.tar.xz
cd linux-%s

HOST_ARCH="$(uname -m)"
if [ %q = "arm64" ]; then
    KARCH=arm64
    CC_PREFIX=""
    if [ "$HOST_ARCH" != "aarch64" ]; then
        CC_PREFIX="aarch64-linux-gnu-"
    fi
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" defconfig
    cat /in/config-a81 >> .config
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
    cat /in/config-a81 >> .config
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" olddefconfig
    make ARCH="$KARCH" CROSS_COMPILE="$CC_PREFIX" -j"$(nproc)" bzImage
    cp arch/x86/boot/bzImage /out/kernel
fi
chmod 644 /out/kernel
`, aosp81KernelTarball, aosp81KernelVersion, arch)

	if err := os.WriteFile(filepath.Join(inDir, "build.sh"), []byte(buildScript), 0o755); err != nil {
		return "", err
	}

	tc.Logf("compiling Linux %s Android 8.1 kernel (%s) in Docker...", aosp81KernelVersion, arch)
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", inDir+":/in:ro",
		"-v", outDir+":/out",
		aospDockerImageTag, "bash", "/in/build.sh"); err != nil {
		return "", fmt.Errorf("compiling Android 8.1 kernel (%s): %w", arch, err)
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

func stripManifestHALs(xmlText string, dropNames []string) string {
	return aosp81HALBlockRE.ReplaceAllStringFunc(xmlText, func(blk string) string {
		for _, name := range dropNames {
			if strings.Contains(blk, "<name>"+name+"</name>") {
				return ""
			}
		}
		return blk
	})
}

func (b aosp81Builder) build(
	ctx context.Context,
	tc *buildy.TargetContext,
	cfg ostopia.Config,
	sdk27Zip, sdk29Zip string,
	vd *ostopia.VersionDir,
) error {
	work, err := os.MkdirTemp(filepath.Dir(vd.Dir), ".aosp81-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	abi := aospABI(b.arch)

	// 1. Build or reuse the Linux 5.15.227 LTS kernel.
	kSrc, err := ensureAOSP81Kernel(ctx, tc, cfg.CacheRoot, b.arch)
	if err != nil {
		return err
	}
	kernelOut := filepath.Join(vd.Dir, "kernel")
	if err := copyFile(kSrc, kernelOut); err != nil {
		return err
	}

	// 2. Cross-compile cisshd and /preinit for the guest architecture.
	cisshdPath := filepath.Join(work, "cisshd")
	tc.Logf("building linux/%s cisshd...", b.arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "linux", b.arch, "-s -w"); err != nil {
		return fmt.Errorf("building cisshd: %w", err)
	}
	preinitPath := filepath.Join(work, "preinit")
	tc.Logf("building linux/%s preinit...", b.arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/android/preinit_a81", preinitPath, "linux", b.arch, "-s -w"); err != nil {
		return fmt.Errorf("building preinit: %w", err)
	}

	// 3. Extract and unwrap GPT-wrapped system.img and vendor.img from SDK 27.
	tc.Logf("extracting system.img and vendor.img from %s...", filepath.Base(sdk27Zip))
	rawSys := filepath.Join(work, "system-raw.img")
	rawVnd := filepath.Join(work, "vendor-raw.img")
	sysImg := filepath.Join(work, "system.ext4")
	vndImg := filepath.Join(work, "vendor.ext4")
	if err := extractZipEntry(sdk27Zip, abi+"/system.img", rawSys); err != nil {
		return err
	}
	if err := extractExt4FromImage(rawSys, sysImg); err != nil {
		return err
	}
	_ = os.Remove(rawSys)
	if err := extractZipEntry(sdk27Zip, abi+"/vendor.img", rawVnd); err != nil {
		return err
	}
	if err := extractExt4FromImage(rawVnd, vndImg); err != nil {
		return err
	}
	_ = os.Remove(rawVnd)

	// 4. Patch system.ext4 with cisshd and debuggable/SwiftShader properties.
	sysLbl := filepath.Join(work, "lbl_sys")
	vndLbl := filepath.Join(work, "lbl_vnd")
	if err := writeLabelFile(sysLbl, "u:object_r:system_file:s0"); err != nil {
		return err
	}
	if err := writeLabelFile(vndLbl, "u:object_r:vendor_file:s0"); err != nil {
		return err
	}
	addCmd := func(src, dst string, mode int, lbl string) string {
		return fmt.Sprintf("rm %s\nwrite %s %s\nsif %s mode 0%o\nsif %s uid 0\nsif %s gid 0\nea_set -f %s %s security.selinux\n",
			dst, src, dst, dst, 0o100000|mode, dst, dst, lbl, dst)
	}

	oldPropDef, err := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", "cat /etc/prop.default", sysImg).Output()
	if err != nil {
		return fmt.Errorf("reading /etc/prop.default: %w", err)
	}
	pdefFile := filepath.Join(work, "prop.default")
	if err := os.WriteFile(pdefFile, []byte(setPropLines(string(oldPropDef), []string{
		"ro.secure=0",
		"ro.debuggable=1",
		"ro.adb.secure=0",
		"persist.sys.usb.config=adb",
		"persist.adb.tcp.port=5555",
		"service.adb.tcp.port=5555",
	})), 0o644); err != nil {
		return err
	}

	oldBP, err := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", "cat /build.prop", sysImg).Output()
	if err != nil {
		return fmt.Errorf("reading /build.prop: %w", err)
	}
	bpKVs := []string{
		"ro.secure=0",
		"ro.debuggable=1",
		"ro.adb.secure=0",
		"persist.adb.tcp.port=5555",
		"service.adb.tcp.port=5555",
		"debug.sf.nobootanimation=1",
		"ro.setupwizard.mode=DISABLED",
		"ro.hardware.gralloc=default",
		"ro.hardware.egl=swiftshader",
		"ro.sf.lcd_density=320",
		"ro.opengles.version=131072",
	}
	if b.arch == "arm64" {
		bpKVs = append(bpKVs,
			"ro.product.cpu.abilist=arm64-v8a",
			"ro.product.cpu.abilist32=",
			"ro.product.cpu.abilist64=arm64-v8a",
			"ro.zygote=zygote64",
		)
	}
	bpFile := filepath.Join(work, "build.prop")
	if err := os.WriteFile(bpFile, []byte(setPropLines(string(oldBP), bpKVs)), 0o644); err != nil {
		return err
	}

	sysCmds := addCmd(pdefFile, "/etc/prop.default", 0o644, sysLbl) +
		addCmd(bpFile, "/build.prop", 0o644, sysLbl) +
		addCmd(cisshdPath, "/bin/cisshd", 0o755, sysLbl) +
		"rm /etc/init/bootanim.rc\n"
	if err := debugfs(ctx, sysImg, sysCmds); err != nil {
		return fmt.Errorf("patching system.ext4: %w", err)
	}

	// 5. Patch vendor.ext4 to remove goldfish_pipe HALs and install SwiftShader.
	oldXML, err := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", "cat /manifest.xml", vndImg).Output()
	if err != nil {
		return fmt.Errorf("reading vendor /manifest.xml: %w", err)
	}
	xmlFile := filepath.Join(work, "manifest.xml")
	if err := os.WriteFile(xmlFile, []byte(stripManifestHALs(string(oldXML), aosp81DropHALs)), 0o644); err != nil {
		return err
	}
	eglCfg := filepath.Join(work, "egl.cfg")
	if err := os.WriteFile(eglCfg, []byte("0 1 swiftshader\n"), 0o644); err != nil {
		return err
	}

	vndCmds := addCmd(xmlFile, "/manifest.xml", 0o644, vndLbl) +
		"rm /etc/init/android.hardware.sensors@1.0-service.rc\n" +
		"rm /etc/init/android.hardware.power@1.0-service.rc\n" +
		"rm /etc/init/android.hardware.gnss@1.0-service.rc\n" +
		"rm /etc/init/android.hardware.biometrics.fingerprint@2.1-service.rc\n" +
		"rm /etc/init/android.hardware.camera.provider@2.4-service.rc\n" +
		"rm /etc/init/rild.rc\n" +
		"rm /lib64/egl/libEGL_emulation.so\n" +
		"rm /lib64/egl/libGLESv1_CM_emulation.so\n" +
		"rm /lib64/egl/libGLESv2_emulation.so\n" +
		"rm /lib/egl/libEGL_emulation.so\n" +
		"rm /lib/egl/libGLESv1_CM_emulation.so\n" +
		"rm /lib/egl/libGLESv2_emulation.so\n" +
		addCmd(eglCfg, "/lib64/egl/egl.cfg", 0o644, vndLbl)

	if b.arch == "amd64" {
		vndCmds += addCmd(eglCfg, "/lib/egl/egl.cfg", 0o644, vndLbl)
	} else {
		// Grow vendor.ext4 by 48 MiB to hold the arm64 SwiftShader libraries (~29 MiB).
		fi, err := os.Stat(vndImg)
		if err != nil {
			return err
		}
		if err := os.Truncate(vndImg, fi.Size()+48*1024*1024); err != nil {
			return err
		}
		_ = exec.CommandContext(ctx, sbinTool("e2fsck"), "-fy", vndImg).Run()
		if err := tc.Command(ctx, sbinTool("resize2fs"), vndImg); err != nil {
			return fmt.Errorf("resize2fs vendor.ext4: %w", err)
		}
		tc.Logf("extracting and patching arm64 SwiftShader libs from %s...", filepath.Base(sdk29Zip))
		ssDir, err := extractPatchedARM64SwiftShader(ctx, work, sdk29Zip)
		if err != nil {
			return err
		}
		for _, so := range aosp81SwiftShaderLibs {
			vndCmds += addCmd(filepath.Join(ssDir, so), "/lib64/egl/"+so, 0o644, vndLbl)
		}
	}
	if err := debugfs(ctx, vndImg, vndCmds); err != nil {
		return fmt.Errorf("patching vendor.ext4: %w", err)
	}

	// 6. Build patched initrd.img by appending our /preinit and ranchu init files.
	origRamdiskGz, err := extractZipEntryBytes(sdk27Zip, abi+"/ramdisk.img")
	if err != nil {
		return err
	}
	zr, err := gzip.NewReader(bytes.NewReader(origRamdiskGz))
	if err != nil {
		return fmt.Errorf("opening ramdisk.img gzip: %w", err)
	}
	origCPIO, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil {
		return fmt.Errorf("decompressing ramdisk.img: %w", err)
	}
	preinitBytes, err := os.ReadFile(preinitPath)
	if err != nil {
		return err
	}
	patchEntries := []cpioEntry{
		{Path: "preinit", Mode: 0o100755, Data: preinitBytes},
		{Path: "fstab.ranchu.early", Mode: 0o100640, Data: []byte(aosp81FstabEarly)},
		{Path: "fstab.ranchu", Mode: 0o100640, Data: []byte(aosp81FstabMain)},
		{Path: "init.ranchu.rc", Mode: 0o100750, Data: []byte(aosp81InitRanchuRC)},
		{Path: "init.zygote64.rc", Mode: 0o100750, Data: []byte(aosp81InitZygote64)},
	}
	if b.arch == "arm64" {
		patchEntries = append(patchEntries, cpioEntry{Path: "init.zygote64_32.rc", Mode: 0o100750, Data: []byte(aosp81InitZygote64)})
	}
	var combined bytes.Buffer
	combined.Write(origCPIO)
	for combined.Len()%4 != 0 {
		combined.WriteByte(0)
	}
	combined.Write(makeCPIONewc(patchEntries))

	var gzBuf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if _, err := zw.Write(combined.Bytes()); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	initrdOut := filepath.Join(vd.Dir, "initrd.img")
	if err := os.WriteFile(initrdOut, gzBuf.Bytes(), 0o644); err != nil {
		return err
	}

	// 7. Assemble the 4-partition GPT disk (vda1=system, vda2=vendor, vda3=cache, vda4=userdata).
	cacheImg := filepath.Join(work, "cache.ext4")
	dataImg := filepath.Join(work, "userdata.ext4")
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", cacheImg, "64M"); err != nil {
		return err
	}
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", dataImg, "550M"); err != nil {
		return err
	}

	mibCeil := func(p string) (uint64, error) {
		fi, err := os.Stat(p)
		if err != nil {
			return 0, err
		}
		return uint64((fi.Size() + 1024*1024 - 1) / (1024 * 1024)), nil
	}
	sysMiB, err := mibCeil(sysImg)
	if err != nil {
		return err
	}
	vndMiB, err := mibCeil(vndImg)
	if err != nil {
		return err
	}
	type partWrite struct {
		spec gptPartSpec
		src  string
	}
	curMiB := uint64(1)
	var layout []partWrite
	for _, p := range []struct {
		name  string
		szMiB uint64
		src   string
	}{
		{"system", sysMiB, sysImg},
		{"vendor", vndMiB, vndImg},
		{"cache", 64, cacheImg},
		{"userdata", 550, dataImg},
	} {
		layout = append(layout, partWrite{
			spec: gptPartSpec{Name: p.name, StartMiB: curMiB, SizeMiB: p.szMiB},
			src:  p.src,
		})
		curMiB += p.szMiB
	}
	totalMiB := curMiB + 2

	gptSpecs := make([]gptPartSpec, len(layout))
	for i, l := range layout {
		gptSpecs[i] = l.spec
	}

	rawDisk := filepath.Join(work, "disk.raw")
	df, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	if err := writeGPT(df, totalMiB, gptSpecs); err != nil {
		df.Close()
		return err
	}
	for _, l := range layout {
		if err := copySparseFileAt(df, l.src, int64(l.spec.StartMiB)*1024*1024); err != nil {
			df.Close()
			return err
		}
	}
	if err := df.Close(); err != nil {
		return err
	}
	_ = os.Remove(sysImg)
	_ = os.Remove(vndImg)
	_ = os.Remove(cacheImg)
	_ = os.Remove(dataImg)

	// 8. Run first-boot settle pass under QEMU so ART dexopt and package scan complete.
	if cfg.ExtraOr("skip-settle", "") != "1" {
		if err := b.settleAndVerify(ctx, tc, work, kernelOut, initrdOut, rawDisk); err != nil {
			return err
		}
	}

	// 9. Compact raw GPT disk to zstd-compressed QCOW2.
	qcow2Out := filepath.Join(vd.Dir, "disk.qcow2")
	tc.Logf("converting settled GPT disk to compacted zstd QCOW2 -> %s...", qcow2Out)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2",
		"-o", "cluster_size=65536,compression_type=zstd", rawDisk, qcow2Out); err != nil {
		return fmt.Errorf("converting disk to qcow2: %w", err)
	}
	if fi, err := os.Stat(qcow2Out); err == nil {
		tc.Logf("built %s (%s)", qcow2Out, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

// extractPatchedARM64SwiftShader extracts the 3 arm64 SwiftShader EGL/GLES
// shared libraries from the Android 10 (API 29) SDK vendor image and patches
// their std::string base-object destructor import (D2Ev -> D1Ev) so they link
// directly against Android 8.1's libc++.so.
func extractPatchedARM64SwiftShader(ctx context.Context, work, sdk29Zip string) (string, error) {
	rawVnd := filepath.Join(work, "sdk29-vendor-raw.img")
	ext4Vnd := filepath.Join(work, "sdk29-vendor.ext4")
	if err := extractZipEntry(sdk29Zip, "arm64-v8a/vendor.img", rawVnd); err != nil {
		return "", err
	}
	if err := extractExt4FromImage(rawVnd, ext4Vnd); err != nil {
		return "", err
	}
	_ = os.Remove(rawVnd)

	outDir := filepath.Join(work, "swiftshader")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	var cmds []string
	for _, so := range aosp81SwiftShaderLibs {
		cmds = append(cmds, fmt.Sprintf("dump /lib64/egl/%s %s", so, filepath.Join(outDir, so)))
	}
	cmd := exec.CommandContext(ctx, sbinTool("debugfs"), ext4Vnd)
	cmd.Stdin = strings.NewReader(strings.Join(cmds, "\n") + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("debugfs dump sdk29 SwiftShader libs: %w\n%s", err, out)
	}
	_ = os.Remove(ext4Vnd)

	oldSym := []byte("_ZNSt3__112basic_stringIcNS_11char_traitsIcEENS_9allocatorIcEEED2Ev\x00")
	newSym := []byte("_ZNSt3__112basic_stringIcNS_11char_traitsIcEENS_9allocatorIcEEED1Ev\x00")
	for _, so := range aosp81SwiftShaderLibs {
		p := filepath.Join(outDir, so)
		data, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		if len(data) == 0 {
			return "", fmt.Errorf("empty SwiftShader library %s", so)
		}
		patched := bytes.ReplaceAll(data, oldSym, newSym)
		if err := os.WriteFile(p, patched, 0o644); err != nil {
			return "", err
		}
	}
	return outDir, nil
}

func (b aosp81Builder) settleAndVerify(ctx context.Context, tc *buildy.TargetContext, work, kernelPath, initrdPath, rawDisk string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	bin, machine, cpu := qemu.BootDefaultsForArch(b.arch)
	isTCG := strings.Contains(machine, "accel=tcg")
	if b.arch == "arm64" && !strings.Contains(machine, "gic-version=") {
		machine += ",gic-version=3"
	}
	if b.arch == "amd64" {
		machine += ",vmport=off"
	}
	console := "ttyS0"
	gpuDev := "virtio-vga"
	if b.arch == "arm64" {
		console = "ttyAMA0"
		gpuDev = "virtio-gpu-pci,disable-legacy=on"
	}
	cmdline := fmt.Sprintf("console=%s,115200 androidboot.console=%s androidboot.hardware=ranchu androidboot.selinux=permissive rdinit=/preinit audit=0 panic=-1", console, console)

	serialLog := filepath.Join(work, "settle.log")
	args := []string{
		"-name", b.Spec().ID() + "-settle",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "2",
		"-m", "2048",
		"-nodefaults",
		"-no-reboot",
		"-kernel", kernelPath,
		"-initrd", initrdPath,
		"-append", cmdline,
		"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=hd0,cache=writeback", rawDisk),
		"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-device", gpuDev,
		"-device", "virtio-rng-pci",
		"-serial", "file:" + serialLog,
		"-display", "none",
	}

	sshTimeout := 3 * time.Minute
	bootTimeout := 4 * time.Minute
	if isTCG {
		sshTimeout = 6 * time.Minute
		bootTimeout = 8 * time.Minute
	}
	tc.Logf("settling %s on QEMU (port %d, tcg=%v)...", b.Spec().ID(), sshPort, isTCG)
	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting settle VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, sshUser, []ssh.AuthMethod{ssh.Password(sshPass)}, sshTimeout, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("settle SSH wait: %w", err)
	}
	tc.Logf("settle SSH ready after %v", time.Since(start).Round(time.Millisecond))

	deadline := time.Now().Add(bootTimeout)
	for {
		sess, err := sc.NewSession()
		if err == nil {
			out, _ := sess.CombinedOutput("getprop sys.boot_completed")
			sess.Close()
			if strings.TrimSpace(string(out)) == "1" {
				tc.Logf("sys.boot_completed=1 after %v", time.Since(start).Round(time.Millisecond))
				break
			}
		}
		if time.Now().After(deadline) {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("timed out waiting for sys.boot_completed=1")
		}
		select {
		case <-ctx.Done():
			sc.Close()
			vm.Kill()
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	for _, cmd := range []string{"uname -a", "getprop ro.build.version.release", "getprop ro.product.cpu.abilist"} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q: %w", cmd, err)
		}
	}
	tc.Logf("shutting down settled %s VM...", b.Spec().ID())
	_ = qemubuild.SSHRun(sc, "sync && reboot -p", tc.Logf)
	sc.Close()
	if err := vm.Wait(30 * time.Second); err != nil {
		tc.Logf("settle VM did not exit cleanly (%v); killing...", err)
		vm.Kill()
		_ = vm.Wait(10 * time.Second)
	}
	return nil
}
