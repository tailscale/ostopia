// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"context"
	"fmt"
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

const (
	// These are upstream pure-AOSP Cuttlefish userdebug archives (plain ext4
	// logical partitions in super.img) for Android 11, 12, and 13.
	cf11Build     = "17288181"
	cf11AMD64Name = "aosp_cf_x86_64_only_phone-img-" + cf11Build + ".zip"
	cf11AMD64URL  = "https://ci.android.com/builds/submitted/" + cf11Build + "/aosp_cf_x86_64_only_phone-userdebug/latest/raw/" + cf11AMD64Name
	cf11ARM64Name = "aosp_cf_arm64_phone-img-" + cf11Build + ".zip"
	cf11ARM64URL  = "https://ci.android.com/builds/submitted/" + cf11Build + "/aosp_cf_arm64_phone-userdebug/latest/raw/" + cf11ARM64Name

	cf12Build     = "17334993"
	cf12AMD64Name = "aosp_cf_x86_64_only_phone-img-" + cf12Build + ".zip"
	cf12AMD64URL  = "https://ci.android.com/builds/submitted/" + cf12Build + "/aosp_cf_x86_64_only_phone-userdebug/latest/raw/" + cf12AMD64Name
	cf12ARM64Name = "aosp_cf_arm64_phone-img-" + cf12Build + ".zip"
	cf12ARM64URL  = "https://ci.android.com/builds/submitted/" + cf12Build + "/aosp_cf_arm64_phone-userdebug/latest/raw/" + cf12ARM64Name

	cf13Build     = "17293813"
	cf13AMD64Name = "aosp_cf_x86_64_only_phone-img-" + cf13Build + ".zip"
	cf13AMD64URL  = "https://ci.android.com/builds/submitted/" + cf13Build + "/aosp_cf_x86_64_only_phone-userdebug/latest/raw/" + cf13AMD64Name
	cf13ARM64Name = "aosp_cf_arm64_phone-img-" + cf13Build + ".zip"
	cf13ARM64URL  = "https://ci.android.com/builds/submitted/" + cf13Build + "/aosp_cf_arm64_phone-userdebug/latest/raw/" + cf13ARM64Name
)

type aospCF515Release struct {
	version  string // "11", "12", "13"
	apiLevel int    // 30, 31, 33
	codename string
	arch     string // "amd64" or "arm64"
}

type aospCF515Builder struct {
	rel aospCF515Release
}

// NewAOSP11 returns the builder for Android 11 (API 30) AOSP amd64.
func NewAOSP11() ostopia.Builder {
	return aospCF515Builder{aospCF515Release{"11", 30, "Red Velvet Cake", "amd64"}}
}

// NewAOSP11ARM64 returns the builder for Android 11 (API 30) AOSP arm64.
func NewAOSP11ARM64() ostopia.Builder {
	return aospCF515Builder{aospCF515Release{"11", 30, "Red Velvet Cake", "arm64"}}
}

// NewAOSP12 returns the builder for Android 12 (API 31) AOSP amd64.
func NewAOSP12() ostopia.Builder {
	return aospCF515Builder{aospCF515Release{"12", 31, "Snow Cone", "amd64"}}
}

// NewAOSP12ARM64 returns the builder for Android 12 (API 31) AOSP arm64.
func NewAOSP12ARM64() ostopia.Builder {
	return aospCF515Builder{aospCF515Release{"12", 31, "Snow Cone", "arm64"}}
}

// NewAOSP13 returns the builder for Android 13 (API 33) AOSP amd64.
func NewAOSP13() ostopia.Builder {
	return aospCF515Builder{aospCF515Release{"13", 33, "Tiramisu", "amd64"}}
}

// NewAOSP13ARM64 returns the builder for Android 13 (API 33) AOSP arm64.
func NewAOSP13ARM64() ostopia.Builder {
	return aospCF515Builder{aospCF515Release{"13", 33, "Tiramisu", "arm64"}}
}

func (b aospCF515Builder) Spec() image.Spec {
	return image.Spec{OS: "android", Distro: "aosp", Version: b.rel.version, Arch: b.rel.arch}
}

func (b aospCF515Builder) Aliases() []string {
	v := b.rel.version
	if b.rel.arch == "arm64" {
		return []string{
			"android-" + v + "-arm64",
			"android-aosp-" + v + "-arm64",
			"aosp-" + v + "-arm64",
		}
	}
	return []string{
		"android-" + v,
		"android-aosp-" + v,
		"aosp-" + v,
	}
}

func (b aospCF515Builder) Desc() string {
	return fmt.Sprintf("Android %s (%s) AOSP (%s)", b.rel.version, b.rel.codename, b.rel.arch)
}

func (b aospCF515Builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	cacheDir := filepath.Join(cfg.CacheRoot, "android-aosp")

	var cfSpec ostopia.DownloadSpec
	switch {
	case b.rel.version == "11" && b.rel.arch == "amd64":
		cfSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf11AMD64Name), URL: cf11AMD64URL}
	case b.rel.version == "11" && b.rel.arch == "arm64":
		cfSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf11ARM64Name), URL: cf11ARM64URL}
	case b.rel.version == "12" && b.rel.arch == "amd64":
		cfSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf12AMD64Name), URL: cf12AMD64URL}
	case b.rel.version == "12" && b.rel.arch == "arm64":
		cfSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf12ARM64Name), URL: cf12ARM64URL}
	case b.rel.version == "13" && b.rel.arch == "amd64":
		cfSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf13AMD64Name), URL: cf13AMD64URL}
	case b.rel.version == "13" && b.rel.arch == "arm64":
		cfSpec = ostopia.DownloadSpec{Dest: filepath.Join(cacheDir, cf13ARM64Name), URL: cf13ARM64URL}
	}

	downloads := []ostopia.DownloadSpec{cfSpec}
	var sdkZip string
	if b.rel.arch == "arm64" || b.rel.version == "13" {
		if b.rel.arch == "arm64" {
			sdkZip = filepath.Join(cacheDir, sdk34ARM64Name)
			downloads = append(downloads, ostopia.DownloadSpec{Dest: sdkZip, URL: sdk34ARM64URL, SHA1: sdk34ARM64SHA1})
		} else {
			sdkZip = filepath.Join(cacheDir, sdk34AMD64Name)
			downloads = append(downloads, ostopia.DownloadSpec{Dest: sdkZip, URL: sdk34AMD64URL, SHA1: sdk34AMD64SHA1})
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
			USBTablet:  true,
		},
		UploadFiles: []string{"disk.qcow2", "kernel", "initrd.img"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return b.build(ctx, tc, cfg, cfSpec.Dest, sdkZip, vd)
		},
	})
	return nil
}

const fstabA11 = `system /system ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
/dev/block/by-name/userdata /data ext4 nodev,noatime,nosuid,errors=panic wait,formattable
/dev/block/by-name/cache /cache ext4 nodev,noatime,nosuid,errors=panic wait,formattable
/dev/block/by-name/metadata /metadata ext4 nodev,noatime,nosuid,errors=panic wait,formattable,first_stage_mount,check
/dev/block/by-name/misc /misc emmc defaults defaults
odm /odm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
product /product ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
system_ext /system_ext ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
vendor /vendor ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
`

const fstabA12 = `system /system ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
/dev/block/by-name/userdata /data ext4 nodev,noatime,nosuid,errors=panic latemount,wait,check,quota,formattable
/dev/block/by-name/metadata /metadata ext4 nodev,noatime,nosuid,errors=panic wait,formattable,first_stage_mount,check
/dev/block/by-name/misc /misc emmc defaults defaults
odm /odm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
product /product ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
system_ext /system_ext ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
vendor /vendor ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
vendor_dlkm /vendor_dlkm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
odm_dlkm /odm_dlkm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
`

const fstabA13 = `system /system ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
/dev/block/by-name/userdata /data ext4 nodev,noatime,nosuid,errors=panic latemount,wait,check,quota,formattable
/dev/block/by-name/metadata /metadata ext4 nodev,noatime,nosuid wait,check,formattable,first_stage_mount
/dev/block/by-name/misc /misc emmc defaults defaults
odm /odm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
product /product ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
system_ext /system_ext ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
vendor /vendor ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
vendor_dlkm /vendor_dlkm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
odm_dlkm /odm_dlkm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
system_dlkm /system_dlkm ext4 noatime,ro,errors=panic wait,logical,first_stage_mount,slotselect
`

const cisshdA11RC = `on early-init
    setprop ro.vendor.hwcomposer.display_finder_mode drm
    setprop debug.stagefright.c2-poolmask 3670016
    setprop ro.adb.secure 0
    setprop persist.adb.tcp.port 5555
    setprop service.adb.tcp.port 5555
    setprop debug.sf.nobootanimation 1
    setprop ro.setupwizard.mode DISABLED

on init
    symlink /system/bin /bin
    mkdir /dev/input 0755 root root

on property:sys.cppreopt=requested
    setprop sys.cppreopt finished

service cisshd /system/bin/cisshd --listen=:22 --user=android --password=admin --home=/data/local/tmp
    class core
    user root
    group root
    seclabel u:r:su:s0
    setenv HOSTNAME android
    disabled

on post-fs-data
    start cisshd

on boot
    stop socket_vsock_proxy
    stop seriallogging
    stop setup_wifi
    stop rename_eth1
    start adbd
`

const cisshdA12RC = `on early-init
    setprop ro.vendor.hwcomposer.display_finder_mode drm
    setprop debug.stagefright.c2-poolmask 3670016
    setprop ro.adb.secure 0
    setprop persist.adb.tcp.port 5555
    setprop service.adb.tcp.port 5555
    setprop debug.sf.nobootanimation 1
    setprop ro.setupwizard.mode DISABLED

on init
    symlink /system/bin /bin
    mkdir /dev/input 0755 root root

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
    start cisshd

on boot
    stop socket_vsock_proxy
    stop seriallogging
    stop bt_vhci_forwarder
    stop setup_wifi
    stop rename_eth1
    start adbd
`

const cisshdA13RC = `on early-init
    setprop ro.vendor.disable_rename_eth0 1
    setprop ro.adb.secure 0
    setprop persist.adb.tcp.port 5555
    setprop service.adb.tcp.port 5555
    setprop debug.sf.nobootanimation 1
    setprop ro.setupwizard.mode DISABLED

on init
    symlink /system/bin /bin
    mkdir /dev/input 0755 root root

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
    start cisshd

on boot
    stop socket_vsock_proxy
    stop seriallogging
    stop bt_vhci_forwarder
    stop vendor.ril-daemon
    start adbd
`

const keymintSoftA13RC = `service vendor.keymint-default /vendor/bin/hw/android.hardware.security.keymint-service
    class early_hal
    user nobody
    seclabel u:r:su:s0
`

const keymintSoftA13XML = `<manifest version="1.0" type="device">
    <hal format="aidl">
        <name>android.hardware.security.keymint</name>
        <version>2</version>
        <fqname>IKeyMintDevice/default</fqname>
    </hal>
    <hal format="aidl">
        <name>android.hardware.security.keymint</name>
        <version>2</version>
        <fqname>IRemotelyProvisionedComponent/default</fqname>
    </hal>
    <hal format="aidl">
        <name>android.hardware.security.sharedsecret</name>
        <fqname>ISharedSecret/default</fqname>
    </hal>
    <hal format="aidl">
        <name>android.hardware.security.secureclock</name>
        <fqname>ISecureClock/default</fqname>
    </hal>
</manifest>
`

const boringSSL64RC = `on early-init && property:ro.product.cpu.abilist64=*
    exec_start boringssl_self_test64_vendor

service boringssl_self_test64_vendor /vendor/bin/boringssl_self_test64
    setenv BORINGSSL_SELF_TEST_CREATE_FLAG true
    reboot_on_failure reboot,boringssl-self-check-failed
    stdio_to_kmsg
`

var serialloggingServiceRE = regexp.MustCompile(`(?s)service seriallogging .*?\n\n`)

func (b aospCF515Builder) build(
	ctx context.Context,
	tc *buildy.TargetContext,
	cfg ostopia.Config,
	cfZip, sdkZip string,
	vd *ostopia.VersionDir,
) error {
	work, err := os.MkdirTemp(filepath.Dir(vd.Dir), ".aosp515-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	// 1. Build or reuse the shared Linux 5.15 LTS kernel.
	kernelSrc, err := ensureAOSP515Kernel(ctx, tc, cfg.CacheRoot, b.rel.arch)
	if err != nil {
		return err
	}
	outKernel := filepath.Join(vd.Dir, "kernel")
	if err := copyFile(kernelSrc, outKernel); err != nil {
		return fmt.Errorf("copying kernel: %w", err)
	}

	// 2. Cross-compile static cisshd (and pin_gpumem for Android 12/13).
	cisshdPath := filepath.Join(work, "cisshd")
	tc.Logf("cross-compiling static cisshd (linux/%s)...", b.rel.arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "linux", b.rel.arch, "-s -w"); err != nil {
		return fmt.Errorf("building cisshd: %w", err)
	}
	var pinPath string
	if b.rel.version != "11" {
		pinPath = filepath.Join(work, "pin_gpumem")
		tc.Logf("cross-compiling static pin_gpumem (linux/%s)...", b.rel.arch)
		if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/android/pin_gpumem", pinPath, "linux", b.rel.arch, "-s -w"); err != nil {
			return fmt.Errorf("building pin_gpumem: %w", err)
		}
	}

	// 3. Stream-extract active *_a logical partitions directly from super.img
	// inside the Cuttlefish zip without writing the 6-7 GiB raw super.img.
	partOrder := []string{"odm_a", "product_a", "system_a", "system_ext_a", "vendor_a"}
	if b.rel.version == "12" {
		partOrder = []string{"odm_a", "odm_dlkm_a", "product_a", "system_a", "system_ext_a", "vendor_a", "vendor_dlkm_a"}
	} else if b.rel.version == "13" {
		partOrder = []string{"odm_a", "odm_dlkm_a", "product_a", "system_a", "system_dlkm_a", "system_ext_a", "vendor_a", "vendor_dlkm_a"}
	}
	wantParts := make(map[string]bool, len(partOrder))
	for _, n := range partOrder {
		wantParts[n] = true
	}
	partsDir := filepath.Join(work, "parts")
	tc.Logf("streaming %d logical partitions from %s/super.img...", len(partOrder), filepath.Base(cfZip))
	parts, err := extractLPPartitionsFromZip(cfZip, "super.img", partsDir, wantParts)
	if err != nil {
		return fmt.Errorf("extracting LP partitions from %s: %w", filepath.Base(cfZip), err)
	}
	for _, n := range partOrder {
		if parts[n] == "" {
			return fmt.Errorf("missing logical partition %s in %s/super.img", n, filepath.Base(cfZip))
		}
	}

	// 4. Extract sdk34 vendor binaries when needed (64-bit audio HAL on arm64,
	// local software KeyMint v2 on Android 13).
	var sdkBinsDir string
	if sdkZip != "" {
		tc.Logf("extracting sdk34 vendor binaries (%s)...", aospABI(b.rel.arch))
		sdkBinsDir, err = extractSDK34VendorBins(ctx, work, sdkZip, aospABI(b.rel.arch))
		if err != nil {
			return fmt.Errorf("extracting sdk34 vendor bins: %w", err)
		}
		if b.rel.arch == "arm64" {
			audioPath := filepath.Join(sdkBinsDir, "android.hardware.audio.service")
			if err := patchSDK34AudioServiceCompat(audioPath); err != nil {
				return fmt.Errorf("patching sdk34 audio service: %w", err)
			}
		}
	}

	stage := filepath.Join(work, "stage")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return err
	}
	sysLbl := filepath.Join(stage, "lbl_sys")
	vndLbl := filepath.Join(stage, "lbl_vnd")
	audioLbl := filepath.Join(stage, "lbl_audio")
	if err := writeLabelFile(sysLbl, "u:object_r:system_file:s0"); err != nil {
		return err
	}
	if err := writeLabelFile(vndLbl, "u:object_r:vendor_file:s0"); err != nil {
		return err
	}
	if err := writeLabelFile(audioLbl, "u:object_r:hal_audio_default_exec:s0"); err != nil {
		return err
	}

	// 5. Patch system_a.img offline.
	sysGrow := 160
	if b.rel.version == "11" {
		sysGrow = 128
	}
	tc.Logf("patching system_a.img (+%d MiB, cisshd, build.prop)...", sysGrow)
	if err := growAndUnshareExt4(ctx, parts["system_a"], sysGrow); err != nil {
		return fmt.Errorf("growing system_a: %w", err)
	}
	rcText := cisshdA11RC
	if b.rel.version == "12" {
		rcText = cisshdA12RC
	} else if b.rel.version == "13" {
		rcText = cisshdA13RC
	}
	rcPath := filepath.Join(stage, "cisshd.rc")
	if err := os.WriteFile(rcPath, []byte(rcText), 0o644); err != nil {
		return err
	}
	oldSBP, err := debugfsCat(ctx, parts["system_a"], "/system/build.prop")
	if err != nil {
		return fmt.Errorf("reading /system/build.prop: %w", err)
	}
	sbpKVs := []string{
		"ro.adb.secure=0",
		"persist.adb.tcp.port=5555",
		"service.adb.tcp.port=5555",
		"debug.sf.nobootanimation=1",
		"ro.setupwizard.mode=DISABLED",
	}
	if b.rel.arch == "arm64" {
		sbpKVs = append(sbpKVs,
			"ro.system.product.cpu.abilist=arm64-v8a",
			"ro.system.product.cpu.abilist32=",
			"ro.system.product.cpu.abilist64=arm64-v8a",
		)
	}
	sbpPath := filepath.Join(stage, "system_build.prop")
	if err := os.WriteFile(sbpPath, []byte(setPropLines(oldSBP, sbpKVs)), 0o644); err != nil {
		return err
	}
	var sysCmds strings.Builder
	writeDebugfsAdd(&sysCmds, cisshdPath, "/system/bin/cisshd", 0o755, sysLbl)
	if pinPath != "" {
		writeDebugfsAdd(&sysCmds, pinPath, "/system/bin/pin_gpumem", 0o755, sysLbl)
	}
	writeDebugfsAdd(&sysCmds, rcPath, "/system/etc/init/cisshd.rc", 0o644, sysLbl)
	writeDebugfsAdd(&sysCmds, sbpPath, "/system/build.prop", 0o644, sysLbl)
	if err := runDebugfsChecked(ctx, parts["system_a"], sysCmds.String()); err != nil {
		return fmt.Errorf("patching system_a: %w", err)
	}

	// 6. Patch vendor_a.img offline.
	vndGrow := 96
	if b.rel.version == "11" {
		vndGrow = 64
	}
	tc.Logf("patching vendor_a.img (+%d MiB, fstab, HALs)...", vndGrow)
	if err := growAndUnshareExt4(ctx, parts["vendor_a"], vndGrow); err != nil {
		return fmt.Errorf("growing vendor_a: %w", err)
	}
	if err := b.patchVendorImg(ctx, parts["vendor_a"], stage, sdkBinsDir, vndLbl, audioLbl); err != nil {
		return fmt.Errorf("patching vendor_a: %w", err)
	}

	// 7. Patch odm_a.img for 64-bit-only ABI on arm64.
	if b.rel.arch == "arm64" {
		tc.Logf("patching odm_a.img for 64-bit-only arm64 ABI...")
		if err := growAndUnshareExt4(ctx, parts["odm_a"], 8); err != nil {
			return fmt.Errorf("growing odm_a: %w", err)
		}
		oldOBP, err := debugfsCat(ctx, parts["odm_a"], "/etc/build.prop")
		if err != nil {
			return fmt.Errorf("reading odm /etc/build.prop: %w", err)
		}
		obpPath := filepath.Join(stage, "odm_build.prop")
		if err := os.WriteFile(obpPath, []byte(setPropLines(oldOBP, []string{
			"ro.odm.product.cpu.abilist=arm64-v8a",
			"ro.odm.product.cpu.abilist32=",
			"ro.odm.product.cpu.abilist64=arm64-v8a",
		})), 0o644); err != nil {
			return err
		}
		var odmCmds strings.Builder
		writeDebugfsAdd(&odmCmds, obpPath, "/etc/build.prop", 0o644, vndLbl)
		if err := runDebugfsChecked(ctx, parts["odm_a"], odmCmds.String()); err != nil {
			return fmt.Errorf("patching odm_a: %w", err)
		}
	}

	// 8. Build patched initrd.img.
	outInitrd := filepath.Join(vd.Dir, "initrd.img")
	tc.Logf("building patched initrd.img...")
	if err := b.buildInitrd(cfZip, outInitrd); err != nil {
		return fmt.Errorf("building initrd.img: %w", err)
	}

	// 9. Assemble single GPT raw disk with tight liblp super + metadata + userdata.
	metaImg := filepath.Join(stage, "metadata.ext4")
	dataImg := filepath.Join(stage, "userdata.ext4")
	if out, err := exec.CommandContext(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", metaImg, "16M").CombinedOutput(); err != nil {
		return fmt.Errorf("mke2fs metadata: %w\n%s", err, out)
	}
	if out, err := exec.CommandContext(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", dataImg, "1024M").CombinedOutput(); err != nil {
		return fmt.Errorf("mke2fs userdata: %w\n%s", err, out)
	}
	var cacheImg string
	if b.rel.version == "11" {
		cacheImg = filepath.Join(stage, "cache.ext4")
		if out, err := exec.CommandContext(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-F", "-b", "4096", "-E", "root_owner=0:0", cacheImg, "64M").CombinedOutput(); err != nil {
			return fmt.Errorf("mke2fs cache: %w\n%s", err, out)
		}
	}

	lpSpecs := make([]lpPartSpec, 0, len(partOrder))
	for _, n := range partOrder {
		lpSpecs = append(lpSpecs, lpPartSpec{Name: n, Path: parts[n]})
	}
	superMiB, err := computeSuperLPMiB(lpSpecs)
	if err != nil {
		return err
	}

	var gptParts []gptPartSpec
	curMiB := uint64(1)
	addGPT := func(name string, szMiB uint64) uint64 {
		start := curMiB
		gptParts = append(gptParts, gptPartSpec{Name: name, StartMiB: start, SizeMiB: szMiB})
		curMiB += szMiB
		return start
	}
	superStart := addGPT("super", superMiB)
	metaStart := addGPT("metadata", 16)
	addGPT("misc", 1)
	addGPT("frp", 1)
	var cacheStart uint64
	if b.rel.version == "11" {
		cacheStart = addGPT("cache", 64)
	}
	dataStart := addGPT("userdata", 1024)
	totalMiB := curMiB + 2

	rawDisk := filepath.Join(work, "disk.raw")
	df, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	if err := df.Truncate(int64(totalMiB) << 20); err != nil {
		df.Close()
		return err
	}
	if err := writeGPT(df, totalMiB, gptParts); err != nil {
		df.Close()
		return fmt.Errorf("writing GPT: %w", err)
	}
	tc.Logf("writing %d MiB liblp super + GPT partitions...", superMiB)
	if _, err := writeSuperLP(df, int64(superStart)<<20, lpSpecs); err != nil {
		df.Close()
		return fmt.Errorf("writing super LP: %w", err)
	}
	if err := copySparseFileAt(df, metaImg, int64(metaStart)<<20); err != nil {
		df.Close()
		return err
	}
	if cacheImg != "" {
		if err := copySparseFileAt(df, cacheImg, int64(cacheStart)<<20); err != nil {
			df.Close()
			return err
		}
	}
	if err := copySparseFileAt(df, dataImg, int64(dataStart)<<20); err != nil {
		df.Close()
		return err
	}
	if err := df.Close(); err != nil {
		return err
	}
	_ = os.RemoveAll(partsDir)
	_ = os.RemoveAll(stage)

	// 10. Settle first boot and verify SSH + boot_completed + BPF + SurfaceFlinger.
	if err := b.settleAndVerify(ctx, tc, work, outKernel, outInitrd, rawDisk); err != nil {
		return err
	}

	// 11. Compact raw disk to final QCOW2.
	outQCOW2 := filepath.Join(vd.Dir, "disk.qcow2")
	tc.Logf("converting and compacting disk to %s...", outQCOW2)
	if err := qemubuild.CompactQCOW2(ctx, tc, rawDisk, outQCOW2); err != nil {
		return fmt.Errorf("compacting qcow2: %w", err)
	}
	return nil
}

func (b aospCF515Builder) patchVendorImg(ctx context.Context, vndImg, stage, sdkBinsDir, vndLbl, audioLbl string) error {
	var fstabText, fstabDst, initDst string
	var rmInit, rmVintf, dropHALs []string
	switch b.rel.version {
	case "11":
		fstabText = fstabA11
		fstabDst = "/etc/fstab.ext4"
		initDst = "/etc/init/hw/init.cutf_cvm.rc"
		dropHALs = []string{
			"android.hardware.radio",
			"android.hardware.radio.config",
			"android.hardware.bluetooth",
			"android.hardware.bluetooth.audio",
		}
		rmInit = []string{
			"rild_cuttlefish.rc",
			"android.hardware.bluetooth@1.1-service.sim.rc",
			"android.hardware.gnss@2.1-service.rc",
			"android.hardware.camera.provider@2.6-service-google.rc",
			"rebootescrow-default.rc",
		}
		rmVintf = []string{
			"android.hardware.gnss@2.1-service.xml",
			"android.hardware.camera.provider@2.6-service-google.xml",
			"rebootescrow-default.xml",
		}
	case "12":
		fstabText = fstabA12
		fstabDst = "/etc/fstab.ext4"
		initDst = "/etc/init/hw/init.cutf_cvm.rc"
		dropHALs = []string{
			"android.hardware.radio",
			"android.hardware.radio.config",
			"android.hardware.bluetooth",
			"android.hardware.bluetooth.audio",
		}
		rmInit = []string{
			"rild_cuttlefish.rc",
			"android.hardware.bluetooth@1.1-service.btlinux.rc",
			"android.hardware.camera.provider@2.7-service-google.rc",
			"gnss-default.rc",
			"rebootescrow-default.rc",
		}
		rmVintf = []string{
			"android.hardware.camera.provider@2.7-service-google.xml",
			"gnss-default.xml",
			"gnss@2.1-service.xml",
			"rebootescrow-default.xml",
		}
	case "13":
		fstabText = fstabA13
		fstabDst = "/etc/fstab.cf.ext4.cts"
		initDst = "/etc/init/init.cutf_cvm.rc"
		dropHALs = []string{"android.hardware.bluetooth"}
		rmInit = []string{
			"rild_cuttlefish.rc",
			"bt_vhci_forwarder.rc",
			"android.hardware.bluetooth@1.1-service.btlinux.rc",
			"android.hardware.confirmationui@1.0-service.cuttlefish.rc",
			"android.hardware.gatekeeper@1.0-service.remote.rc",
			"android.hardware.identity-service.remote.rc",
			"android.hardware.security.keymint-service.remote.rc",
			"android.hardware.camera.provider@2.7-service-google.rc",
			"gnss-default.rc",
			"nfc-service-cuttlefish.rc",
			"uwb-service.rc",
			"rebootescrow-default.rc",
			"rename_netiface.rc",
			"init.wifi.sh.rc",
			"setup_wifi.rc",
		}
		rmVintf = []string{
			"android.hardware.radio@2.0.xml",
			"bluetooth_audio.xml",
			"android.hardware.confirmationui@1.0-service.cuttlefish.xml",
			"android.hardware.gatekeeper@1.0-service.remote.xml",
			"android.hardware.identity-service.remote.xml",
			"android.hardware.security.keymint-service.remote.xml",
			"android.hardware.security.secureclock-service.remote.xml",
			"android.hardware.security.sharedsecret-service.remote.xml",
			"android.hardware.camera.provider@2.7-service-google.xml",
			"gnss-default.xml",
			"nfc-service-cuttlefish.xml",
			"uwb-service.xml",
			"rebootescrow-default.xml",
		}
	}
	if b.rel.arch == "arm64" {
		dropHALs = append(dropHALs, "android.hardware.media.omx")
	}

	fstabPath := filepath.Join(stage, "vendor_fstab")
	if err := os.WriteFile(fstabPath, []byte(fstabText), 0o644); err != nil {
		return err
	}

	oldInit, err := debugfsCat(ctx, vndImg, initDst)
	if err != nil {
		return fmt.Errorf("reading %s: %w", initDst, err)
	}
	newInit := oldInit
	for _, rmLine := range []string{
		"    start setup_wifi\n",
		"    start rename_eth1\n",
		"    start rename_eth0\n",
		"    start init_wifi_sh\n",
		"    start bt_vhci_forwarder\n",
		"    start socket_vsock_proxy\n",
	} {
		newInit = strings.ReplaceAll(newInit, rmLine, "")
	}
	newInit = serialloggingServiceRE.ReplaceAllString(newInit, "")
	initPath := filepath.Join(stage, "init.cutf_cvm.rc")
	if err := os.WriteFile(initPath, []byte(newInit), 0o644); err != nil {
		return err
	}

	oldVXML, err := debugfsCat(ctx, vndImg, "/etc/vintf/manifest.xml")
	if err != nil {
		return fmt.Errorf("reading vendor manifest.xml: %w", err)
	}
	vxmlPath := filepath.Join(stage, "vendor_manifest.xml")
	if err := os.WriteFile(vxmlPath, []byte(stripManifestHALs(oldVXML, dropHALs)), 0o644); err != nil {
		return err
	}

	var cmds strings.Builder
	writeDebugfsAdd(&cmds, fstabPath, fstabDst, 0o644, vndLbl)
	writeDebugfsAdd(&cmds, initPath, initDst, 0o644, vndLbl)
	writeDebugfsAdd(&cmds, vxmlPath, "/etc/vintf/manifest.xml", 0o644, vndLbl)
	for _, fn := range rmInit {
		fmt.Fprintf(&cmds, "rm /etc/init/%s\n", fn)
	}
	for _, fn := range rmVintf {
		fmt.Fprintf(&cmds, "rm /etc/vintf/manifest/%s\n", fn)
	}

	if b.rel.version == "13" {
		kmRCPath := filepath.Join(stage, "keymint_soft.rc")
		kmXMLPath := filepath.Join(stage, "keymint_soft.xml")
		if err := os.WriteFile(kmRCPath, []byte(keymintSoftA13RC), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(kmXMLPath, []byte(keymintSoftA13XML), 0o644); err != nil {
			return err
		}
		writeDebugfsAdd(&cmds, filepath.Join(sdkBinsDir, "keymint-service"), "/bin/hw/android.hardware.security.keymint-service", 0o755, vndLbl)
		writeDebugfsAdd(&cmds, kmRCPath, "/etc/init/android.hardware.security.keymint-service.rc", 0o644, vndLbl)
		writeDebugfsAdd(&cmds, kmXMLPath, "/etc/vintf/manifest/android.hardware.security.keymint-service.xml", 0o644, vndLbl)
		for _, so := range sdk34KeyMintLibs {
			writeDebugfsAdd(&cmds, filepath.Join(sdkBinsDir, "lib64", so), "/lib64/"+so, 0o644, vndLbl)
		}
	}

	if b.rel.arch == "arm64" {
		oldVBP, err := debugfsCat(ctx, vndImg, "/build.prop")
		if err != nil {
			return fmt.Errorf("reading vendor /build.prop: %w", err)
		}
		vbpPath := filepath.Join(stage, "vendor_build.prop")
		if err := os.WriteFile(vbpPath, []byte(setPropLines(oldVBP, []string{
			"ro.vendor.product.cpu.abilist=arm64-v8a",
			"ro.vendor.product.cpu.abilist32=",
			"ro.vendor.product.cpu.abilist64=arm64-v8a",
			"ro.zygote=zygote64",
		})), 0o644); err != nil {
			return err
		}
		bsslPath := filepath.Join(stage, "boringssl_self_test.rc")
		if err := os.WriteFile(bsslPath, []byte(boringSSL64RC), 0o644); err != nil {
			return err
		}
		writeDebugfsAdd(&cmds, vbpPath, "/build.prop", 0o644, vndLbl)
		writeDebugfsAdd(&cmds, bsslPath, "/etc/init/boringssl_self_test.rc", 0o644, vndLbl)
		writeDebugfsAdd(&cmds, filepath.Join(sdkBinsDir, "android.hardware.audio.service"), "/bin/hw/android.hardware.audio.service", 0o755, audioLbl)
		cmds.WriteString("rm /etc/init/android.hardware.cas@1.2-service.rc\n")
		cmds.WriteString("rm /etc/vintf/manifest/android.hardware.cas@1.2-service.xml\n")
		cmds.WriteString("rm /etc/init/android.hardware.media.omx@1.0-service.rc\n")
	}
	return runDebugfsChecked(ctx, vndImg, cmds.String())
}

func (b aospCF515Builder) buildInitrd(cfZip, outInitrd string) error {
	switch b.rel.version {
	case "11":
		bootRaw, err := extractZipEntryBytes(cfZip, "boot.img")
		if err != nil {
			return err
		}
		ramdiskBytes, err := unpackBootV4Ramdisk(bootRaw)
		if err != nil {
			return err
		}
		bootCPIO, err := decompressRamdisk(ramdiskBytes)
		if err != nil {
			return err
		}
		oldPdef, err := readCPIONewcFile(bootCPIO, "prop.default")
		if err != nil {
			return fmt.Errorf("reading prop.default from boot.img: %w", err)
		}
		kvs := []string{
			"ro.secure=0",
			"ro.debuggable=1",
			"ro.adb.secure=0",
			"persist.adb.tcp.port=5555",
			"service.adb.tcp.port=5555",
		}
		if b.rel.arch == "arm64" {
			kvs = append(kvs,
				"ro.zygote=zygote64",
				"ro.bionic.2nd_arch=",
				"ro.bionic.2nd_cpu_variant=",
			)
		}
		newPdef := setPropLines(string(oldPdef), kvs)
		patchCPIO := makeCPIONewc([]cpioEntry{
			{Path: "first_stage_ramdisk/fstab.ext4", Mode: 0o100644, Data: []byte(fstabA11)},
			{Path: "prop.default", Mode: 0o100644, Data: []byte(newPdef)},
		})
		return writeCombinedInitrd(outInitrd, [][]byte{bootCPIO, patchCPIO}, "")

	case "12", "13":
		vbootRaw, err := extractZipEntryBytes(cfZip, "vendor_boot.img")
		if err != nil {
			return err
		}
		vramBytes, err := unpackVendorBootV4Ramdisk(vbootRaw)
		if err != nil {
			return err
		}
		vCPIO, err := decompressRamdisk(vramBytes)
		if err != nil {
			return err
		}
		vCPIO = filterCPIONewc(vCPIO, func(name string) bool {
			return !strings.HasSuffix(name, ".ko")
		})

		bootMember := "boot.img"
		if b.rel.version == "13" {
			bootMember = "init_boot.img"
		}
		bRaw, err := extractZipEntryBytes(cfZip, bootMember)
		if err != nil {
			return err
		}
		bramBytes, err := unpackBootV4Ramdisk(bRaw)
		if err != nil {
			return err
		}
		bCPIO, err := decompressRamdisk(bramBytes)
		if err != nil {
			return err
		}

		var patchEntries []cpioEntry
		var fstabSuffix string
		if b.rel.version == "12" {
			fstabSuffix = "ext4"
			patchEntries = []cpioEntry{
				{Path: "first_stage_ramdisk/fstab.ext4", Mode: 0o100644, Data: []byte(fstabA12)},
				{Path: "fstab.ext4", Mode: 0o100644, Data: []byte(fstabA12)},
			}
		} else {
			fstabSuffix = "cf.ext4.cts"
			patchEntries = []cpioEntry{
				{Path: "first_stage_ramdisk/system/etc/fstab.cf.ext4.cts", Mode: 0o100644, Data: []byte(fstabA13)},
			}
		}
		patchCPIO := makeCPIONewc(patchEntries)

		// Omit androidboot.console from bootconfig so kernel cmdline controls
		// ttyAMA0 (QEMU/KVM/HVF) vs ttyS0 (AWS Graviton Nitro) cleanly.
		bcfg := fmt.Sprintf(
			"androidboot.hardware = cutf_cvm\n"+
				"androidboot.fstab_suffix = %s\n"+
				"androidboot.slot_suffix = _a\n"+
				"androidboot.force_normal_boot = 1\n"+
				"androidboot.selinux = permissive\n"+
				"androidboot.boot_devices = %s\n"+
				"androidboot.hardware.egl = angle\n"+
				"androidboot.hardware.vulkan = pastel\n"+
				"androidboot.hardware.gralloc = minigbm\n"+
				"androidboot.hardware.hwcomposer = ranchu\n"+
				"androidboot.hardware.hwcomposer.mode = client\n"+
				"androidboot.lcd_density = 320\n"+
				"androidboot.opengles.version = 196609\n"+
				"androidboot.cpuvulkan.version = 4198400\n"+
				"androidboot.serialno = CUTTLEFISHAVD01\n",
			fstabSuffix, aospBootDevices(b.rel.arch),
		)
		if b.rel.version == "13" {
			bcfg += "androidboot.hardware.hwcomposer.display_finder_mode = drm\n"
		}
		return writeCombinedInitrd(outInitrd, [][]byte{vCPIO, bCPIO, patchCPIO}, bcfg)
	}
	return fmt.Errorf("unsupported Android 5.15 version %q", b.rel.version)
}

func (b aospCF515Builder) settleAndVerify(ctx context.Context, tc *buildy.TargetContext, work, kernelPath, initrdPath, rawDisk string) error {
	bin, machine, cpu := qemu.BootDefaultsForArch(b.rel.arch)
	if b.rel.arch == "amd64" {
		machine += ",vmport=off"
	} else if !strings.Contains(machine, "gic-version=") {
		machine += ",gic-version=3"
	}
	isTCG := strings.Contains(machine, "accel=tcg")
	sshTimeout := 4 * time.Minute
	bootCompleteSecs := 90
	if isTCG {
		sshTimeout = 10 * time.Minute
		bootCompleteSecs = 300
	}

	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	console := "ttyS0"
	gpuDev := "virtio-vga"
	if b.rel.arch == "arm64" {
		console = "ttyAMA0"
		gpuDev = "virtio-gpu-pci,disable-legacy=on"
	}
	var cmdline string
	if b.rel.version == "11" {
		cmdline = fmt.Sprintf(
			"console=%s,115200 androidboot.console=%s printk.devkmsg=on androidboot.force_normal_boot=1 androidboot.hardware=cutf_cvm androidboot.fstab_suffix=ext4 androidboot.slot_suffix=_a androidboot.selinux=permissive androidboot.boot_devices=%s androidboot.hardware.egl=angle androidboot.hardware.vulkan=pastel androidboot.hardware.gralloc=minigbm androidboot.hardware.hwcomposer=ranchu androidboot.hardware.hwcomposer.mode=client androidboot.lcd_density=320 androidboot.opengles.version=196609 androidboot.cpuvulkan.version=4198400 androidboot.serialno=CUTTLEFISHAVD01 firmware_class.path=/vendor/etc/ init=/init audit=0 panic=-1",
			console, console, aospBootDevices(b.rel.arch),
		)
	} else {
		cmdline = fmt.Sprintf(
			"console=%s,115200 androidboot.console=%s printk.devkmsg=on firmware_class.path=/vendor/etc/ audit=0 panic=-1 loop.max_part=7 init=/init bootconfig",
			console, console,
		)
	}

	serialLog := filepath.Join(work, "settle.log")
	args := []string{
		"-name", "ostopia-aosp" + b.rel.version + "-" + b.rel.arch + "-settle",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "4",
		"-m", "4096",
		"-nodefaults",
		"-no-reboot",
		"-kernel", kernelPath,
		"-initrd", initrdPath,
		"-append", cmdline,
		"-device", gpuDev,
		"-device", "virtio-rng-pci",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=hd0,cache=writeback", rawDisk),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-serial", "file:" + serialLog,
		"-display", "none",
	}

	tc.Logf("booting Android %s (%s) to settle userdata and verify SSH (port %d)...", b.rel.version, b.rel.arch, sshPort)
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting settle VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "android", []ssh.AuthMethod{ssh.Password("admin")}, sshTimeout, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("settle SSH wait: %w", err)
	}

	waitCmd := fmt.Sprintf(
		`i=0; while [ $i -lt %d ]; do [ "$(getprop sys.boot_completed)" = "1" ] && break; sleep 2; i=$((i+2)); done; `+
			`echo "release=$(getprop ro.build.version.release) sdk=$(getprop ro.build.version.sdk) boot_completed=$(getprop sys.boot_completed) bpf=$(getprop bpf.progs_loaded) sf=$(pidof surfaceflinger) ss=$(pidof system_server)"; `+
			`[ "$(getprop sys.boot_completed)" = "1" ]`,
		bootCompleteSecs,
	)
	if err := qemubuild.SSHRun(sc, waitCmd, tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("waiting for Android %s sys.boot_completed=1: %w", b.rel.version, err)
	}
	_ = qemubuild.SSHRun(sc, "sync && reboot -p", tc.Logf)
	sc.Close()
	if err := vm.Wait(2 * time.Minute); err != nil {
		vm.Kill()
	}
	return nil
}

// patchSDK34AudioServiceCompat patches API 34's 64-bit arm64
// android.hardware.audio.service so it runs on Android 11, 12, and 13
// libbinder.so, which lacks ProcessState::isVndservicemanagerEnabled().
func patchSDK34AudioServiceCompat(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	oldInsn := []byte{0x98, 0x05, 0x00, 0x94, 0xe0, 0x02, 0x00, 0x36}
	newInsn := []byte{0x00, 0x00, 0x80, 0x52, 0xe0, 0x02, 0x00, 0x36}
	if !bytes.Contains(data, oldInsn) {
		return fmt.Errorf("expected bl+tbz sequence not found in %s", path)
	}
	data = bytes.Replace(data, oldInsn, newInsn, 1)

	oldSym := []byte("_ZN7android12ProcessState26isVndservicemanagerEnabledEv\x00")
	newSymBase := []byte("_ZN7android12ProcessState4selfEv\x00")
	newSym := make([]byte, len(oldSym))
	copy(newSym, newSymBase)
	if !bytes.Contains(data, oldSym) {
		return fmt.Errorf("expected dynstr symbol %q not found in %s", oldSym, path)
	}
	data = bytes.Replace(data, oldSym, newSym, 1)
	return os.WriteFile(path, data, 0o755)
}

func growAndUnshareExt4(ctx context.Context, img string, extraMiB int) error {
	fi, err := os.Stat(img)
	if err != nil {
		return err
	}
	if err := os.Truncate(img, fi.Size()+int64(extraMiB)<<20); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, sbinTool("resize2fs"), "-f", img).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs %s: %w\n%s", filepath.Base(img), err, out)
	}
	_ = exec.CommandContext(ctx, sbinTool("e2fsck"), "-fy", "-E", "unshare_blocks", img).Run()
	_ = exec.CommandContext(ctx, sbinTool("e2fsck"), "-fy", img).Run()
	return nil
}

func debugfsCat(ctx context.Context, img, path string) (string, error) {
	out, err := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", "cat "+path, img).Output()
	if err != nil {
		return "", fmt.Errorf("debugfs cat %s from %s: %w", path, filepath.Base(img), err)
	}
	return string(out), nil
}

func writeDebugfsAdd(sb *strings.Builder, src, dst string, mode int, lblFile string) {
	fmt.Fprintf(sb, "rm %s\n", dst)
	fmt.Fprintf(sb, "write %s %s\n", src, dst)
	fmt.Fprintf(sb, "sif %s mode 0%o\n", dst, 0o100000|mode)
	fmt.Fprintf(sb, "sif %s uid 0\n", dst)
	fmt.Fprintf(sb, "sif %s gid 0\n", dst)
	fmt.Fprintf(sb, "ea_set -f %s %s security.selinux\n", lblFile, dst)
}

func runDebugfsChecked(ctx context.Context, img, script string) error {
	cmd := exec.CommandContext(ctx, sbinTool("debugfs"), "-w", img)
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("debugfs -w %s: %w\n%s", filepath.Base(img), err, stderr.String())
	}
	for _, ln := range strings.Split(stderr.String(), "\n") {
		for _, bad := range []string{"No space", "EXT2", "Could not", "failed", "Unable"} {
			if strings.Contains(ln, bad) {
				return fmt.Errorf("debugfs error on %s: %s", filepath.Base(img), ln)
			}
		}
	}
	return nil
}
