// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package reactos builds ReactOS 0.4.17 (i386 and amd64) QCOW2 images with
// UEFI boot, pure modern VirtIO 1.0 storage/networking, MSI-X interrupts, and
// cisshd.exe (built from guests/reactos/cisshd with portago) so both arches
// run natively on QEMU OVMF, thv-kvm (headless and GUI), and AWS Nitro
// Sandboxes. The 386 image uses uefi64to32.c (BOOTX64.EFI) to chainload
// 32-bit ReactOS uefildr.efi (BOOTIA32.EFI) from 64-bit UEFI firmware.
package reactos

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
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

//go:embed uefi64to32/uefi64to32.c
var uefi64To32C string

const (
	reactosVersion     = "0.4.17"
	i386ISO7zName      = "reactos-bootcd-0.4.17-dev-1553-g1fb3aca-x86-msvc-win-dbg.7z"
	i386ISOName        = "reactos-bootcd-0.4.17-dev-1553-g1fb3aca-x86-msvc-win-dbg.iso"
	i386ISO7zURL       = "https://iso.reactos.org/bootcd/" + i386ISO7zName
	i386ISO7zSHA256    = "d3e11b25189241e5de0d0c56c32743df82f5b2ab6093c6d35f8868e930ad938d"
	// i386CISSHDRef is the prebuilt windows/386 cisshd.exe cross-compiled with
	// portago (https://github.com/go4org/portago) and mirrored to ghcr.io.
	i386CISSHDRef      = "ghcr.io/tailscale/ostopia/upstream-mirrors:reactos-cisshd-386-v1"
	i386CISSHDSHA256   = "1a348605e191d63905f3f9bf8ab5c23af3e95cb5f7196e032143bbfba65411fe"
	guestUser          = "Administrator"
	guestPassword      = "admin"
	unattendFreeldr    = "[FREELOADER]\r\nDefaultOS=Setup_Debug\r\nTimeOut=0\r\n\r\n[Display]\r\nTitleText=ReactOS Boot Media\r\nMinimalUI=Yes\r\n\r\n[Operating Systems]\r\nSetup_Debug=\"Setup (Debug)\"\r\n\r\n[Setup_Debug]\r\nBootType=ReactOSSetup\r\nOptions=/DEBUG /DEBUGPORT=COM1 /BAUDRATE=115200 /NOGUIBOOT /SIFOPTIONSOVERRIDE\r\n"
	installedFreeldr   = "[FREELOADER]\r\nTimeOut=0\r\nDefaultOS=ReactOS\r\n\r\n[Display]\r\nTitleText=ReactOS Boot Manager\r\nMinimalUI=Yes\r\n\r\n[Operating Systems]\r\nReactOS=\"ReactOS\"\r\nReactOS_Debug=\"ReactOS (Debug)\"\r\n\r\n[ReactOS]\r\nBootType=Windows2003\r\nSystemPath=multi(0)disk(0)rdisk(0)partition(1)\\ReactOS\r\nOptions=/FASTDETECT\r\n\r\n[ReactOS_Debug]\r\nBootType=Windows2003\r\nSystemPath=multi(0)disk(0)rdisk(0)partition(1)\\ReactOS\r\nOptions=/DEBUG /DEBUGPORT=COM1 /BAUDRATE=115200 /SOS\r\n"
	installedFreeldr32 = "[FREELOADER]\r\nTimeOut=0\r\nDefaultOS=ReactOS\r\n\r\n[Display]\r\nTitleText=ReactOS Boot Manager\r\nMinimalUI=Yes\r\n\r\n[Operating Systems]\r\nReactOS=\"ReactOS\"\r\nReactOS_Debug=\"ReactOS (Debug)\"\r\n\r\n[ReactOS]\r\nBootType=Windows2003\r\nSystemPath=multi(0)disk(0)rdisk(0)partition(1)\\ReactOS\r\nOptions=/FASTDETECT /NOGUIBOOT /HAL=halaacpi.dll /KERNEL=ntoskrnl.exe\r\n\r\n[ReactOS_Debug]\r\nBootType=Windows2003\r\nSystemPath=multi(0)disk(0)rdisk(0)partition(1)\\ReactOS\r\nOptions=/DEBUG /DEBUGPORT=COM1 /BAUDRATE=115200 /SOS /NOGUIBOOT /HAL=halaacpi.dll /KERNEL=ntoskrnl.exe\r\n"
)

var spec = image.Spec{OS: "reactos", Version: reactosVersion, Arch: "386"}

type builder struct{}

// New returns the builder for the ReactOS 0.4.17 (386) UEFI/VirtIO 1.0 image.
// It uses a 64-to-32 UEFI chainloader so it runs on QEMU OVMF, thv-kvm, and
// AWS Nitro Sandboxes.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec { return spec }
func (builder) Aliases() []string {
	return []string{"reactos", "reactos-386"}
}
func (builder) Desc() string {
	return "ReactOS " + reactosVersion + " 386 (64->32 UEFI + VirtIO 1.0)"
}

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "reactos-image", reactosVersion+"-386")
	iso7zPath := filepath.Join(cacheDir, i386ISO7zName)
	virtioISOPath := cfg.ExtraOr("virtio-iso", filepath.Join(cfg.CacheRoot, "windows-iso", "virtio-win.iso"))

	downloads := []ostopia.DownloadSpec{
		{
			Dest:   iso7zPath,
			URL:    i386ISO7zURL,
			SHA256: i386ISO7zSHA256,
		},
		{
			Dest: virtioISOPath,
			URL:  virtioWinISOURL,
		},
	}
	prebuiltCISSHD := ""
	if cfg.ExtraOr("portago", "") == "" && cfg.ExtraOr("cisshd", "") == "" {
		prebuiltCISSHD = filepath.Join(cacheDir, "reactos-cisshd-386-v1.exe")
		downloads = append(downloads, ostopia.DownloadSpec{
			Dest:   prebuiltCISSHD,
			OCIRef: i386CISSHDRef,
			SHA256: i386CISSHDSHA256,
		})
	}

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"xorriso", "7z", "mcopy", "mmd", "sfdisk", "docker"},
		Downloads:    downloads,
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildReactOS386(ctx, tc, cfg, cacheDir, iso7zPath, virtioISOPath, prebuiltCISSHD, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildReactOS386(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, cacheDir, iso7zPath, virtioISOPath, prebuiltCISSHD, outQCOW2 string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return fmt.Errorf("OVMF firmware not found (install ovmf)")
	}

	tmpDir, err := os.MkdirTemp("", "reactos-386-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "4G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	// Extract the x86 BootCD ISO from the 7z archive.
	isoDir := filepath.Join(tmpDir, "iso")
	if err := os.MkdirAll(isoDir, 0o755); err != nil {
		return err
	}
	tc.Logf("extracting %s...", i386ISOName)
	if err := tc.Command(ctx, "7z", "e", "-y", "-o"+isoDir, iso7zPath, i386ISOName); err != nil {
		return fmt.Errorf("extracting %s: %w", i386ISOName, err)
	}
	baseISO := filepath.Join(isoDir, i386ISOName)

	// Extract 32-bit viostor.sys (Windows Server 2008 x86) from virtio-win.iso.
	viostorDir := filepath.Join(tmpDir, "viostor")
	if err := os.MkdirAll(viostorDir, 0o755); err != nil {
		return err
	}
	tc.Logf("extracting 32-bit viostor.sys from virtio-win.iso...")
	if err := tc.Command(ctx, "7z", "e", "-y", "-o"+viostorDir, virtioISOPath, "viostor/2k8/x86/viostor.sys"); err != nil {
		return fmt.Errorf("extracting viostor.sys: %w", err)
	}
	viostorPath := filepath.Join(viostorDir, "viostor.sys")

	// Extract stock MSVC lfbbvid.dll from the BootCD ISO for UEFI GOP bootvid.
	if err := tc.Command(ctx, "7z", "e", "-y", "-o"+viostorDir, baseISO, "i386/system32/lfbbvid.dll"); err != nil {
		return fmt.Errorf("extracting lfbbvid.dll: %w", err)
	}
	lfbbvidPath := filepath.Join(viostorDir, "lfbbvid.dll")

	// Build patched ReactOS i386 binaries + 64->32 BOOTX64.EFI chainloader (or reuse cache).
	patchSum := sha256.Sum256([]byte(nitroAMD64Patch + "\x00" + uefi64To32C))
	patchedDir := cfg.ExtraOr("patched-dir", filepath.Join(cacheDir, fmt.Sprintf("patched-%s-%x", reactosGitCommit[:12], patchSum[:4])))
	if err := ensurePatchedReactOS386(ctx, tc, patchedDir); err != nil {
		return fmt.Errorf("building patched ReactOS 386 binaries: %w", err)
	}

	// Use the mirrored prebuilt cisshd.exe unless --extra=cisshd or
	// --extra=portago overrides it.
	cisshdPath := cfg.ExtraOr("cisshd", prebuiltCISSHD)
	if cisshdPath == "" {
		cisshdPath = filepath.Join(tmpDir, "cisshd.exe")
		if err := buildReactOSCISSHD(ctx, tc, cfg, "386", cisshdPath); err != nil {
			return fmt.Errorf("building cisshd.exe: %w", err)
		}
	} else if _, err := os.Stat(cisshdPath); err != nil {
		return fmt.Errorf("cisshd.exe not found at %s: %w", cisshdPath, err)
	}

	// Remaster the BootCD ISO with unattended setup, our non-blocking kdcom.dll,
	// and our patched registry.inf (CriticalDeviceDatabase + MSISupported for
	// viostor and netkvm).
	freeldrPath := filepath.Join(tmpDir, "freeldr.ini")
	if err := os.WriteFile(freeldrPath, []byte(unattendFreeldr), 0o644); err != nil {
		return err
	}
	unattendPath := filepath.Join(tmpDir, "unattend.inf")
	if err := os.WriteFile(unattendPath, []byte(strings.ReplaceAll(unattendTemplate, "\n", "\r\n")), 0o644); err != nil {
		return err
	}
	unattendISO := filepath.Join(tmpDir, "unattend.iso")
	tc.Logf("remastering unattended ReactOS 386 ISO...")
	if err := tc.Command(ctx, "xorriso",
		"-indev", baseISO,
		"-outdev", unattendISO,
		"-boot_image", "any", "replay",
		"-update", freeldrPath, "/freeldr.ini",
		"-update", unattendPath, "/i386/unattend.inf",
		"-update", filepath.Join(patchedDir, "registry.inf"), "/i386/registry.inf",
		"-update", filepath.Join(patchedDir, "kdcom.dll"), "/i386/system32/kdcom.dll",
		"-update", filepath.Join(patchedDir, "i8042prt.sys"), "/i386/system32/drivers/i8042prt.sys",
		"-update", filepath.Join(patchedDir, "i8042prt.sys"), "/reactos/system32/drivers/i8042prt.sys",
	); err != nil {
		return fmt.Errorf("remastering unattended ISO: %w", err)
	}

	rawDisk := filepath.Join(tmpDir, "disk.raw")
	tc.Logf("creating %s raw disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "raw", rawDisk, diskSize); err != nil {
		return err
	}

	bin, machine, cpu := qemu.BootDefaultsForArch("amd64")
	s1Timeout := 5 * time.Minute
	s2Timeout := 5 * time.Minute
	s3SSHTimeout := 3 * time.Minute
	if cfg.ExtraOr("tcg", "") == "1" || strings.Contains(machine, "accel=tcg") {
		machine = "type=pc,accel=tcg"
		cpu = "qemu64"
		cpus = "1"
		s1Timeout = 10 * time.Minute
		s2Timeout = 10 * time.Minute
		s3SSHTimeout = 5 * time.Minute
	} else if strings.Contains(machine, "accel=kvm") {
		// Avoid Intel-only Skylake-Server-v3 so KVM works on both Intel and
		// AMD hosts (including GitHub Actions runners).
		cpu = "host"
	}

	// Stage 1 runs stock text-mode unattended setup under SeaBIOS+IDE to format
	// FAT32, populate ReactOS i386 files, and build the initial SYSTEM hive.
	tc.Logf("Stage 1: running unattended text-mode ReactOS 386 setup...")
	s1Log := filepath.Join(tmpDir, "stage1.log")
	s1Args := []string{
		"-name", "reactos-386-stage1",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", "1024",
		"-nodefaults",
		"-no-reboot",
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=0,media=disk,cache=writeback", rawDisk),
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=2,media=cdrom,readonly=on", unattendISO),
		"-boot", "once=d",
		"-serial", "file:" + s1Log,
		"-display", "none",
	}
	if err := runBoundedQEMU(ctx, bin, s1Args, s1Log, s1Timeout, tc); err != nil {
		return fmt.Errorf("Stage 1 setup: %w", err)
	}

	// Inject 64->32 BOOTX64.EFI, 32-bit BOOTIA32.EFI, patched i386 kernel/HAL/
	// drivers, 32-bit viostor.sys, realtime shim DLL, cisshd.exe, and Stage 2 scripts.
	partOffset, err := firstPartitionByteOffset(ctx, rawDisk)
	if err != nil {
		return fmt.Errorf("finding FAT32 partition offset: %w", err)
	}
	mImg := fmt.Sprintf("%s@@%d", rawDisk, partOffset)

	stage2CmdPath := filepath.Join(tmpDir, "stage2-late.cmd")
	stage2Cmd := strings.ReplaceAll("copy /Y C:\\ReactOS\\netkvm-msix.sys C:\\ReactOS\\system32\\drivers\\netkvm.sys\n"+stage2LateTemplate, "\n", "\r\n")
	if err := os.WriteFile(stage2CmdPath, []byte(stage2Cmd), 0o644); err != nil {
		return err
	}
	instFreeldrPath := filepath.Join(tmpDir, "installed-freeldr.ini")
	if err := os.WriteFile(instFreeldrPath, []byte(installedFreeldr32), 0o644); err != nil {
		return err
	}

	tc.Logf("injecting 64->32 UEFI chainloader, VirtIO 1.0/MSI-X binaries, and cisshd.exe...")
	_ = exec.CommandContext(ctx, "mmd", "-i", mImg, "::/EFI", "::/EFI/BOOT").Run()
	copies := [][2]string{
		{filepath.Join(patchedDir, "bootx64.efi"), "::/EFI/BOOT/BOOTX64.EFI"},
		{filepath.Join(patchedDir, "uefildr.efi"), "::/EFI/BOOT/BOOTIA32.EFI"},
		{filepath.Join(patchedDir, "ntoskrnl.exe"), "::/ReactOS/system32/ntoskrnl.exe"},
		{filepath.Join(patchedDir, "ntoskrnl.exe"), "::/ReactOS/system32/ntkrnlmp.exe"},
		{filepath.Join(patchedDir, "halaacpi.dll"), "::/ReactOS/system32/hal.dll"},
		{filepath.Join(patchedDir, "halaacpi.dll"), "::/ReactOS/system32/halaacpi.dll"},
		{filepath.Join(patchedDir, "halaacpi.dll"), "::/ReactOS/system32/halmacpi.dll"},
		{filepath.Join(patchedDir, "kdcom.dll"), "::/ReactOS/system32/kdcom.dll"},
		{lfbbvidPath, "::/ReactOS/system32/lfbbvid.dll"},
		{filepath.Join(patchedDir, "storport.sys"), "::/ReactOS/system32/drivers/storport.sys"},
		{viostorPath, "::/ReactOS/system32/drivers/viostor.sys"},
		{filepath.Join(patchedDir, "ndis.sys"), "::/ReactOS/system32/drivers/ndis.sys"},
		{filepath.Join(patchedDir, "netkvm.sys"), "::/ReactOS/system32/drivers/netkvm.sys"},
		{filepath.Join(patchedDir, "netkvm.sys"), "::/ReactOS/netkvm-msix.sys"},
		{filepath.Join(patchedDir, "vgapnp.sys"), "::/ReactOS/system32/drivers/vgapnp.sys"},
		{filepath.Join(patchedDir, "i8042prt.sys"), "::/ReactOS/system32/drivers/i8042prt.sys"},
		{filepath.Join(patchedDir, "api-ms-win-core-realtime-l1-1-1.dll"), "::/ReactOS/system32/api-ms-win-core-realtime-l1-1-1.dll"},
		{cisshdPath, "::/ReactOS/system32/cisshd.exe"},
		{stage2CmdPath, "::/ReactOS/stage2-late.cmd"},
		{instFreeldrPath, "::/ReactOS/freeldr-final.ini"},
		{instFreeldrPath, "::/freeldr.ini"},
	}
	for _, pair := range copies {
		if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, pair[0], pair[1]); err != nil {
			return fmt.Errorf("mcopy %s -> %s: %w", pair[0], pair[1], err)
		}
	}

	// Stage 2 boots under 64-bit OVMF UEFI (chainloading 32-bit uefildr.efi)
	// with pure modern VirtIO 1.0 storage and networking, completes GUI syssetup,
	// runs stage2-late.cmd, and reboots cleanly (-no-reboot).
	tc.Logf("Stage 2: running unattended GUI setup on 64->32 UEFI + VirtIO 1.0...")
	s2Log := filepath.Join(tmpDir, "stage2.log")
	s2Args := []string{
		"-name", "reactos-386-stage2",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=hd0,cache=writeback", rawDisk),
		"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on,bootindex=1",
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", "user,id=net0",
		"-device", "piix3-usb-uhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-serial", "file:" + s2Log,
		"-display", "none",
	}
	if err := runBoundedQEMU(ctx, bin, s2Args, s2Log, s2Timeout, tc); err != nil {
		return fmt.Errorf("Stage 2 setup: %w", err)
	}

	// Stage 3 verifies live SSH over 64->32 UEFI + pure VirtIO 1.0 and shuts down cleanly.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("Stage 3: verifying live SSH on 64->32 UEFI + VirtIO 1.0 (port %d)...", sshPort)
	s3Log := filepath.Join(tmpDir, "stage3.log")
	s3Args := []string{
		"-name", "reactos-386-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=hd0,cache=writeback", rawDisk),
		"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on,bootindex=1",
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "piix3-usb-uhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-serial", "file:" + s3Log,
		"-display", "none",
	}
	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, bin, s3Args, s3Log, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting Stage 3 verify VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, s3SSHTimeout, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("Stage 3 SSH verify: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))
	for _, cmd := range []string{"ver", "ipconfig"} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	tc.Logf("shutting down ReactOS 386 VM...")
	_ = qemubuild.SSHRun(sc, "shutdown /r /t 0", tc.Logf)
	sc.Close()
	if err := vm.Wait(30 * time.Second); err != nil {
		tc.Logf("ReactOS QEMU did not exit cleanly (%v); killing...", err)
		vm.Kill()
		_ = vm.Wait(10 * time.Second)
	}

	tc.Logf("converting raw disk to compacted QCOW2 -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", rawDisk, outQCOW2); err != nil {
		return fmt.Errorf("converting disk to qcow2: %w", err)
	}
	if fi, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func buildReactOSCISSHD(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, goarch, outPath string) error {
	portagoBin := cfg.ExtraOr("portago", filepath.Join(os.Getenv("HOME"), "src", "github.com", "go4org", "portago", "bin", "go"))
	if _, err := os.Stat(portagoBin); err != nil {
		return fmt.Errorf("portago toolchain not found at %s (pass --extra=portago=... or --extra=cisshd=...)", portagoBin)
	}
	tc.Logf("cross-compiling cisshd.exe (windows/%s) with %s...", goarch, portagoBin)
	cmd := exec.CommandContext(ctx, portagoBin, "build", "-buildmode=exe", "-trimpath", "-ldflags=-s -w", "-o", outPath, "./guests/reactos/cisshd")
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GOROOT=") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "GOOS=windows", "GOARCH="+goarch, "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("portago build cisshd: %w\n%s", err, out)
	}
	return nil
}

func ensurePatchedReactOS386(ctx context.Context, tc *buildy.TargetContext, patchedDir string) error {
	needed := []string{
		"bootx64.efi",
		"uefildr.efi",
		"ntoskrnl.exe",
		"halaacpi.dll",
		"kdcom.dll",
		"storport.sys",
		"ndis.sys",
		"netkvm.sys",
		"vgapnp.sys",
		"i8042prt.sys",
		"registry.inf",
		"api-ms-win-core-realtime-l1-1-1.dll",
	}
	allPresent := true
	for _, f := range needed {
		if _, err := os.Stat(filepath.Join(patchedDir, f)); err != nil {
			allPresent = false
			break
		}
	}
	if allPresent {
		tc.Logf("reusing cached patched ReactOS 386 binaries in %s", patchedDir)
		return nil
	}

	if err := os.MkdirAll(patchedDir, 0o755); err != nil {
		return err
	}
	workDir, err := os.MkdirTemp("", "reactos-386-src-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	dockerfile := `FROM debian:trixie
RUN apt-get update && apt-get install -y --no-install-recommends \
    cmake ninja-build gcc g++ \
    gcc-mingw-w64-x86-64 g++-mingw-w64-x86-64 binutils-mingw-w64-x86-64 \
    gcc-mingw-w64-i686 g++-mingw-w64-i686 binutils-mingw-w64-i686 \
    flex bison pkg-config libgmp-dev git ca-certificates \
    && rm -rf /var/lib/apt/lists/*
`
	if err := os.WriteFile(filepath.Join(workDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	tc.Logf("building ReactOS dual-arch mingw-w64 Docker build image...")
	if err := tc.Command(ctx, "docker", "build", "-q", "-t", "ostopia-reactos-build", workDir); err != nil {
		return err
	}

	srcDir := filepath.Join(workDir, "src")
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(workDir, "nitro.patch"), []byte(nitroAMD64Patch), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(workDir, "uefi64to32.c"), []byte(uefi64To32C), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(workDir, "realtime_shim.c"), []byte(realtimeShimC), 0o644); err != nil {
		return err
	}

	tc.Logf("cloning ReactOS %s, applying nitro-amd64.patch, and cross-compiling i386 targets + 64->32 BOOTX64.EFI...", reactosGitCommit[:12])
	buildScript := fmt.Sprintf(`set -e
git init -q /src
git -C /src remote add origin %s
git -C /src fetch -q --depth 1 origin %s
git -C /src checkout -q FETCH_HEAD
git -C /src apply /work/nitro.patch
cd /out
cmake -G Ninja /src \
  -DARCH=i386 \
  -DCMAKE_TOOLCHAIN_FILE=/src/toolchain-gcc.cmake \
  -DCMAKE_C_FLAGS="-Wno-incompatible-pointer-types"
ninja -j$(nproc) uefildr ntoskrnl halaacpi kdcom storport ndis netkvm vgapnp i8042prt boot/bootdata/SETUPREG.HIV
x86_64-w64-mingw32-gcc -O2 -ffreestanding -fno-stack-protector -mno-red-zone -mno-sse -mabi=ms -nostdlib \
  -Wl,--subsystem,10 -Wl,-e,efi_main \
  -Wl,--section-alignment,0x1000 -Wl,--file-alignment,0x200 \
  -Wl,--disable-dynamicbase -Wl,--disable-high-entropy-va -Wl,--disable-nxcompat \
  /work/uefi64to32.c -o /out/bootx64.efi
i686-w64-mingw32-gcc -O2 -shared -nostdlib /work/realtime_shim.c -o /out/api-ms-win-core-realtime-l1-1-1.dll -Wl,--entry=0 -Wl,--kill-at
for f in ntoskrnl/ntoskrnl.exe hal/halx86/halaacpi.dll drivers/base/kdrosdbg/kdcom.dll \
         drivers/storage/port/storport/storport.sys drivers/network/ndis/ndis.sys \
         drivers/network/dd/netkvm/netkvm.sys win32ss/drivers/miniport/vbe/vgapnp.sys \
         drivers/input/i8042prt/i8042prt.sys; do
  i686-w64-mingw32-strip --strip-debug "/out/$f"
done
`, reactosGitRepo, reactosGitCommit)

	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", workDir+":/work",
		"-v", srcDir+":/src",
		"-v", outDir+":/out",
		"ostopia-reactos-build", "bash", "-c", buildScript); err != nil {
		return err
	}

	artifacts := map[string]string{
		"uefildr.efi":                        filepath.Join(outDir, "boot", "freeldr", "freeldr", "uefildr.efi"),
		"ntoskrnl.exe":                       filepath.Join(outDir, "ntoskrnl", "ntoskrnl.exe"),
		"halaacpi.dll":                       filepath.Join(outDir, "hal", "halx86", "halaacpi.dll"),
		"kdcom.dll":                          filepath.Join(outDir, "drivers", "base", "kdrosdbg", "kdcom.dll"),
		"storport.sys":                       filepath.Join(outDir, "drivers", "storage", "port", "storport", "storport.sys"),
		"ndis.sys":                           filepath.Join(outDir, "drivers", "network", "ndis", "ndis.sys"),
		"netkvm.sys":                         filepath.Join(outDir, "drivers", "network", "dd", "netkvm", "netkvm.sys"),
		"vgapnp.sys":                         filepath.Join(outDir, "win32ss", "drivers", "miniport", "vbe", "vgapnp.sys"),
		"i8042prt.sys":                       filepath.Join(outDir, "drivers", "input", "i8042prt", "i8042prt.sys"),
		"registry.inf":                       filepath.Join(outDir, "boot", "bootdata", "registry.inf"),
		"api-ms-win-core-realtime-l1-1-1.dll": filepath.Join(outDir, "api-ms-win-core-realtime-l1-1-1.dll"),
	}
	for dstName, srcPath := range artifacts {
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(patchedDir, dstName), data, 0o644); err != nil {
			return err
		}
	}
	bootx64Data, err := os.ReadFile(filepath.Join(outDir, "bootx64.efi"))
	if err != nil {
		return err
	}
	if err := clearPEImportDirAndChecksum(bootx64Data); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(patchedDir, "bootx64.efi"), bootx64Data, 0o644)
}

func runBoundedQEMU(ctx context.Context, bin string, args []string, serialLog string, timeout time.Duration, tc *buildy.TargetContext) error {
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	if err := vm.Wait(timeout); err != nil {
		return err
	}
	return nil
}

func firstPartitionByteOffset(ctx context.Context, rawDisk string) (int64, error) {
	out, err := exec.CommandContext(ctx, "sfdisk", "-J", rawDisk).Output()
	if err != nil {
		return 0, fmt.Errorf("sfdisk -J: %w", err)
	}
	var parsed struct {
		PartitionTable struct {
			SectorSize int64 `json:"sectorsize"`
			Partitions []struct {
				Start int64 `json:"start"`
			} `json:"partitions"`
		} `json:"partitiontable"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return 0, fmt.Errorf("parsing sfdisk JSON: %w", err)
	}
	if len(parsed.PartitionTable.Partitions) == 0 {
		return 0, fmt.Errorf("no partitions found in %s", rawDisk)
	}
	secSize := parsed.PartitionTable.SectorSize
	if secSize == 0 {
		secSize = 512
	}
	return parsed.PartitionTable.Partitions[0].Start * secSize, nil
}

const unattendTemplate = `[Unattend]
Signature = "$ReactOS$"
UnattendSetupEnabled = yes
DestinationDiskNumber = 0
DestinationPartitionNumber = 1
InstallationDirectory=ReactOS
BootLoaderLocation=2
FullName="ReactOS"
ComputerName="reactos-ci"
AdminPassword="` + guestPassword + `"
TimeZoneIndex=85
DisableAutoDaylightTimeSet = 1
FormatPartition=1
AutoPartition = 1
FsType = 0
RappsDownload = no
LocaleID = 409
InstallationType = 1

[SetupParams]
UserExecute="cmd.exe /C C:\ReactOS\stage2-late.cmd"

[Display]
BitsPerPel = 32
XResolution = 1280
YResolution = 800
VRefresh = 0

[Shell]
DefaultThemesOff = no
CustomDefaultThemeFile = "%WINDIR%\Resources\Themes\Lautus\lautus.msstyles"
`

const stage2LateTemplate = `reg add "HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon" /v AutoAdminLogon /t REG_SZ /d 1 /f
reg add "HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon" /v DefaultUserName /t REG_SZ /d ` + guestUser + ` /f
reg add "HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon" /v DefaultPassword /t REG_SZ /d ` + guestPassword + ` /f
reg add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Run" /v cisshd /t REG_SZ /d "C:\ReactOS\system32\cisshd.exe --listen=:22 --user=` + guestUser + ` --password=` + guestPassword + `" /f
attrib -r -h -s C:\freeldr.ini
copy /Y C:\ReactOS\freeldr-final.ini C:\freeldr.ini
`
