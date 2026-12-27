// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package android builds an Android (BlissOS) QCOW2 image for QEMU-based CI
// VMs from a BlissOS OTA zip.
//
// It extracts the OTA's system image, kernel, and initrd, edits the system
// image's ext4 filesystem with debugfs (so it needs no root), patches initrd
// to lower block-device read-ahead from BlissOS's 8 MiB kernel default, and
// boots the image once under QEMU so first-boot setup settles on /data before
// converting to qcow2.
//
// The output disk is an ext4 filesystem holding system.img and a settled data/
// directory, which BlissOS's initrd loop-mounts and bind-mounts as /system and
// /data. QEMU boots the kernel and initrd directly.
package android

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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
	// otaName and otaSHA256 pin the BlissOS OTA zip mirrored in S3 (for
	// Buildkite) and GHCR (for public GitHub Actions and local dev) because
	// BlissOS removes old builds from SourceForge.
	otaName   = "BlissOS-v20.2-x86_64_tablet-OFFICIAL-vanilla-DesktopAlpha-20261204.zip"
	otaSHA256 = "f90fca3befb3ef137b5b92c4a0ae08626a45726fae0ed80345c72ebb19f9b784"
	otaOCIRef = "ghcr.io/tailscale/ostopia/upstream-mirrors:blissos-20.2-20261204"

	// sshUser and sshPass are the CI guest's login credentials.
	sshUser = "android"
	sshPass = "admin"

	// systemLabel is the SELinux label of files added to the system image.
	// The trailing NUL matches how Android's build tools write it.
	systemLabel = "u:object_r:system_file:s0\x00"
)

// cisshdRC is the init service that runs cisshd. It starts once /data, its
// home, is mounted. The su domain lets it do anything, as SELinux is
// permissive anyway. mksh's prompt shows $HOSTNAME, which adbd sets for
// adb shells. It also lowers read_ahead_kb on APEX loop devices once apexd
// mounts them, as apexd sets them to 128 KiB.
const cisshdRC = `service cisshd /system/bin/cisshd --listen=:22 --user=` + sshUser + ` --password=` + sshPass + ` --home=/data/local/tmp
    class core
    user root
    group root
    seclabel u:r:su:s0
    setenv HOSTNAME android
    disabled

on post-fs-data
    start cisshd

on property:apexd.status=activated
    exec u:r:su:s0 root root -- /system/bin/sh /system/bin/set-readahead

on property:apexd.status=ready
    exec u:r:su:s0 root root -- /system/bin/sh /system/bin/set-readahead
`

// setReadaheadScript lowers read_ahead_kb on all loop devices (including the
// APEX loop mounts created by apexd) to minimize speculative reads on boot.
const setReadaheadScript = `#!/system/bin/sh
for q in /sys/block/loop*/queue/read_ahead_kb; do
    echo ` + initrdReadAheadKB + ` > "$q" 2>/dev/null || :
done
`

// tabletIDC is the input device configuration for QEMU's usb-wacom-tablet,
// which Android otherwise treats as a touchpad-like pointer. Android finds
// it by the device's name.
const (
	tabletIDCPath = "/system/usr/idc/Wacom_Penpartner_Pen.idc"
	tabletIDC     = "touch.deviceType = touchScreen\ntouch.orientationAware = 1\n"
)

// props holds the build.prop settings to change in each build.prop file.
var props = map[string][]string{
	"/system/build.prop": {
		// Enable root adb over TCP on port 5555 without authorization.
		"ro.debuggable=1",
		"ro.secure=0",
		"ro.force.debuggable=1",
		"persist.sys.usb.config=adb",
		"persist.adb.tcp.port=5555",
		// Run 64-bit-only (no 32-bit zygote_secondary) to avoid loading
		// ~160 MB of 32-bit libraries including a second copy of libLLVM22.so.
		"ro.system.product.cpu.abilist=x86_64",
		"ro.system.product.cpu.abilist32=",
		// Disable ART's 100 MiB MADV_WILLNEED prefetch on odex/vdex/art files.
		"dalvik.vm.madvise.odexfile.size=0",
		"dalvik.vm.madvise.vdexfile.size=0",
		"dalvik.vm.madvise.artfile.size=0",
		// Disable boot animation, SetupWizard, and WebView pinning.
		"debug.sf.nobootanimation=1",
		"ro.setupwizard.mode=DISABLED",
		"pinner.pin_webview_size=0",
	},
	"/system/vendor/build.prop": {
		"ro.vendor.product.cpu.abilist=x86_64",
		"ro.vendor.product.cpu.abilist32=",
		"ro.zygote=zygote64",
	},
	// odm build.prop takes precedence over vendor and system for abilist props.
	"/system/vendor/odm/etc/build.prop": {
		"ro.odm.product.cpu.abilist=x86_64",
		"ro.odm.product.cpu.abilist32=",
	},
	"/system/system_ext/etc/build.prop": {
		"ro.adb.secure=0",
	},
}

// removePaths lists files and directories (children before parents) removed
// from system.img because they are unnecessary in headless QEMU CI guests or
// break second boot.
var removePaths = []struct {
	path  string
	isDir bool
}{
	// QEMU has no Bluetooth hardware, and BlissOS's init.sh disables
	// com.android.bluetooth on first boot. Android 17's BluetoothService then
	// fatally crashes system_server on subsequent boots while FEATURE_BLUETOOTH
	// is still declared.
	{path: "/system/vendor/etc/permissions/android.hardware.bluetooth.xml"},
	{path: "/system/vendor/etc/permissions/android.hardware.bluetooth_le.xml"},
	// The boot animation burns ~40s of software llvmpipe CPU during boot.
	{path: "/system/etc/init/bootanim.rc"},
	{path: "/system/bin/bootanimation"},
	{path: "/system/product/media/bootanimation.zip"},
	// BlissSetupWizard still launches as Home despite SETUPWIZARD=0 and gets
	// pinned by PinnerService.
	{path: "/system/system_ext/priv-app/BlissSetupWizard/oat/x86_64/BlissSetupWizard.odex"},
	{path: "/system/system_ext/priv-app/BlissSetupWizard/oat/x86_64/BlissSetupWizard.vdex"},
	{path: "/system/system_ext/priv-app/BlissSetupWizard/oat/x86_64", isDir: true},
	{path: "/system/system_ext/priv-app/BlissSetupWizard/oat", isDir: true},
	{path: "/system/system_ext/priv-app/BlissSetupWizard/BlissSetupWizard.apk"},
	{path: "/system/system_ext/priv-app/BlissSetupWizard", isDir: true},
}

var spec = image.Spec{OS: "android", Distro: "blissos", Version: "20.2", Arch: "amd64"}

type builder struct{}

// New returns the builder for the Android (BlissOS) CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"android", "blissos"} }
func (builder) Desc() string      { return "Android (BlissOS)" }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "android-image")
	otaPath := filepath.Join(cacheDir, otaName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"mke2fs", "debugfs", "e2fsck"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:         otaPath,
				OCIRef:       otaOCIRef,
				S3MirrorName: otaName,
				SHA256:       otaSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: "kernel",
			InitrdFile: "initrd.img",
		},
		UploadFiles: []string{"disk.qcow2", "kernel", "initrd.img"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, otaPath, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, otaPath string, vd *ostopia.VersionDir) error {
	// The work directory needs ~25 GB, which is more than /tmp may have.
	work, err := os.MkdirTemp(filepath.Dir(vd.Dir), ".android-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	cisshdPath := filepath.Join(work, "cisshd")
	tc.Logf("building linux/amd64 cisshd")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "linux", "amd64", "-s -w"); err != nil {
		return fmt.Errorf("building cisshd: %w", err)
	}

	diskSize := cfg.ExtraOr("disk-size", "16G")
	root := filepath.Join(work, "root")
	if err := os.MkdirAll(filepath.Join(root, "data"), 0o771); err != nil {
		return err
	}
	system := filepath.Join(root, "system.img")
	kernelPath := filepath.Join(vd.Dir, "kernel")
	initrdPath := filepath.Join(vd.Dir, "initrd.img")

	tc.Logf("extracting %s", otaPath)
	p, f, err := openOTAPayload(otaPath)
	if err != nil {
		return err
	}
	defer f.Close()
	for name, dst := range map[string]string{
		"system": system,
		"kernel": kernelPath,
		"initrd": initrdPath,
	} {
		tc.Logf("extracting partition %s", name)
		if err := p.extract(name, dst); err != nil {
			return err
		}
	}

	tc.Logf("patching initrd for low read-ahead")
	if err := patchInitrd(initrdPath); err != nil {
		return err
	}

	tc.Logf("editing system image")
	if err := patchSystem(ctx, work, system, cisshdPath); err != nil {
		return err
	}

	tc.Logf("building %s disk", diskSize)
	raw := filepath.Join(work, "disk.raw")
	if err := tc.Command(ctx, sbinTool("mke2fs"), "-q", "-t", "ext4", "-L", "BLISS", "-E", "root_owner=0:0", "-d", root, raw, diskSize); err != nil {
		return fmt.Errorf("mke2fs: %w", err)
	}
	// mke2fs -d copies the host uid, while Android wants /data owned by system (1000).
	if err := debugfs(ctx, raw, "sif /data uid 1000\nsif /data gid 1000\nsif /data mode 040771\n"); err != nil {
		return err
	}

	tc.Logf("running first-boot settle pass")
	if err := settleImage(ctx, tc, work, raw, kernelPath, initrdPath); err != nil {
		return err
	}

	tc.Logf("converting settled disk to qcow2")
	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-O", "qcow2", "-o", "compression_type=zstd", raw, outDisk); err != nil {
		return fmt.Errorf("qemu-img convert: %w", err)
	}
	if fi, err := os.Stat(outDisk); err == nil {
		tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

// patchSystem edits the system image at img, using dir for scratch files.
func patchSystem(ctx context.Context, dir, img, cisshdPath string) error {
	labelFiles := make(map[string]string)
	labelFile := func(label string) (string, error) {
		if p, ok := labelFiles[label]; ok {
			return p, nil
		}
		p := filepath.Join(dir, fmt.Sprintf("label_%d", len(labelFiles)))
		if err := os.WriteFile(p, []byte(label), 0o644); err != nil {
			return "", err
		}
		labelFiles[label] = p
		return p, nil
	}

	// add returns debugfs commands that write the local file src to dst in
	// img, replacing any existing file with the given ownership, mode, and
	// SELinux label.
	add := func(src, dst string, meta fileMetadata) (string, error) {
		lf, err := labelFile(meta.selinux)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("rm %s\nwrite %s %s\nsif %s mode 0%o\nsif %s uid %d\nsif %s gid %d\nea_set -f %s %s security.selinux\n",
			dst, src, dst, dst, 0o100000|meta.mode, dst, meta.uid, dst, meta.gid, lf, dst), nil
	}
	replaceExisting := func(dst string, content []byte) (string, error) {
		meta, err := fileMeta(ctx, img, dst)
		if err != nil {
			return "", err
		}
		local := filepath.Join(dir, strings.ReplaceAll(strings.Trim(dst, "/"), "/", "_"))
		if err := os.WriteFile(local, content, 0o644); err != nil {
			return "", err
		}
		return add(local, dst, meta)
	}

	var cmds strings.Builder

	for p, kvs := range props {
		old, err := debugfsOutput(ctx, img, "cat "+p)
		if err != nil {
			return err
		}
		c, err := replaceExisting(p, setProps(old, kvs))
		if err != nil {
			return err
		}
		cmds.WriteString(c)
	}

	// Strip FEATURE_BLUETOOTH from handheld_core_hardware.xml as well.
	const handheldPath = "/system/vendor/etc/permissions/handheld_core_hardware.xml"
	handheldOld, err := debugfsOutput(ctx, img, "cat "+handheldPath)
	if err != nil {
		return err
	}
	var handheldLines []string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(handheldOld), "\n"), "\n") {
		if !strings.Contains(line, "android.hardware.bluetooth") {
			handheldLines = append(handheldLines, line)
		}
	}
	c, err := replaceExisting(handheldPath, []byte(strings.Join(handheldLines, "\n")+"\n"))
	if err != nil {
		return err
	}
	cmds.WriteString(c)

	// Disable thermal-daemon (which crashes every 5s in QEMU without thermal
	// sensors, triggering flags_health_check and apexd revert attempts) and
	// set app.setupwizard.disable to 1 in init.bliss_x86_64_tablet.rc.
	const blissRCPath = "/init.bliss_x86_64_tablet.rc"
	blissOld, err := debugfsOutput(ctx, img, "cat "+blissRCPath)
	if err != nil {
		return err
	}
	blissNew := patchBlissInitRC(string(blissOld))
	c, err = replaceExisting(blissRCPath, []byte(blissNew))
	if err != nil {
		return err
	}
	cmds.WriteString(c)

	for _, rm := range removePaths {
		if rm.isDir {
			fmt.Fprintf(&cmds, "rmdir %s\n", rm.path)
		} else {
			fmt.Fprintf(&cmds, "rm %s\n", rm.path)
		}
	}

	rc := filepath.Join(dir, "cisshd.rc")
	idc := filepath.Join(dir, "tablet.idc")
	setRA := filepath.Join(dir, "set-readahead")
	if err := os.WriteFile(rc, []byte(cisshdRC), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(idc, []byte(tabletIDC), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(setRA, []byte(setReadaheadScript), 0o755); err != nil {
		return err
	}
	for _, f := range []struct {
		src, dst string
		mode     os.FileMode
	}{
		{cisshdPath, "/system/bin/cisshd", 0o755},
		{setRA, "/system/bin/set-readahead", 0o755},
		{rc, "/system/etc/init/cisshd.rc", 0o644},
		{idc, tabletIDCPath, 0o644},
	} {
		c, err := add(f.src, f.dst, fileMetadata{mode: f.mode, selinux: systemLabel})
		if err != nil {
			return err
		}
		cmds.WriteString(c)
	}
	if err := debugfs(ctx, img, cmds.String()); err != nil {
		return err
	}

	// debugfs exits 0 even when individual commands fail, so verify the results.
	for _, p := range []string{"/system/bin/cisshd", "/system/bin/set-readahead", "/system/etc/init/cisshd.rc", tabletIDCPath} {
		out, err := debugfsOutput(ctx, img, "ea_get "+p+" security.selinux")
		if err != nil {
			return err
		}
		if !bytes.Contains(out, []byte(strings.TrimSuffix(systemLabel, "\x00"))) {
			return fmt.Errorf("%s missing or unlabeled in system image: %q", p, out)
		}
	}
	for p, kvs := range props {
		out, err := debugfsOutput(ctx, img, "cat "+p)
		if err != nil {
			return err
		}
		for _, kv := range kvs {
			if !bytes.Contains(out, []byte("\n"+kv+"\n")) {
				return fmt.Errorf("%s lacks %s after editing", p, kv)
			}
		}
	}
	hhOut, err := debugfsOutput(ctx, img, "cat "+handheldPath)
	if err != nil {
		return err
	}
	if bytes.Contains(hhOut, []byte("android.hardware.bluetooth")) {
		return fmt.Errorf("%s still contains android.hardware.bluetooth", handheldPath)
	}
	return nil
}

// patchBlissInitRC disables thermal-daemon and sets app.setupwizard.disable=1
// in BlissOS's board init rc file.
func patchBlissInitRC(s string) string {
	s = strings.Replace(s,
		"service thermal-daemon /vendor/bin/thermal-daemon --ignore-cpuid-check \\\n    --config-file /vendor/etc/thermal-daemon/thermal-conf.xml\n    class main",
		"service thermal-daemon /vendor/bin/thermal-daemon --ignore-cpuid-check \\\n    --config-file /vendor/etc/thermal-daemon/thermal-conf.xml\n    class main\n    disabled",
		1,
	)
	s = strings.Replace(s, "setprop app.setupwizard.disable 0", "setprop app.setupwizard.disable 1", 1)
	return s
}

// settleImage boots the newly built raw disk once under QEMU, waits for
// Android's first-boot package scan and artd verification to finish, disables
// NetworkWatchlistService (which otherwise SHA-256 hashes every APK on disk,
// reading ~1.3 GB during boot), and shuts down cleanly so /data is settled.
func settleImage(ctx context.Context, tc *buildy.TargetContext, work, raw, kernel, initrd string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return fmt.Errorf("allocating SSH port: %w", err)
	}
	serialLog := filepath.Join(work, "settle.log")
	cmdline := strings.Join([]string{
		"ROOT=/dev/vda",
		"MESA_LLVMPIPE=1",
		"VULKAN=pastel",
		"SETUPWIZARD=0",
		"console=ttyS0,115200",
		"androidboot.selinux=permissive",
		"audit=0",
		"edd=off",
	}, " ")

	cmd := exec.CommandContext(ctx, qemu.ResolveBin("qemu-system-x86_64"),
		"-name", "android-build-settle",
		"-machine", qemu.Machine+",vmport=off",
		"-cpu", qemu.CPU,
		"-bios", "qboot.rom",
		"-nodefaults",
		"-smp", "4",
		"-m", "4096M",
		"-drive", fmt.Sprintf("file=%s,if=virtio,format=raw,cache=writeback", raw),
		"-display", "none",
		"-serial", "file:"+serialLog,
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-net-pci,netdev=net0",
		"-device", "virtio-vga",
		"-device", "virtio-rng-pci",
		"-device", "qemu-xhci",
		"-device", "usb-wacom-tablet",
		"-device", "usb-kbd",
		"-kernel", kernel,
		"-initrd", initrd,
		"-append", cmdline,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting settle QEMU: %w", err)
	}

	waitDone := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(waitDone)
	}()
	defer func() {
		select {
		case <-waitDone:
		default:
			_ = cmd.Process.Kill()
			<-waitDone
		}
	}()

	settleCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	sc, err := dialSettleSSH(settleCtx, addr, waitDone, &waitErr)
	if err != nil {
		return fmt.Errorf("connecting to settle VM over SSH: %w (stderr: %s)", err, stderr.String())
	}
	defer sc.Close()

	tc.Logf("settle VM SSH connected; waiting for sys.boot_completed")
	if err := waitGuestProp(settleCtx, sc, "sys.boot_completed", "1"); err != nil {
		return fmt.Errorf("waiting for sys.boot_completed: %w", err)
	}

	tc.Logf("settle VM booted; waiting for artd and saving settings")
	const settleScript = `
set -e
for i in $(seq 1 60); do
    [ -z "$(pidof artd)" ] && break
    sleep 1
done
settings put global network_watchlist_enabled 0
settings put global network_watchlist_last_report_time 4102444800000
settings put global device_provisioned 1
settings put secure user_setup_complete 1
for i in $(seq 1 30); do
    grep -aq network_watchlist_enabled /data/system/users/0/settings_global.xml 2>/dev/null && break
    sleep 0.5
done
grep -aq network_watchlist_enabled /data/system/users/0/settings_global.xml
sync
`
	if out, err := sshRun(sc, settleScript); err != nil {
		return fmt.Errorf("running settle script: %w\n%s", err, out)
	}

	tc.Logf("shutting down settle VM cleanly")
	// Start shutdown without blocking on CombinedOutput because once QEMU
	// powers off, waitDone closes before the host TCP stack necessarily notices
	// the peer is gone.
	shutdownSess, err := sc.NewSession()
	if err != nil {
		return fmt.Errorf("starting shutdown session: %w", err)
	}
	if err := shutdownSess.Start("svc power shutdown"); err != nil {
		shutdownSess.Close()
		return fmt.Errorf("starting shutdown: %w", err)
	}

	select {
	case <-waitDone:
		shutdownSess.Close()
		sc.Close()
		if waitErr != nil {
			return fmt.Errorf("settle QEMU exited with error: %w (stderr: %s)", waitErr, stderr.String())
		}
	case <-time.After(60 * time.Second):
		shutdownSess.Close()
		sc.Close()
		_ = cmd.Process.Kill()
		<-waitDone
		return errors.New("settle QEMU did not power off within 60s")
	}

	// Verify the outer ext4 filesystem is clean after shutdown. e2fsck exits
	// 0 when clean and 1 when errors were corrected.
	e2 := exec.CommandContext(ctx, sbinTool("e2fsck"), "-p", raw)
	if out, err := e2.CombinedOutput(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() > 1 {
			return fmt.Errorf("e2fsck -p %s: %w\n%s", raw, err, out)
		}
	}
	return nil
}

func dialSettleSSH(ctx context.Context, addr string, qemuDone <-chan struct{}, qemuErr *error) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{
		User:            sshUser,
		Auth:            []ssh.AuthMethod{ssh.Password(sshPass)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	for {
		sc, err := ssh.Dial("tcp", addr, cfg)
		if err == nil {
			return sc, nil
		}
		select {
		case <-qemuDone:
			return nil, fmt.Errorf("QEMU exited before SSH was ready: %v", *qemuErr)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func waitGuestProp(ctx context.Context, sc *ssh.Client, prop, want string) error {
	for {
		out, err := sshRun(sc, "getprop "+prop)
		if err == nil && strings.TrimSpace(string(out)) == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func sshRun(sc *ssh.Client, cmd string) ([]byte, error) {
	s, err := sc.NewSession()
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.CombinedOutput(cmd)
}

// setProps returns the build.prop file old with each "key=value" in kvs set,
// replacing any existing setting of key.
func setProps(old []byte, kvs []string) []byte {
	lines := strings.Split(strings.TrimSuffix(string(old), "\n"), "\n")
	for _, kv := range kvs {
		key, _, _ := strings.Cut(kv, "=")
		found := false
		for i, line := range lines {
			if strings.HasPrefix(line, key+"=") {
				lines[i] = kv
				found = true
			}
		}
		if !found {
			lines = append(lines, kv)
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

type fileMetadata struct {
	mode    os.FileMode
	uid     int
	gid     int
	selinux string
}

var (
	modeRE    = regexp.MustCompile(`Mode:\s+0?([0-7]+)`)
	uidRE     = regexp.MustCompile(`User:\s+(\d+)`)
	gidRE     = regexp.MustCompile(`Group:\s+(\d+)`)
	selinuxRE = regexp.MustCompile(`security\.selinux\s+\(\d+\)\s+=\s+"([^"]+)"`)
)

// fileMeta returns the permission bits, uid, gid, and SELinux label of path in
// the ext4 image img.
func fileMeta(ctx context.Context, img, p string) (fileMetadata, error) {
	statOut, err := debugfsOutput(ctx, img, "stat "+p)
	if err != nil {
		return fileMetadata{}, err
	}
	m := modeRE.FindSubmatch(statOut)
	if m == nil {
		return fileMetadata{}, fmt.Errorf("no mode for %s in debugfs stat output %q", p, statOut)
	}
	var mode os.FileMode
	_, _ = fmt.Sscanf(string(m[1]), "%o", &mode)
	var uid, gid int
	if u := uidRE.FindSubmatch(statOut); u != nil {
		uid, _ = strconv.Atoi(string(u[1]))
	}
	if g := gidRE.FindSubmatch(statOut); g != nil {
		gid, _ = strconv.Atoi(string(g[1]))
	}

	eaOut, err := debugfsOutput(ctx, img, "ea_get "+p+" security.selinux")
	if err != nil {
		return fileMetadata{}, err
	}
	label := systemLabel
	if sm := selinuxRE.FindSubmatch(eaOut); sm != nil {
		// debugfs formats the trailing NUL as literal "\000".
		label = strings.TrimSuffix(string(sm[1]), `\000`) + "\x00"
	}
	return fileMetadata{
		mode:    mode & 0o7777,
		uid:     uid,
		gid:     gid,
		selinux: label,
	}, nil
}

// debugfs runs the debugfs commands cmds on the ext4 image img, writably.
func debugfs(ctx context.Context, img, cmds string) error {
	cmd := exec.CommandContext(ctx, sbinTool("debugfs"), "-w", "-f", "-", img)
	cmd.Stdin = strings.NewReader(cmds)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("debugfs: %w\n%s", err, out)
	}
	return nil
}

// debugfsOutput runs the read-only debugfs command c on img and returns its
// output.
func debugfsOutput(ctx context.Context, img, c string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, sbinTool("debugfs"), "-R", c, img)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("debugfs -R %q: %w\n%s", c, err, stderr.Bytes())
	}
	return out, nil
}

// sbinTool returns the path of the system tool name, such as debugfs, which
// may be in /usr/sbin or /sbin even if they are not in $PATH, as on Amazon
// Linux build agents. If it is not found, it returns name for exec to report.
func sbinTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/usr/sbin", "/sbin"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}
