// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"compress/gzip"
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
	// These Cuttlefish Android 17 (aosp-android-latest-release, CP4A.261205.010)
	// archives on ci.android.com provide the Android 17 image and the Linux 6.18
	// compatible first-stage init_boot.img reused by Android 14-16.
	cf17BuildID   = "17174557"
	cf17ARM64Name = "aosp_cf_arm64_only_phone-img-" + cf17BuildID + ".zip"
	cf17ARM64URL  = "https://ci.android.com/builds/submitted/" + cf17BuildID + "/aosp_cf_arm64_only_phone-userdebug/latest/raw/" + cf17ARM64Name
	cf17AMD64Name = "aosp_cf_x86_64_only_phone-img-" + cf17BuildID + ".zip"
	cf17AMD64URL  = "https://ci.android.com/builds/submitted/" + cf17BuildID + "/aosp_cf_x86_64_only_phone-userdebug/latest/raw/" + cf17AMD64Name

	// These Cuttlefish Android 14 (aosp-android14-gsi, UP1A.231105.001) archives
	// on ci.android.com provide the Android 14 base and the Project Treble vendor
	// partitions shared by Android 14, 15, and 16.
	cf14BuildID     = "17174556"
	cf14ARM64Name   = "aosp_cf_arm64_phone-img-" + cf14BuildID + ".zip"
	cf14ARM64URL    = "https://ci.android.com/builds/submitted/" + cf14BuildID + "/aosp_cf_arm64_phone-userdebug/latest/raw/" + cf14ARM64Name
	cf14ARM64SHA256 = "5062edb0356332e48bc025d418c5544eb941d65fa2d22882678db165a42247ad"
	cf14AMD64Name   = "aosp_cf_x86_64_only_phone-img-" + cf14BuildID + ".zip"
	cf14AMD64URL    = "https://ci.android.com/builds/submitted/" + cf14BuildID + "/aosp_cf_x86_64_only_phone-userdebug/latest/raw/" + cf14AMD64Name

	// These permanent Google dl.google.com archives provide the official Android
	// 15 (vic) and 16 (baklava) Generic System Images (GSIs).
	gsi15ARM64Name   = "aosp_arm64-exp-BP1A.250405.005.C1-13151952-61d23231.zip"
	gsi15ARM64URL    = "https://dl.google.com/developers/android/vic/images/gsi/" + gsi15ARM64Name
	gsi15ARM64SHA256 = "61d232315ad773bd4820c76c175efe6a61cd8a9a257508db588032be213e15f7"
	gsi15AMD64Name   = "aosp_x86_64-exp-BP1A.250405.005.C1-13151952-12978bf9.zip"
	gsi15AMD64URL    = "https://dl.google.com/developers/android/vic/images/gsi/" + gsi15AMD64Name

	gsi16ARM64Name   = "aosp_arm64-exp-BP4A.251205.006-14401865-2171cf0e.zip"
	gsi16ARM64URL    = "https://dl.google.com/developers/android/baklava/images/gsi/" + gsi16ARM64Name
	gsi16ARM64SHA256 = "2171cf0ea849f8eaa399f4bad2165fab80b0fd9e98d37723a705dca6c41e49ea"
	gsi16AMD64Name   = "aosp_x86_64-exp-BP4A.251205.006-14401865-aa5d832e.zip"
	gsi16AMD64URL    = "https://dl.google.com/developers/android/baklava/images/gsi/" + gsi16AMD64Name

	// These official Android 14 SDK system images supply the local in-guest
	// KeyMint v2 service (plus 12 API-34 vendor .so libs) and 64-bit
	// android.hardware.audio.service for Android 14, 15, and 16.
	sdk34ARM64Name = "arm64-v8a-34_r04.zip"
	sdk34ARM64URL  = "https://dl.google.com/android/repository/sys-img/android/" + sdk34ARM64Name
	sdk34ARM64SHA1 = "d9f2011131919abe952814e041f16f317242c3fa"
	sdk34AMD64Name = "x86_64-34_r04.zip"
	sdk34AMD64URL  = "https://dl.google.com/android/repository/sys-img/android/" + sdk34AMD64Name
	sdk34AMD64SHA1 = "5f6a249f9bc3b1b4c459b13ce2eb646c9680bed1"
)

var sdk34KeyMintLibs = []string{
	"android.hardware.security.keymint-V3-ndk.so",
	"android.hardware.security.rkp-V3-ndk.so",
	"android.hardware.security.secureclock-V1-ndk.so",
	"android.hardware.security.sharedsecret-V1-ndk.so",
	"lib_android_keymaster_keymint_utils.so",
	"libcppbor_external.so",
	"libcppcose_rkp.so",
	"libkeymaster_messages.so",
	"libkeymaster_portable.so",
	"libkeymint.so",
	"libpuresoftkeymasterdevice.so",
	"libsoft_attestation_cert.so",
}

var cf17VendorApexWhiteouts = []string{
	"com.google.cf.light.apex",
	"com.google.cf.bt.apex",
	"com.google.cf.oemlock.apex",
	"com.android.hardware.uwb.apex",
	"com.android.hardware.threadnetwork.apex",
	"com.google.cf.rild.apex",
	"com.android.hardware.nfc.apex",
	"com.google.cf.confirmationui.apex",
	"com.android.hardware.gnss.apex",
	"com.android.hardware.rebootescrow.apex",
	"com.android.hardware.weaver.cf.apex",
}

var cf17VendorInitWhiteouts = []string{
	"seriallogging.rc",
	"android.hardware.sensors-service-multihal.rc",
}

var cf17VendorVintfWhiteouts = []string{
	"android.hardware.sensors-multihal.xml",
}

var cf14VendorInitWhiteouts = []string{
	"seriallogging.rc",
	"bluetooth-service-default.rc",
	"bt_vhci_forwarder.rc",
	"android.hardware.gatekeeper-service.remote.rc",
	"android.hardware.identity-service.remote.rc",
	"android.hardware.oemlock-service.remote.rc",
	"android.hardware.confirmationui@1.0-service.cuttlefish.rc",
	"rild_cuttlefish.rc",
	"nfc-service-cuttlefish.rc",
	"uwb-service.rc",
	"gnss-default.rc",
	"rebootescrow-default.rc",
}

var cf14VendorVintfWhiteouts = []string{
	"bluetooth_audio.xml",
	"android.hardware.gatekeeper-service.remote.xml",
	"android.hardware.identity-service.remote.xml",
	"android.hardware.oemlock-service.remote.xml",
	"android.hardware.confirmationui@1.0-service.cuttlefish.xml",
	"android.hardware.radio@2.1.xml",
	"bluetooth-service-default.xml",
	"nfc-service-cuttlefish.xml",
	"uwb-service.xml",
	"gnss-default.xml",
	"rebootescrow-default.xml",
}

const aospCISSHDRC17 = `on early-init
    setprop ro.vendor.disable_rename_eth0 1
    setprop ro.adb.secure 0
    setprop persist.adb.tcp.port 5555
    setprop service.adb.tcp.port 5555
    setprop sys.use_memfd true

service cisshd /system/bin/cisshd --listen=:22 --user=android --password=admin --home=/data/local/tmp
    class core
    user root
    group root
    seclabel u:r:su:s0
    setenv HOSTNAME android
    disabled

on property:sys.cppreopt=requested
    setprop sys.cppreopt finished

on property:bpf.progs_loaded=1
    exec u:r:su:s0 root root -- /system/bin/pin_gpumem

on post-fs-data
    start cisshd

on boot
    stop socket_vsock_proxy
    stop nfc_hal_service
`

const aospCISSHDRC14To16 = `on early-init
    write /sys/fs/selinux/enforce 0
    setprop ro.vendor.disable_rename_eth0 1
    setprop ro.adb.secure 0
    setprop persist.adb.tcp.port 5555
    setprop service.adb.tcp.port 5555
    setprop sys.use_memfd true
    setprop debug.sf.nobootanimation 1

on property:sys.cppreopt=requested
    setprop sys.cppreopt finished

on property:bpf.progs_loaded=1
    exec u:r:su:s0 root root -- /system/bin/pin_gpumem

service cisshd /system/bin/cisshd --listen=:22 --user=android --password=admin --home=/data/local/tmp
    class core
    user root
    group root
    seclabel u:r:su:s0
    setenv HOSTNAME android
    disabled

on post-fs-data
    setprop sys.use_memfd true
    start cisshd

on zygote-start
    setprop sys.use_memfd true

on boot
    setprop sys.use_memfd true
    stop socket_vsock_proxy
    stop seriallogging
    stop metrics_helper
    stop bt_vhci_forwarder
    stop vendor.ril-daemon
    stop nfc_hal_service
    stop vendor.nfc_hal_service
    stop vendor.uwb_hal
    stop vendor.oemlock_default
    stop vendor.gatekeeper_default
    stop vendor.identity_default
    stop vendor.identity-remote
    stop vendor.gnss-default
    stop vendor.rebootescrow-default
`

type aospRelease struct {
	version   string // "14", "15", "16", "17"
	codename  string
	arch      string // "amd64", "arm64"
	isDefault bool
}

type aospBuilder struct {
	rel aospRelease
}

// NewAOSP14 returns the builder for the Android 14 (AOSP) amd64 image.
func NewAOSP14() ostopia.Builder {
	return aospBuilder{aospRelease{version: "14", codename: "Upside Down Cake", arch: "amd64"}}
}

// NewAOSP14ARM64 returns the builder for the Android 14 (AOSP) arm64 image.
func NewAOSP14ARM64() ostopia.Builder {
	return aospBuilder{aospRelease{version: "14", codename: "Upside Down Cake", arch: "arm64"}}
}

// NewAOSP15 returns the builder for the Android 15 (AOSP) amd64 image.
func NewAOSP15() ostopia.Builder {
	return aospBuilder{aospRelease{version: "15", codename: "Vanilla Ice Cream", arch: "amd64"}}
}

// NewAOSP15ARM64 returns the builder for the Android 15 (AOSP) arm64 image.
func NewAOSP15ARM64() ostopia.Builder {
	return aospBuilder{aospRelease{version: "15", codename: "Vanilla Ice Cream", arch: "arm64"}}
}

// NewAOSP16 returns the builder for the Android 16 (AOSP) amd64 image.
func NewAOSP16() ostopia.Builder {
	return aospBuilder{aospRelease{version: "16", codename: "Baklava", arch: "amd64"}}
}

// NewAOSP16ARM64 returns the builder for the Android 16 (AOSP) arm64 image.
func NewAOSP16ARM64() ostopia.Builder {
	return aospBuilder{aospRelease{version: "16", codename: "Baklava", arch: "arm64"}}
}

// NewAOSP17 returns the builder for the Android 17 (AOSP) amd64 image.
func NewAOSP17() ostopia.Builder {
	return aospBuilder{aospRelease{version: "17", codename: "Cinnamon Bun", arch: "amd64", isDefault: true}}
}

// NewAOSP17ARM64 returns the builder for the Android 17 (AOSP) arm64 image.
func NewAOSP17ARM64() ostopia.Builder {
	return aospBuilder{aospRelease{version: "17", codename: "Cinnamon Bun", arch: "arm64", isDefault: true}}
}

func (b aospBuilder) Spec() image.Spec {
	return image.Spec{OS: "android", Distro: "aosp", Version: b.rel.version, Arch: b.rel.arch}
}

func (b aospBuilder) Aliases() []string {
	suf := ""
	if b.rel.arch == "arm64" {
		suf = "-arm64"
	}
	out := []string{
		"android-" + b.rel.version + suf,
		"android-aosp-" + b.rel.version + suf,
		"aosp-" + b.rel.version + suf,
	}
	if b.rel.isDefault {
		out = append(out, "android-aosp"+suf, "aosp"+suf)
		if b.rel.arch == "arm64" {
			out = append(out, "android-arm64")
		}
	}
	return out
}

func (b aospBuilder) Desc() string {
	return fmt.Sprintf("Android %s (%s) AOSP (%s)", b.rel.version, b.rel.codename, b.rel.arch)
}

func (b aospBuilder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	cacheDir := filepath.Join(cfg.CacheRoot, "android-aosp")

	var cf17Spec, cf14Spec, gsiSpec, sdkSpec ostopia.DownloadSpec
	if b.rel.arch == "arm64" {
		cf17Spec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf17ARM64Name), URL: cf17ARM64URL}
		cf14Spec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf14ARM64Name), URL: cf14ARM64URL, SHA256: cf14ARM64SHA256}
		sdkSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, sdk34ARM64Name), URL: sdk34ARM64URL, SHA1: sdk34ARM64SHA1}
		switch b.rel.version {
		case "15":
			gsiSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, gsi15ARM64Name), URL: gsi15ARM64URL, SHA256: gsi15ARM64SHA256}
		case "16":
			gsiSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, gsi16ARM64Name), URL: gsi16ARM64URL, SHA256: gsi16ARM64SHA256}
		}
	} else {
		cf17Spec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf17AMD64Name), URL: cf17AMD64URL}
		cf14Spec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf14AMD64Name), URL: cf14AMD64URL}
		sdkSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, sdk34AMD64Name), URL: sdk34AMD64URL, SHA1: sdk34AMD64SHA1}
		switch b.rel.version {
		case "15":
			gsiSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, gsi15AMD64Name), URL: gsi15AMD64URL}
		case "16":
			gsiSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, gsi16AMD64Name), URL: gsi16AMD64URL}
		}
	}

	downloads := []ostopia.DownloadSpec{cf17Spec}
	if b.rel.version != "17" {
		downloads = append(downloads, cf14Spec, sdkSpec)
		if gsiSpec.URL != "" {
			downloads = append(downloads, gsiSpec)
		}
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
			return b.build(ctx, tc, cfg, cf17Spec.Dest, cf14Spec.Dest, gsiSpec.Dest, sdkSpec.Dest, vd)
		},
	})
	return nil
}

func aospABI(arch string) string {
	if arch == "arm64" {
		return "arm64-v8a"
	}
	return "x86_64"
}

func aospBootDevices(arch string) string {
	if arch == "arm64" {
		return "4010000000.pcie,30000000.pci,pci0000:00/0000:00:01.0,pci0000:01/0000:01:00.0"
	}
	return "pci0000:00/0000:00:01.0,pci0000:00/0000:00:02.0,pci0000:00/0000:00:03.0,pci0000:00/0000:00:04.0,pci0000:00/0000:00:05.0,pci0000:00/0000:00:06.0,pci0000:01/0000:01:00.0"
}

func (b aospBuilder) build(
	ctx context.Context,
	tc *buildy.TargetContext,
	cfg ostopia.Config,
	cf17Zip, cf14Zip, gsiZip, sdkZip string,
	vd *ostopia.VersionDir,
) error {
	work, err := os.MkdirTemp(filepath.Dir(vd.Dir), ".aosp-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	// 1. Ensure shared Linux 6.18.71 Android kernel (ACPI + FDT) is built and cached.
	kSrc, err := ensureAOSPKernel(ctx, tc, cfg.CacheRoot, b.rel.arch)
	if err != nil {
		return err
	}
	kernelOut := filepath.Join(vd.Dir, "kernel")
	if err := copyFile(kSrc, kernelOut); err != nil {
		return err
	}

	// 2. Cross-compile cisshd and pin_gpumem for the guest architecture.
	cisshdPath := filepath.Join(work, "cisshd")
	tc.Logf("building linux/%s cisshd...", b.rel.arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "linux", b.rel.arch, "-s -w"); err != nil {
		return fmt.Errorf("building cisshd: %w", err)
	}
	pinPath := filepath.Join(work, "pin_gpumem")
	tc.Logf("building linux/%s pin_gpumem...", b.rel.arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/android/pin_gpumem", pinPath, "linux", b.rel.arch, "-s -w"); err != nil {
		return fmt.Errorf("building pin_gpumem: %w", err)
	}

	initrdOut := filepath.Join(vd.Dir, "initrd.img")
	rawDisk := filepath.Join(work, "disk.raw")

	if b.rel.version == "17" {
		if err := b.assembleAOSP17(ctx, tc, work, cf17Zip, cisshdPath, pinPath, initrdOut, rawDisk); err != nil {
			return err
		}
	} else {
		if err := b.assembleAOSP14To16(ctx, tc, work, cf17Zip, cf14Zip, gsiZip, sdkZip, cisshdPath, pinPath, initrdOut, rawDisk); err != nil {
			return err
		}
	}

	// 3. First-boot settle pass under QEMU so apexd decompression and ART
	//    dexopt complete before compacting to zstd QCOW2.
	if cfg.ExtraOr("skip-settle", "") != "1" {
		if err := b.settleAndVerify(ctx, tc, work, kernelOut, initrdOut, rawDisk); err != nil {
			return err
		}
	}

	// 4. Compact raw GPT disk to zstd-compressed QCOW2.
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

func (b aospBuilder) assembleAOSP17(
	ctx context.Context,
	tc *buildy.TargetContext,
	work, cf17Zip, cisshdPath, pinPath, initrdOut, rawDisk string,
) error {
	tc.Logf("unpacking Android 17 Cuttlefish ramdisks from %s...", filepath.Base(cf17Zip))
	vbootRaw, err := extractZipEntryBytes(cf17Zip, "vendor_boot.img")
	if err != nil {
		return err
	}
	ibootRaw, err := extractZipEntryBytes(cf17Zip, "init_boot.img")
	if err != nil {
		return err
	}
	vramBlob, err := unpackVendorBootV4Ramdisk(vbootRaw)
	if err != nil {
		return err
	}
	iramBlob, err := unpackBootV4Ramdisk(ibootRaw)
	if err != nil {
		return err
	}
	vramCPIO, err := decompressRamdisk(vramBlob)
	if err != nil {
		return fmt.Errorf("decompressing vendor_ramdisk: %w", err)
	}
	iramCPIO, err := decompressRamdisk(iramBlob)
	if err != nil {
		return fmt.Errorf("decompressing init_boot ramdisk: %w", err)
	}

	fstabBytes, err := readCPIONewcFile(vramCPIO, "first_stage_ramdisk/system/etc/fstab.cf.ext4.cts")
	if err != nil {
		return err
	}
	fstabPatched := patchCuttlefishFstab(string(fstabBytes))

	patchCPIO := makeCPIONewc([]cpioEntry{
		{Path: "first_stage_ramdisk/system/etc/fstab.cf.ext4.cts", Mode: 0o100644, Data: []byte(fstabPatched)},
		{Path: "lib/modules/modules.load", Mode: 0o100644, Data: nil},
	})
	bootcfg := fmt.Sprintf(
		"androidboot.hardware=cutf_cvm\n"+
			"androidboot.force_normal_boot=1\n"+
			"androidboot.slot_suffix=_a\n"+
			"androidboot.fstab_suffix=cf.ext4.cts\n"+
			"androidboot.boot_devices=%s\n"+
			"androidboot.verifiedbootstate=orange\n"+
			"androidboot.selinux=permissive\n"+
			"androidboot.serialconsole=1\n"+
			"androidboot.hardware.egl=angle\n"+
			"androidboot.hardware.vulkan=pastel\n"+
			"androidboot.hardware.gralloc=minigbm\n"+
			"androidboot.hardware.hwcomposer=drm_minigbm\n"+
			"androidboot.hardware.hwcomposer.display_finder_mode=drm\n"+
			"androidboot.hardware.hwcomposer.mode=client\n"+
			"androidboot.cpuvulkan.version=4202496\n"+
			"androidboot.opengles.version=196609\n"+
			"androidboot.hardware.guest_disable_renderer_preload=true\n"+
			"androidboot.vendor.apex.com.android.hardware.gatekeeper=com.android.hardware.gatekeeper.nonsecure.apex\n"+
			"androidboot.vendor.apex.com.android.hardware.keymint=com.android.hardware.keymint.rust_nonsecure.apex\n"+
			"androidboot.vendor.apex.com.android.hardware.graphics.composer=com.android.hardware.graphics.composer.drm_hwcomposer.apex\n"+
			"androidboot.vendor.apex.com.google.emulated.camera.provider.hal=com.google.emulated.camera.provider.hal.apex\n"+
			"androidboot.lcd_density=320\n"+
			"androidboot.setupwizard_mode=DISABLED\n"+
			"androidboot.enable_bootanimation=0\n"+
			"androidboot.hw_timeout_multiplier=10\n"+
			"androidboot.wifi_mac_prefix=5554\n"+
			"androidboot.serialno=OSTOPAOSP17\n",
		aospBootDevices(b.rel.arch),
	)
	if err := writeCombinedInitrd(initrdOut, [][]byte{vramCPIO, iramCPIO, patchCPIO}, bootcfg); err != nil {
		return err
	}

	tc.Logf("building offline scratch overlayfs ext4 partition...")
	scratchImg, err := buildScratchAOSP17(ctx, work, cisshdPath, pinPath, fstabPatched)
	if err != nil {
		return err
	}

	userdataImg := filepath.Join(work, "userdata.ext4")
	metadataImg := filepath.Join(work, "metadata.ext4")
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", userdataImg, "1536M"); err != nil {
		return err
	}
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", metadataImg, "64M"); err != nil {
		return err
	}

	superZipPath := filepath.Join(work, "super.img")
	tc.Logf("extracting super.img and vbmeta images from %s...", filepath.Base(cf17Zip))
	if err := extractZipEntry(cf17Zip, "super.img", superZipPath); err != nil {
		return err
	}
	vbFiles := map[string]string{
		"vbmeta_a":             "vbmeta.img",
		"vbmeta_system_a":      "vbmeta_system.img",
		"vbmeta_system_dlkm_a": "vbmeta_system_dlkm.img",
		"vbmeta_vendor_dlkm_a": "vbmeta_vendor_dlkm.img",
	}
	vbPaths := make(map[string]string)
	for pname, zname := range vbFiles {
		dst := filepath.Join(work, zname)
		if err := extractZipEntry(cf17Zip, zname, dst); err == nil {
			vbPaths[pname] = dst
		}
	}

	gptParts := []gptPartSpec{
		{Name: "super", StartMiB: 1, SizeMiB: 8192},
		{Name: "userdata", StartMiB: 8193, SizeMiB: 1536},
		{Name: "metadata", StartMiB: 9729, SizeMiB: 64},
		{Name: "misc", StartMiB: 9793, SizeMiB: 1},
		{Name: "vbmeta_a", StartMiB: 9794, SizeMiB: 1},
		{Name: "vbmeta_system_a", StartMiB: 9795, SizeMiB: 1},
		{Name: "vbmeta_system_dlkm_a", StartMiB: 9796, SizeMiB: 1},
		{Name: "vbmeta_vendor_dlkm_a", StartMiB: 9797, SizeMiB: 1},
		{Name: "scratch", StartMiB: 9798, SizeMiB: 64},
		{Name: "frp", StartMiB: 9862, SizeMiB: 1},
	}
	df, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	defer df.Close()
	if err := writeGPT(df, 9866, gptParts); err != nil {
		return err
	}

	tc.Logf("unsparsing super.img into GPT partition 1...")
	if _, err := unsparseInto(superZipPath, df, 1*1024*1024); err != nil {
		return fmt.Errorf("unsparsing super.img: %w", err)
	}
	writes := []struct {
		path     string
		startMiB int64
	}{
		{userdataImg, 8193},
		{metadataImg, 9729},
		{vbPaths["vbmeta_a"], 9794},
		{vbPaths["vbmeta_system_a"], 9795},
		{vbPaths["vbmeta_system_dlkm_a"], 9796},
		{vbPaths["vbmeta_vendor_dlkm_a"], 9797},
		{scratchImg, 9798},
	}
	for _, w := range writes {
		if w.path == "" {
			continue
		}
		if err := copySparseFileAt(df, w.path, w.startMiB*1024*1024); err != nil {
			return err
		}
	}
	return df.Close()
}

func (b aospBuilder) assembleAOSP14To16(
	ctx context.Context,
	tc *buildy.TargetContext,
	work, cf17Zip, cf14Zip, gsiZip, sdkZip, cisshdPath, pinPath, initrdOut, rawDisk string,
) error {
	isGSI := b.rel.version == "15" || b.rel.version == "16"
	abi := aospABI(b.rel.arch)

	// 1. Unpack Android 14 vendor_boot ramdisk and Android 17 generic init_boot
	//    ramdisk (so first-stage init mounts /mnt/scratch overlayfs on Linux 6.18
	//    before second-stage init reads /vendor/build.prop).
	tc.Logf("unpacking vendor_boot (Android 14) and init_boot (Android 17) ramdisks...")
	vbootRaw, err := extractZipEntryBytes(cf14Zip, "vendor_boot.img")
	if err != nil {
		return err
	}
	ibootRaw, err := extractZipEntryBytes(cf17Zip, "init_boot.img")
	if err != nil {
		return err
	}
	vramBlob, err := unpackVendorBootV4Ramdisk(vbootRaw)
	if err != nil {
		return err
	}
	iramBlob, err := unpackBootV4Ramdisk(ibootRaw)
	if err != nil {
		return err
	}
	vramCPIO, err := decompressRamdisk(vramBlob)
	if err != nil {
		return err
	}
	iramCPIO, err := decompressRamdisk(iramBlob)
	if err != nil {
		return err
	}

	propDefRaw, err := readCPIONewcFile(vramCPIO, "prop.default")
	if err != nil {
		return err
	}
	propDefNew := setPropLines(string(propDefRaw), []string{
		"ro.zygote=zygote64",
		"ro.product.cpu.abilist=" + abi,
		"ro.product.cpu.abilist32=",
		"ro.product.cpu.abilist64=" + abi,
	})
	fstabText := buildGSIFstab(isGSI)
	patchCPIO := makeCPIONewc([]cpioEntry{
		{Path: "first_stage_ramdisk/system/etc/fstab.cf.ext4.cts", Mode: 0o100644, Data: []byte(fstabText)},
		{Path: "lib/modules/modules.load", Mode: 0o100644, Data: nil},
		{Path: "prop.default", Mode: 0o100644, Data: []byte(propDefNew)},
	})
	bootcfg := fmt.Sprintf(
		"androidboot.hardware=cutf_cvm\n"+
			"androidboot.force_normal_boot=1\n"+
			"androidboot.slot_suffix=_a\n"+
			"androidboot.fstab_suffix=cf.ext4.cts\n"+
			"androidboot.boot_devices=%s\n"+
			"androidboot.verifiedbootstate=orange\n"+
			"androidboot.selinux=permissive\n"+
			"androidboot.serialconsole=1\n"+
			"androidboot.hardware.egl=angle\n"+
			"androidboot.hardware.vulkan=pastel\n"+
			"androidboot.hardware.gralloc=minigbm\n"+
			"androidboot.hardware.hwcomposer=ranchu\n"+
			"androidboot.hardware.hwcomposer.display_finder_mode=drm\n"+
			"androidboot.hardware.hwcomposer.mode=client\n"+
			"androidboot.cpuvulkan.version=4202496\n"+
			"androidboot.opengles.version=196609\n"+
			"androidboot.hardware.guest_disable_renderer_preload=true\n"+
			"androidboot.vendor.apex.com.android.hardware.gatekeeper=com.android.hardware.gatekeeper.nonsecure\n"+
			"androidboot.vendor.apex.com.android.hardware.keymint=com.android.hardware.keymint.rust_nonsecure\n"+
			"androidboot.vendor.apex.com.android.hardware.graphics.composer=com.android.hardware.graphics.composer.drm_hwcomposer\n"+
			"androidboot.vendor.apex.com.google.emulated.camera.provider.hal=com.google.emulated.camera.provider.hal\n"+
			"androidboot.lcd_density=320\n"+
			"androidboot.setupwizard_mode=DISABLED\n"+
			"androidboot.enable_bootanimation=0\n"+
			"androidboot.hw_timeout_multiplier=10\n"+
			"androidboot.wifi_mac_prefix=5554\n"+
			"androidboot.serialno=OSTOPAOSP%s\n",
		aospBootDevices(b.rel.arch), b.rel.version,
	)
	if err := writeCombinedInitrd(initrdOut, [][]byte{vramCPIO, iramCPIO, patchCPIO}, bootcfg); err != nil {
		return err
	}

	// 2. Extract needed logical partitions from Android 14 Cuttlefish super.img.
	cf14Super := filepath.Join(work, "cf14-super.img")
	tc.Logf("extracting Android 14 vendor partitions from %s...", filepath.Base(cf14Zip))
	if err := extractZipEntry(cf14Zip, "super.img", cf14Super); err != nil {
		return err
	}
	wantLP := map[string]bool{
		"vendor_a":      true,
		"odm_a":         true,
		"vendor_dlkm_a": true,
		"odm_dlkm_a":    true,
		"system_dlkm_a": true,
	}
	if !isGSI {
		wantLP["system_a"] = true
		wantLP["product_a"] = true
		wantLP["system_ext_a"] = true
	}
	partsDir := filepath.Join(work, "lp")
	parts, err := extractLPPartitions(cf14Super, partsDir, wantLP)
	if err != nil {
		return err
	}
	_ = os.Remove(cf14Super)

	// Read vendor/build.prop and odm/etc/build.prop from EROFS so we can overlay
	// 64-bit-only ABI properties cleanly (required on 64-bit-only Graviton silicon).
	vndBuildProp, err := extractEROFSFile(ctx, tc, parts["vendor_a"], "build.prop")
	if err != nil {
		return err
	}
	odmBuildProp, err := extractEROFSFile(ctx, tc, parts["odm_a"], "etc/build.prop")
	if err != nil {
		return err
	}

	// 3. Extract in-guest KeyMint v2 (+ 12 API-34 vendor .so libs) and 64-bit
	//    android.hardware.audio.service from the Android 14 SDK system image.
	tc.Logf("extracting in-guest KeyMint v2 and 64-bit audio HAL from %s...", filepath.Base(sdkZip))
	sdkDir, err := extractSDK34VendorBins(ctx, work, sdkZip, abi)
	if err != nil {
		return err
	}

	// 4. Prepare system_a (patch GSI ext4 offline for 15/16, or use cf14 system_a for 14).
	var systemSrc string
	if isGSI {
		rawGSI := filepath.Join(work, "gsi-system.img")
		tc.Logf("extracting and patching Android %s GSI system.img...", b.rel.version)
		if err := extractZipEntry(gsiZip, "system.img", rawGSI); err != nil {
			return err
		}
		patchedGSI := filepath.Join(work, "system-patched.img")
		if err := patchGSISystemImg(ctx, tc, rawGSI, patchedGSI, work, cisshdPath, pinPath, aospCISSHDRC14To16, abi); err != nil {
			return err
		}
		_ = os.Remove(rawGSI)
		systemSrc = patchedGSI
	} else {
		systemSrc = parts["system_a"]
	}

	// 5. Build offline scratch overlayfs ext4 partition.
	tc.Logf("building offline scratch overlayfs ext4 partition...")
	scratchImg, err := buildScratchAOSP14To16(
		ctx, work, fstabText,
		string(vndBuildProp), string(odmBuildProp),
		sdkDir, cisshdPath, pinPath, abi, !isGSI,
	)
	if err != nil {
		return err
	}

	// 6. Assemble tight dynamic super + GPT disk image.
	logicalParts := []lpPartSpec{
		{Name: "system_a", Path: systemSrc},
		{Name: "vendor_a", Path: parts["vendor_a"]},
		{Name: "odm_a", Path: parts["odm_a"]},
		{Name: "vendor_dlkm_a", Path: parts["vendor_dlkm_a"]},
		{Name: "odm_dlkm_a", Path: parts["odm_dlkm_a"]},
		{Name: "system_dlkm_a", Path: parts["system_dlkm_a"]},
	}
	if !isGSI {
		logicalParts = append(logicalParts,
			lpPartSpec{Name: "product_a", Path: parts["product_a"]},
			lpPartSpec{Name: "system_ext_a", Path: parts["system_ext_a"]},
		)
	}
	superMiB, err := computeSuperLPMiB(logicalParts)
	if err != nil {
		return err
	}

	userdataImg := filepath.Join(work, "userdata.ext4")
	metadataImg := filepath.Join(work, "metadata.ext4")
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", userdataImg, "1536M"); err != nil {
		return err
	}
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", metadataImg, "64M"); err != nil {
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
		{"super", superMiB, ""},
		{"userdata", 1536, userdataImg},
		{"metadata", 64, metadataImg},
		{"misc", 1, ""},
		{"scratch", 64, scratchImg},
		{"frp", 1, ""},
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

	df, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	defer df.Close()
	if err := writeGPT(df, totalMiB, gptSpecs); err != nil {
		return err
	}
	tc.Logf("writing tight liblp v10.2 super partition (%d MiB)...", superMiB)
	if _, err := writeSuperLP(df, 1*1024*1024, logicalParts); err != nil {
		return err
	}
	for _, l := range layout {
		if l.src == "" {
			continue
		}
		if err := copySparseFileAt(df, l.src, int64(l.spec.StartMiB)*1024*1024); err != nil {
			return err
		}
	}
	return df.Close()
}

func writeCombinedInitrd(outPath string, parts [][]byte, bootconfig string) error {
	var combined bytes.Buffer
	for _, p := range parts {
		combined.Write(p)
		for combined.Len()%4 != 0 {
			combined.WriteByte(0)
		}
	}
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
	for gzBuf.Len()%4 != 0 {
		gzBuf.WriteByte(0)
	}
	gzBuf.Write(buildBootconfigTrailer(bootconfig))
	return os.WriteFile(outPath, gzBuf.Bytes(), 0o644)
}

func patchCuttlefishFstab(text string) string {
	var lines []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			lines = append(lines, line)
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			lines = append(lines, line)
			continue
		}
		flags := strings.Split(fields[4], ",")
		isRecOnly := false
		for _, fl := range flags {
			if fl == "recoveryonly" {
				isRecOnly = true
				break
			}
		}
		if isRecOnly {
			continue
		}
		key := fields[0] + "|" + fields[1] + "|" + fields[2]
		if seen[key] {
			continue
		}
		seen[key] = true
		var cleaned []string
		for _, fl := range flags {
			if fl == "avb" || strings.HasPrefix(fl, "avb=") || strings.HasPrefix(fl, "avb_keys=") ||
				strings.HasPrefix(fl, "fileencryption=") || strings.HasPrefix(fl, "keydirectory=") ||
				strings.HasPrefix(fl, "checkpoint=") || strings.HasPrefix(fl, "encryptable=") {
				continue
			}
			cleaned = append(cleaned, fl)
		}
		if len(cleaned) == 0 {
			cleaned = []string{"defaults"}
		}
		fields[4] = strings.Join(cleaned, ",")
		lines = append(lines, strings.Join(fields, " "))
	}
	lines = append(lines, "/dev/block/by-name/scratch /mnt/scratch ext4 noatime,nosuid,nodev wait,first_stage_mount")
	return strings.Join(lines, "\n") + "\n"
}

func buildGSIFstab(isGSI bool) string {
	lines := []string{
		"system /system erofs ro wait,logical,first_stage_mount,slotselect",
		"system /system ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect",
		"/dev/block/by-name/userdata /data ext4 nodev,noatime,nosuid,errors=panic latemount,wait,check,quota,formattable",
		"/dev/block/by-name/metadata /metadata ext4 nodev,noatime,nosuid wait,check,formattable,first_stage_mount",
		"/dev/block/by-name/misc /misc emmc defaults defaults",
		"odm /odm erofs ro wait,logical,first_stage_mount,slotselect",
		"vendor /vendor erofs ro wait,logical,first_stage_mount,slotselect",
		"vendor_dlkm /vendor_dlkm erofs ro wait,logical,first_stage_mount,slotselect",
		"odm_dlkm /odm_dlkm erofs ro wait,logical,first_stage_mount,slotselect",
		"system_dlkm /system_dlkm erofs ro wait,logical,first_stage_mount,slotselect",
	}
	if !isGSI {
		lines = append(lines,
			"product /product erofs ro wait,logical,first_stage_mount,slotselect,nofail",
			"system_ext /system_ext erofs ro wait,logical,first_stage_mount,slotselect,nofail",
		)
	}
	lines = append(lines,
		"/dev/block/by-name/scratch /mnt/scratch ext4 noatime,nosuid,nodev wait,first_stage_mount",
		"/dev/block/zram0 none swap defaults zramsize=75%",
	)
	return strings.Join(lines, "\n") + "\n"
}

func writeLabelFile(path, label string) error {
	return os.WriteFile(path, append([]byte(label), 0), 0o644)
}

func buildScratchAOSP17(ctx context.Context, work, cisshdPath, pinPath, fstabPatched string) (string, error) {
	scratchImg := filepath.Join(work, "scratch.ext4")
	_ = os.Remove(scratchImg)
	if out, err := exec.CommandContext(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", scratchImg, "64M").CombinedOutput(); err != nil {
		return "", fmt.Errorf("mke2fs scratch: %w\n%s", err, out)
	}
	rcFile := filepath.Join(work, "cisshd.rc")
	fstabFile := filepath.Join(work, "fstab.cf.ext4.cts")
	sysLbl := filepath.Join(work, "lbl_system")
	ovlLbl := filepath.Join(work, "lbl_overlay")
	vndLbl := filepath.Join(work, "lbl_vendor")
	if err := os.WriteFile(rcFile, []byte(aospCISSHDRC17), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(fstabFile, []byte(fstabPatched), 0o644); err != nil {
		return "", err
	}
	for _, pair := range [][2]string{
		{sysLbl, "u:object_r:system_file:s0"},
		{ovlLbl, "u:object_r:overlayfs_file:s0"},
		{vndLbl, "u:object_r:vendor_file:s0"},
	} {
		if err := writeLabelFile(pair[0], pair[1]); err != nil {
			return "", err
		}
	}

	cmds := []string{
		"mkdir /overlay",
		"mkdir /overlay/system",
		"mkdir /overlay/system/upper",
		"mkdir /overlay/system/upper/bin",
		"mkdir /overlay/system/upper/etc",
		"mkdir /overlay/system/upper/etc/bpf",
		"mkdir /overlay/system/upper/etc/init",
		"mkdir /overlay/system/work",
		"mkdir /overlay/vendor",
		"mkdir /overlay/vendor/upper",
		"mkdir /overlay/vendor/upper/apex",
		"mkdir /overlay/vendor/upper/etc",
		"mkdir /overlay/vendor/upper/etc/init",
		"mkdir /overlay/vendor/upper/etc/vintf",
		"mkdir /overlay/vendor/upper/etc/vintf/manifest",
		"mkdir /overlay/vendor/work",
	}
	addFile := func(src, dst string, mode int, lbl string) {
		cmds = append(cmds,
			fmt.Sprintf("write %s %s", src, dst),
			fmt.Sprintf("sif %s mode 0%o", dst, 0o100000|mode),
			fmt.Sprintf("sif %s uid 0", dst),
			fmt.Sprintf("sif %s gid 0", dst),
			fmt.Sprintf("ea_set -f %s %s security.selinux", lbl, dst),
		)
	}
	addFile(cisshdPath, "/overlay/system/upper/bin/cisshd", 0o755, sysLbl)
	addFile(pinPath, "/overlay/system/upper/bin/pin_gpumem", 0o755, sysLbl)
	addFile(rcFile, "/overlay/system/upper/etc/init/cisshd.rc", 0o644, sysLbl)
	addFile(fstabFile, "/overlay/vendor/upper/etc/fstab.cf.ext4.cts", 0o644, vndLbl)

	for _, p := range []string{"/overlay", "/overlay/system", "/overlay/system/upper", "/overlay/system/work", "/overlay/vendor", "/overlay/vendor/upper", "/overlay/vendor/work"} {
		cmds = append(cmds, fmt.Sprintf("ea_set -f %s %s security.selinux", ovlLbl, p))
	}
	for _, p := range []string{"/overlay/system/upper/bin", "/overlay/system/upper/etc", "/overlay/system/upper/etc/bpf", "/overlay/system/upper/etc/init"} {
		cmds = append(cmds, fmt.Sprintf("ea_set -f %s %s security.selinux", sysLbl, p))
	}
	for _, p := range []string{"/overlay/vendor/upper/apex", "/overlay/vendor/upper/etc", "/overlay/vendor/upper/etc/init", "/overlay/vendor/upper/etc/vintf", "/overlay/vendor/upper/etc/vintf/manifest"} {
		cmds = append(cmds, fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, p))
	}

	cmds = append(cmds,
		"cd /overlay/system/upper/etc/init",
		"mknod cppreopts.rc c 0 0",
		fmt.Sprintf("ea_set -f %s cppreopts.rc security.selinux", sysLbl),
		"cd /overlay/system/upper/etc/bpf",
		"mknod gpuMem.bpf c 0 0",
		fmt.Sprintf("ea_set -f %s gpuMem.bpf security.selinux", sysLbl),
		"mknod gpuWork.bpf c 0 0",
		fmt.Sprintf("ea_set -f %s gpuWork.bpf security.selinux", sysLbl),
		"cd /overlay/vendor/upper/apex",
	)
	for _, apex := range cf17VendorApexWhiteouts {
		cmds = append(cmds, fmt.Sprintf("mknod %s c 0 0", apex), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, apex))
	}
	cmds = append(cmds, "cd /overlay/vendor/upper/etc/init")
	for _, rc := range cf17VendorInitWhiteouts {
		cmds = append(cmds, fmt.Sprintf("mknod %s c 0 0", rc), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, rc))
	}
	cmds = append(cmds, "cd /overlay/vendor/upper/etc/vintf/manifest")
	for _, xml := range cf17VendorVintfWhiteouts {
		cmds = append(cmds, fmt.Sprintf("mknod %s c 0 0", xml), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, xml))
	}
	cmds = append(cmds, "cd /")

	if err := debugfs(ctx, scratchImg, strings.Join(cmds, "\n")+"\n"); err != nil {
		return "", err
	}
	return scratchImg, nil
}

func extractSDK34VendorBins(ctx context.Context, work, sdkZip, abi string) (string, error) {
	rawVendor := filepath.Join(work, "sdk34-vendor-raw.img")
	ext4Vendor := filepath.Join(work, "sdk34-vendor.ext4")
	if err := extractZipEntry(sdkZip, abi+"/vendor.img", rawVendor); err != nil {
		return "", err
	}
	if err := extractExt4FromImage(rawVendor, ext4Vendor); err != nil {
		return "", err
	}
	_ = os.Remove(rawVendor)

	outDir := filepath.Join(work, "sdk34-bins")
	libDir := filepath.Join(outDir, "lib64")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		return "", err
	}

	var cmds []string
	cmds = append(cmds,
		fmt.Sprintf("dump /bin/hw/android.hardware.security.keymint-service %s", filepath.Join(outDir, "keymint-service")),
		fmt.Sprintf("dump /bin/hw/android.hardware.audio.service %s", filepath.Join(outDir, "android.hardware.audio.service")),
	)
	for _, so := range sdk34KeyMintLibs {
		cmds = append(cmds, fmt.Sprintf("dump /lib64/%s %s", so, filepath.Join(libDir, so)))
	}
	cmd := exec.CommandContext(ctx, sbinTool("debugfs"), ext4Vendor)
	cmd.Stdin = strings.NewReader(strings.Join(cmds, "\n") + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("debugfs dump sdk34 vendor: %w\n%s", err, out)
	}
	_ = os.Remove(ext4Vendor)
	for _, p := range []string{filepath.Join(outDir, "keymint-service"), filepath.Join(outDir, "android.hardware.audio.service")} {
		if fi, err := os.Stat(p); err != nil || fi.Size() == 0 {
			return "", fmt.Errorf("failed to extract %s from %s", filepath.Base(p), sdkZip)
		}
	}
	return outDir, nil
}

func patchGSISystemImg(ctx context.Context, tc *buildy.TargetContext, srcImg, dstImg, work, cisshdPath, pinPath, rcText, abi string) error {
	if err := copyFile(srcImg, dstImg); err != nil {
		return err
	}
	fi, err := os.Stat(dstImg)
	if err != nil {
		return err
	}
	if err := os.Truncate(dstImg, fi.Size()+48*1024*1024); err != nil {
		return err
	}
	_ = exec.CommandContext(ctx, sbinTool("e2fsck"), "-fy", "-E", "unshare_blocks", dstImg).Run()
	if err := tc.Command(ctx, sbinTool("resize2fs"), dstImg); err != nil {
		return fmt.Errorf("resize2fs GSI system.img: %w", err)
	}

	oldProp, err := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", "cat /system/build.prop", dstImg).Output()
	if err != nil {
		return fmt.Errorf("reading /system/build.prop from GSI: %w", err)
	}
	newProp := setPropLines(string(oldProp), []string{
		"ro.debuggable=1",
		"ro.force.debuggable=1",
		"ro.secure=0",
		"ro.adb.secure=0",
		"persist.sys.usb.config=adb",
		"persist.adb.tcp.port=5555",
		"service.adb.tcp.port=5555",
		"ro.system.product.cpu.abilist=" + abi,
		"ro.system.product.cpu.abilist32=",
		"ro.system.product.cpu.abilist64=" + abi,
		"ro.product.cpu.abilist=" + abi,
		"ro.product.cpu.abilist32=",
		"ro.product.cpu.abilist64=" + abi,
		"ro.zygote=zygote64",
		"debug.sf.nobootanimation=1",
		"ro.setupwizard.mode=DISABLED",
		"sys.use_memfd=true",
	})

	oldCIL, err := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", "cat /system/etc/selinux/plat_sepolicy.cil", dstImg).Output()
	if err != nil {
		return fmt.Errorf("reading plat_sepolicy.cil from GSI: %w", err)
	}
	oldCILStr := string(oldCIL)
	var permLines []string
	for _, t := range []string{"kernel", "su", "init", "ueventd", "apexd", "overlay_remounter"} {
		if strings.Contains(oldCILStr, "(type "+t+")") {
			permLines = append(permLines, "(typepermissive "+t+")")
		}
	}
	extraCIL := "\n" + strings.Join(permLines, "\n") + "\n" +
		"(allow init selinuxfs (file (write open getattr)))\n" +
		"(allow init kernel (security (setenforce)))\n"

	propFile := filepath.Join(work, "gsi_build.prop")
	cilFile := filepath.Join(work, "gsi_plat_sepolicy.cil")
	rcFile := filepath.Join(work, "gsi_cisshd.rc")
	lblFile := filepath.Join(work, "gsi_sys_lbl")
	if err := os.WriteFile(propFile, []byte(newProp), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(cilFile, []byte(oldCILStr+extraCIL), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(rcFile, []byte(rcText), 0o644); err != nil {
		return err
	}
	if err := writeLabelFile(lblFile, "u:object_r:system_file:s0"); err != nil {
		return err
	}

	var cmds []string
	addFile := func(src, dst string, mode int) {
		cmds = append(cmds,
			"rm "+dst,
			fmt.Sprintf("write %s %s", src, dst),
			fmt.Sprintf("sif %s mode 0%o", dst, 0o100000|mode),
			fmt.Sprintf("sif %s uid 0", dst),
			fmt.Sprintf("sif %s gid 0", dst),
			fmt.Sprintf("ea_set -f %s %s security.selinux", lblFile, dst),
		)
	}
	addFile(propFile, "/system/build.prop", 0o644)
	addFile(cilFile, "/system/etc/selinux/plat_sepolicy.cil", 0o644)
	addFile(cisshdPath, "/system/bin/cisshd", 0o755)
	addFile(pinPath, "/system/bin/pin_gpumem", 0o755)
	addFile(rcFile, "/system/etc/init/cisshd.rc", 0o644)
	cmds = append(cmds,
		"rm /system/etc/init/cppreopts.rc",
		"rm /system/etc/init/bootanim.rc",
		"rm /system/etc/bpf/gpuMem.bpf",
		"rm /system/etc/bpf/gpuWork.bpf",
		"rm /system/etc/bpf/gpuMem.o",
		"rm /system/etc/bpf/gpuWork.o",
	)
	return debugfs(ctx, dstImg, strings.Join(cmds, "\n")+"\n")
}

func buildScratchAOSP14To16(
	ctx context.Context,
	work, fstabText, vndBuildProp, odmBuildProp, sdkDir, cisshdPath, pinPath, abi string,
	overlaySystem bool,
) (string, error) {
	scratchImg := filepath.Join(work, "scratch.ext4")
	_ = os.Remove(scratchImg)
	if out, err := exec.CommandContext(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", scratchImg, "64M").CombinedOutput(); err != nil {
		return "", fmt.Errorf("mke2fs scratch: %w\n%s", err, out)
	}

	rcFile := filepath.Join(work, "cisshd.rc")
	fstabFile := filepath.Join(work, "fstab.cf.ext4.cts")
	kmWrap := filepath.Join(work, "keymint_wrapper.sh")
	vndPropFile := filepath.Join(work, "vendor_build.prop")
	odmPropFile := filepath.Join(work, "odm_build.prop")
	if err := os.WriteFile(rcFile, []byte(aospCISSHDRC14To16), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(fstabFile, []byte(fstabText), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(kmWrap, []byte("#!/vendor/bin/sh\nexport LD_LIBRARY_PATH=/vendor/lib64/km\nexec /vendor/bin/hw/keymint-v2 \"$@\"\n"), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(vndPropFile, []byte(setPropLines(vndBuildProp, []string{
		"ro.vendor.product.cpu.abilist=" + abi,
		"ro.vendor.product.cpu.abilist32=",
		"ro.vendor.product.cpu.abilist64=" + abi,
		"ro.zygote=zygote64",
	})), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(odmPropFile, []byte(setPropLines(odmBuildProp, []string{
		"ro.odm.product.cpu.abilist=" + abi,
		"ro.odm.product.cpu.abilist32=",
		"ro.odm.product.cpu.abilist64=" + abi,
	})), 0o644); err != nil {
		return "", err
	}

	sysLbl := filepath.Join(work, "lbl_system")
	ovlLbl := filepath.Join(work, "lbl_overlay")
	vndLbl := filepath.Join(work, "lbl_vendor")
	vndCfgLbl := filepath.Join(work, "lbl_vendor_cfg")
	kmLbl := filepath.Join(work, "lbl_km_exec")
	audLbl := filepath.Join(work, "lbl_aud_exec")
	for _, pair := range [][2]string{
		{sysLbl, "u:object_r:system_file:s0"},
		{ovlLbl, "u:object_r:overlayfs_file:s0"},
		{vndLbl, "u:object_r:vendor_file:s0"},
		{vndCfgLbl, "u:object_r:vendor_configs_file:s0"},
		{kmLbl, "u:object_r:hal_keymint_default_exec:s0"},
		{audLbl, "u:object_r:hal_audio_default_exec:s0"},
	} {
		if err := writeLabelFile(pair[0], pair[1]); err != nil {
			return "", err
		}
	}

	cmds := []string{
		"mkdir /overlay",
		"mkdir /overlay/vendor",
		"mkdir /overlay/vendor/upper",
		"mkdir /overlay/vendor/upper/apex",
		"mkdir /overlay/vendor/upper/bin",
		"mkdir /overlay/vendor/upper/bin/hw",
		"mkdir /overlay/vendor/upper/lib64",
		"mkdir /overlay/vendor/upper/lib64/km",
		"mkdir /overlay/vendor/upper/etc",
		"mkdir /overlay/vendor/upper/etc/init",
		"mkdir /overlay/vendor/upper/etc/vintf",
		"mkdir /overlay/vendor/upper/etc/vintf/manifest",
		"mkdir /overlay/vendor/work",
		"mkdir /overlay/odm",
		"mkdir /overlay/odm/upper",
		"mkdir /overlay/odm/upper/etc",
		"mkdir /overlay/odm/work",
	}
	addFile := func(src, dst string, mode int, lbl string) {
		cmds = append(cmds,
			fmt.Sprintf("write %s %s", src, dst),
			fmt.Sprintf("sif %s mode 0%o", dst, 0o100000|mode),
			fmt.Sprintf("sif %s uid 0", dst),
			fmt.Sprintf("sif %s gid 0", dst),
			fmt.Sprintf("ea_set -f %s %s security.selinux", lbl, dst),
		)
	}

	if overlaySystem {
		// Android 14 Cuttlefish uses read-only EROFS system_a (already userdebug),
		// so inject cisshd, pin_gpumem, cisshd.rc, and whiteouts via /overlay/system.
		cmds = append(cmds,
			"mkdir /overlay/system",
			"mkdir /overlay/system/upper",
			"mkdir /overlay/system/upper/bin",
			"mkdir /overlay/system/upper/etc",
			"mkdir /overlay/system/upper/etc/bpf",
			"mkdir /overlay/system/upper/etc/init",
			"mkdir /overlay/system/work",
		)
		addFile(cisshdPath, "/overlay/system/upper/bin/cisshd", 0o755, sysLbl)
		addFile(pinPath, "/overlay/system/upper/bin/pin_gpumem", 0o755, sysLbl)
		addFile(rcFile, "/overlay/system/upper/etc/init/cisshd.rc", 0o644, sysLbl)
		for _, p := range []string{"/overlay/system", "/overlay/system/work"} {
			cmds = append(cmds, fmt.Sprintf("sif %s mode 040755", p), fmt.Sprintf("sif %s uid 0", p), fmt.Sprintf("sif %s gid 0", p), fmt.Sprintf("ea_set -f %s %s security.selinux", ovlLbl, p))
		}
		for _, p := range []string{"/overlay/system/upper", "/overlay/system/upper/bin", "/overlay/system/upper/etc", "/overlay/system/upper/etc/bpf", "/overlay/system/upper/etc/init"} {
			cmds = append(cmds, fmt.Sprintf("sif %s mode 040755", p), fmt.Sprintf("sif %s uid 0", p), fmt.Sprintf("sif %s gid 0", p), fmt.Sprintf("ea_set -f %s %s security.selinux", sysLbl, p))
		}
		cmds = append(cmds,
			"cd /overlay/system/upper/etc/init",
			"mknod cppreopts.rc c 0 0",
			fmt.Sprintf("ea_set -f %s cppreopts.rc security.selinux", sysLbl),
			"mknod bootanim.rc c 0 0",
			fmt.Sprintf("ea_set -f %s bootanim.rc security.selinux", sysLbl),
			"cd /overlay/system/upper/etc/bpf",
			"mknod gpuMem.bpf c 0 0",
			fmt.Sprintf("ea_set -f %s gpuMem.bpf security.selinux", sysLbl),
			"mknod gpuWork.bpf c 0 0",
			fmt.Sprintf("ea_set -f %s gpuWork.bpf security.selinux", sysLbl),
			"mknod gpuMem.o c 0 0",
			fmt.Sprintf("ea_set -f %s gpuMem.o security.selinux", sysLbl),
			"mknod gpuWork.o c 0 0",
			fmt.Sprintf("ea_set -f %s gpuWork.o security.selinux", sysLbl),
			"cd /",
		)
	}

	addFile(fstabFile, "/overlay/vendor/upper/etc/fstab.cf.ext4.cts", 0o644, vndCfgLbl)
	addFile(filepath.Join(sdkDir, "android.hardware.audio.service"), "/overlay/vendor/upper/bin/hw/android.hardware.audio.service", 0o755, audLbl)
	addFile(vndPropFile, "/overlay/vendor/upper/build.prop", 0o644, vndLbl)
	addFile(odmPropFile, "/overlay/odm/upper/etc/build.prop", 0o644, vndCfgLbl)
	addFile(kmWrap, "/overlay/vendor/upper/bin/hw/android.hardware.security.keymint-service.rust", 0o755, kmLbl)
	addFile(filepath.Join(sdkDir, "keymint-service"), "/overlay/vendor/upper/bin/hw/keymint-v2", 0o755, kmLbl)
	for _, so := range sdk34KeyMintLibs {
		addFile(filepath.Join(sdkDir, "lib64", so), "/overlay/vendor/upper/lib64/km/"+so, 0o644, vndLbl)
	}

	for _, p := range []string{"/overlay", "/overlay/vendor", "/overlay/vendor/work", "/overlay/odm", "/overlay/odm/work"} {
		cmds = append(cmds, fmt.Sprintf("sif %s mode 040755", p), fmt.Sprintf("sif %s uid 0", p), fmt.Sprintf("sif %s gid 0", p), fmt.Sprintf("ea_set -f %s %s security.selinux", ovlLbl, p))
	}
	for _, p := range []string{"/overlay/vendor/upper", "/overlay/vendor/upper/apex", "/overlay/vendor/upper/bin", "/overlay/vendor/upper/bin/hw", "/overlay/vendor/upper/lib64", "/overlay/vendor/upper/lib64/km", "/overlay/odm/upper"} {
		cmds = append(cmds, fmt.Sprintf("sif %s mode 040755", p), fmt.Sprintf("sif %s uid 0", p), fmt.Sprintf("sif %s gid 0", p), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, p))
	}
	for _, p := range []string{"/overlay/vendor/upper/etc", "/overlay/vendor/upper/etc/init", "/overlay/vendor/upper/etc/vintf", "/overlay/vendor/upper/etc/vintf/manifest", "/overlay/odm/upper/etc"} {
		cmds = append(cmds, fmt.Sprintf("sif %s mode 040755", p), fmt.Sprintf("sif %s uid 0", p), fmt.Sprintf("sif %s gid 0", p), fmt.Sprintf("ea_set -f %s %s security.selinux", vndCfgLbl, p))
	}

	cmds = append(cmds, "cd /overlay/vendor/upper/apex")
	for _, apex := range cf17VendorApexWhiteouts {
		cmds = append(cmds, fmt.Sprintf("mknod %s c 0 0", apex), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, apex))
	}
	cmds = append(cmds, "cd /overlay/vendor/upper/etc/init")
	for _, rc := range cf14VendorInitWhiteouts {
		cmds = append(cmds, fmt.Sprintf("mknod %s c 0 0", rc), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, rc))
	}
	cmds = append(cmds, "cd /overlay/vendor/upper/etc/vintf/manifest")
	for _, xml := range cf14VendorVintfWhiteouts {
		cmds = append(cmds, fmt.Sprintf("mknod %s c 0 0", xml), fmt.Sprintf("ea_set -f %s %s security.selinux", vndLbl, xml))
	}
	cmds = append(cmds, "cd /")

	if err := debugfs(ctx, scratchImg, strings.Join(cmds, "\n")+"\n"); err != nil {
		return "", err
	}
	return scratchImg, nil
}

func (b aospBuilder) settleAndVerify(ctx context.Context, tc *buildy.TargetContext, work, kernelPath, initrdPath, rawDisk string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	bin, machine, cpu := qemu.BootDefaultsForArch(b.rel.arch)
	isTCG := strings.Contains(machine, "accel=tcg")
	if b.rel.arch == "arm64" && !strings.Contains(machine, "gic-version=") {
		machine += ",gic-version=3"
	}
	if b.rel.arch == "amd64" {
		machine += ",vmport=off"
	}
	console := "ttyS0"
	gpuDev := "virtio-vga"
	if b.rel.arch == "arm64" {
		console = "ttyAMA0"
		gpuDev = "virtio-gpu-pci,disable-legacy=on"
	}
	cmdline := fmt.Sprintf("console=%s,115200 androidboot.console=%s printk.devkmsg=on audit=0 panic=-1 loop.max_part=7 init=/init bootconfig", console, console)

	serialLog := filepath.Join(work, "settle.log")
	args := []string{
		"-name", b.Spec().ID() + "-settle",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "4",
		"-m", "3072",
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

	sshTimeout := 4 * time.Minute
	bootTimeout := 5 * time.Minute
	if isTCG {
		sshTimeout = 10 * time.Minute
		bootTimeout = 12 * time.Minute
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

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	serr := out.Close()
	if cerr != nil {
		return cerr
	}
	return serr
}
