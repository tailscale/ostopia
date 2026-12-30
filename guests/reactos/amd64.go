// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package reactos

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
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

//go:embed nitro-amd64.patch
var nitroAMD64Patch string

// realtimeShimC is a minimal api-ms-win-core-realtime-l1-1-1.dll shim for
// ReactOS amd64 so Go 1.28+ runtime's QueryInterruptTimePrecise lookup succeeds.
// KUSER_SHARED_DATA sits at fixed address 0x7FFE0000 with InterruptTime at +8.
const realtimeShimC = `#include <windows.h>
__declspec(dllexport) VOID WINAPI QueryInterruptTimePrecise(PULONGLONG out) {
    *out = *(volatile ULONGLONG *)0x7FFE0008ULL;
}
__declspec(dllexport) VOID WINAPI QueryUnbiasedInterruptTimePrecise(PULONGLONG out) {
    *out = *(volatile ULONGLONG *)0x7FFE0008ULL;
}
`

const (
	reactosAMD64Version = "0.4.17"
	amd64ISO7zName      = "reactos-bootcd-0.4.17-dev-1613-g765e898-x64-msvc-win-dbg.7z"
	amd64ISOName        = "reactos-bootcd-0.4.17-dev-1613-g765e898-x64-msvc-win-dbg.iso"
	amd64ISO7zURL       = "https://iso.reactos.org/bootcd/" + amd64ISO7zName
	amd64ISO7zSHA256    = "d0c3ba5b0fa386c66ac0ca555827cbdd53f7e0af68eb4961b348953b926739f0"
	// unattendFreeldrAMD64 omits /DEBUG /DEBUGPORT=COM1 because the stock MSVC
	// x64 BootCD builds ntoskrnl with _WINKD_=1, which blocks on every DPRINT
	// waiting for WinDbg ACKs when COM1 debugging is enabled.
	unattendFreeldrAMD64 = "[FREELOADER]\r\nDefaultOS=Setup\r\nTimeOut=0\r\n\r\n[Display]\r\nTitleText=ReactOS Boot Media\r\nMinimalUI=Yes\r\n\r\n[Operating Systems]\r\nSetup=\"Setup\"\r\n\r\n[Setup]\r\nBootType=ReactOSSetup\r\nOptions=/NOGUIBOOT /SIFOPTIONSOVERRIDE\r\n"
	// amd64CISSHDRef is the prebuilt windows/amd64 cisshd.exe cross-compiled with
	// portago (https://github.com/go4org/portago) and mirrored to ghcr.io.
	amd64CISSHDRef    = "ghcr.io/tailscale/ostopia/upstream-mirrors:reactos-cisshd-amd64-v1"
	amd64CISSHDSHA256 = "65d710b09cbafd93377319eb7fff125c253ec07737477157bdeb461c417d4c1f"
	reactosGitRepo    = "https://github.com/reactos/reactos.git"
	reactosGitCommit  = "1fb3aca8ceebac7731f18e1fc688340bd2a68977"
	virtioWinISOURL   = "https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso"
)

var specAMD64 = image.Spec{OS: "reactos", Version: reactosAMD64Version, Arch: "amd64"}

type builderAMD64 struct{}

// NewAMD64 returns the builder for the ReactOS 0.4.17 (amd64) UEFI/VirtIO 1.0 image.
// It runs natively on QEMU OVMF, thv-kvm (headless and GUI), and AWS Nitro Sandboxes.
func NewAMD64() ostopia.Builder { return builderAMD64{} }

func (builderAMD64) Spec() image.Spec { return specAMD64 }
func (builderAMD64) Aliases() []string {
	return []string{"reactos-amd64", "reactos-" + reactosAMD64Version}
}
func (builderAMD64) Desc() string {
	return "ReactOS " + reactosAMD64Version + " amd64 (UEFI + VirtIO 1.0)"
}

func (builderAMD64) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "reactos-image", reactosAMD64Version+"-amd64")
	iso7zPath := filepath.Join(cacheDir, amd64ISO7zName)
	virtioISOPath := cfg.ExtraOr("virtio-iso", filepath.Join(cfg.CacheRoot, "windows-iso", "virtio-win.iso"))

	downloads := []ostopia.DownloadSpec{
		{
			Dest:   iso7zPath,
			URL:    amd64ISO7zURL,
			SHA256: amd64ISO7zSHA256,
		},
		{
			Dest: virtioISOPath,
			URL:  virtioWinISOURL,
		},
	}
	prebuiltCISSHD := ""
	if cfg.ExtraOr("portago", "") == "" && cfg.ExtraOr("cisshd", "") == "" {
		prebuiltCISSHD = filepath.Join(cacheDir, "reactos-cisshd-amd64-v1.exe")
		downloads = append(downloads, ostopia.DownloadSpec{
			Dest:   prebuiltCISSHD,
			OCIRef: amd64CISSHDRef,
			SHA256: amd64CISSHDSHA256,
		})
	}

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         specAMD64,
		RequiredBins: []string{"xorriso", "7z", "mcopy", "mmd", "sfdisk", "docker"},
		Downloads:    downloads,
		Manifest: ostopia.ManifestSpec{
			Spec:       specAMD64,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildReactOSAMD64(ctx, tc, cfg, cacheDir, iso7zPath, virtioISOPath, prebuiltCISSHD, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildReactOSAMD64(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, cacheDir, iso7zPath, virtioISOPath, prebuiltCISSHD, outQCOW2 string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return fmt.Errorf("OVMF firmware not found (install ovmf)")
	}

	tmpDir, err := os.MkdirTemp("", "reactos-amd64-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "4G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	// Extract the x64 BootCD ISO from the 7z archive.
	isoDir := filepath.Join(tmpDir, "iso")
	if err := os.MkdirAll(isoDir, 0o755); err != nil {
		return err
	}
	tc.Logf("extracting %s...", amd64ISOName)
	if err := tc.Command(ctx, "7z", "e", "-y", "-o"+isoDir, iso7zPath, amd64ISOName); err != nil {
		return fmt.Errorf("extracting %s: %w", amd64ISOName, err)
	}
	baseISO := filepath.Join(isoDir, amd64ISOName)

	// Extract viostor.sys (Windows Server 2008 amd64) from virtio-win.iso.
	viostorDir := filepath.Join(tmpDir, "viostor")
	if err := os.MkdirAll(viostorDir, 0o755); err != nil {
		return err
	}
	tc.Logf("extracting viostor.sys from virtio-win.iso...")
	if err := tc.Command(ctx, "7z", "e", "-y", "-o"+viostorDir, virtioISOPath, "viostor/2k8/amd64/viostor.sys"); err != nil {
		return fmt.Errorf("extracting viostor.sys: %w", err)
	}
	viostorPath := filepath.Join(viostorDir, "viostor.sys")

	// Extract stock MSVC lfbbvid.dll from the BootCD ISO for UEFI GOP bootvid.
	if err := tc.Command(ctx, "7z", "e", "-y", "-o"+viostorDir, baseISO, "amd64/system32/lfbbvid.dll"); err != nil {
		return fmt.Errorf("extracting lfbbvid.dll: %w", err)
	}
	lfbbvidPath := filepath.Join(viostorDir, "lfbbvid.dll")

	// Build patched ReactOS amd64 binaries (or reuse cached prebuilt dir).
	patchSum := sha256.Sum256([]byte(nitroAMD64Patch))
	patchedDir := cfg.ExtraOr("patched-dir", filepath.Join(cacheDir, fmt.Sprintf("patched-%s-%x", reactosGitCommit[:12], patchSum[:4])))
	if err := ensurePatchedReactOSAMD64(ctx, tc, patchedDir); err != nil {
		return fmt.Errorf("building patched ReactOS amd64 binaries: %w", err)
	}

	// Use the mirrored prebuilt cisshd.exe unless --extra=cisshd or
	// --extra=portago overrides it.
	cisshdPath := cfg.ExtraOr("cisshd", prebuiltCISSHD)
	if cisshdPath == "" {
		cisshdPath = filepath.Join(tmpDir, "cisshd.exe")
		if err := buildReactOSAMD64CISSHD(ctx, tc, cfg, cisshdPath); err != nil {
			return fmt.Errorf("building cisshd.exe: %w", err)
		}
	} else if _, err := os.Stat(cisshdPath); err != nil {
		return fmt.Errorf("cisshd.exe not found at %s: %w", cisshdPath, err)
	}

	// Remaster the BootCD ISO with unattended setup and our patched
	// registry.inf (CriticalDeviceDatabase + MSISupported for viostor and
	// netkvm). Keep all stock MSVC Stage 1 binaries (ntoskrnl.exe, hal.dll,
	// kdcom.dll, i8042prt.sys) untouched so they stay 100% ABI-matched; our
	// matched GCC-built kernel, HAL, and drivers are injected together after
	// Stage 1 completes.
	freeldrPath := filepath.Join(tmpDir, "freeldr.ini")
	if err := os.WriteFile(freeldrPath, []byte(unattendFreeldrAMD64), 0o644); err != nil {
		return err
	}
	unattendPath := filepath.Join(tmpDir, "unattend.inf")
	if err := os.WriteFile(unattendPath, []byte(strings.ReplaceAll(unattendTemplate, "\n", "\r\n")), 0o644); err != nil {
		return err
	}
	unattendISO := filepath.Join(tmpDir, "unattend.iso")
	tc.Logf("remastering unattended ReactOS amd64 ISO...")
	if err := tc.Command(ctx, "xorriso",
		"-indev", baseISO,
		"-outdev", unattendISO,
		"-boot_image", "any", "replay",
		"-update", freeldrPath, "/freeldr.ini",
		"-update", unattendPath, "/amd64/unattend.inf",
		"-update", filepath.Join(patchedDir, "registry.inf"), "/amd64/registry.inf",
		"-update", filepath.Join(patchedDir, "i8042prt.sys"), "/amd64/system32/drivers/i8042prt.sys",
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
	s2Timeout := 5 * time.Minute
	s3SSHTimeout := 3 * time.Minute
	if cfg.ExtraOr("tcg", "") == "1" || strings.Contains(machine, "accel=tcg") {
		// Use qemu64 and a single vCPU when running under TCG (such as when
		// OSTOPIA_QEMU_TCG=1 is set on nested-KVM CI runners) with longer
		// timeouts for software emulation.
		machine = "type=pc,accel=tcg"
		cpu = "qemu64"
		cpus = "1"
		s2Timeout = 10 * time.Minute
		s3SSHTimeout = 5 * time.Minute
	} else if strings.Contains(machine, "accel=kvm") {
		// BootDefaultsForArch uses Skylake-Server-v3 (Intel-only); our patched
		// ntoskrnl masks XSTATE to 0x7 so -cpu host works cleanly across KVM hosts.
		cpu = "host"
	}

	// Stage 1 runs stock text-mode unattended setup under SeaBIOS+IDE to format
	// FAT32, populate ReactOS amd64 files, and build the initial SYSTEM hive.
	// Use deterministic TCG (-machine type=pc,accel=tcg -cpu qemu64 -smp 1) so
	// stock ReactOS amd64 textmode setup behaves identically across Intel VMX
	// and AMD SVM KVM hosts (AMD EPYC GitHub Actions runners stalled in Stage 1
	// under KVM).
	tc.Logf("Stage 1: running unattended text-mode ReactOS amd64 setup...")
	s1Log := filepath.Join(tmpDir, "stage1.log")
	s1Args := []string{
		"-name", "reactos-amd64-stage1",
		"-machine", "type=pc,accel=tcg",
		"-cpu", "qemu64",
		"-smp", "1",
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
	if err := runBoundedQEMU(ctx, bin, s1Args, s1Log, 8*time.Minute, tc); err != nil {
		return fmt.Errorf("Stage 1 setup: %w", err)
	}

	// Inject UEFI bootx64.efi, patched kernel/HAL/drivers, viostor.sys,
	// realtime shim DLL, cisshd.exe, and Stage 2 scripts into the FAT32 partition.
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
	// Stage 2 uses ReactOS_Debug (our GCC non-WinDbg kdcom.dll) so serial
	// captures full kernel/syssetup output on failure; stage2-late.cmd copies
	// freeldr-final.ini (without /DEBUG) over C:\freeldr.ini before Stage 3.
	// Include /NOGUIBOOT on the installed entry so ReactOS skips the early
	// InbvRotBarThread UEFI bootvid animation (which deadlocks under TCG timing
	// while still launching the full win32k graphical desktop once booted).
	stage2FreeldrPath := filepath.Join(tmpDir, "stage2-freeldr.ini")
	stage2Freeldr := strings.Replace(installedFreeldr, "DefaultOS=ReactOS\r\n", "DefaultOS=ReactOS_Debug\r\n", 1)
	if err := os.WriteFile(stage2FreeldrPath, []byte(stage2Freeldr), 0o644); err != nil {
		return err
	}
	instFreeldrPath := filepath.Join(tmpDir, "installed-freeldr.ini")
	instFreeldr := strings.Replace(installedFreeldr, "Options=/FASTDETECT\r\n", "Options=/FASTDETECT /NOGUIBOOT\r\n", 1)
	if err := os.WriteFile(instFreeldrPath, []byte(instFreeldr), 0o644); err != nil {
		return err
	}

	tc.Logf("injecting UEFI/VirtIO 1.0/MSI-X binaries and cisshd.exe...")
	_ = exec.CommandContext(ctx, "mmd", "-i", mImg, "::/EFI", "::/EFI/BOOT").Run()
	copies := [][2]string{
		{filepath.Join(patchedDir, "uefildr.efi"), "::/EFI/BOOT/BOOTX64.EFI"},
		{filepath.Join(patchedDir, "ntoskrnl.exe"), "::/ReactOS/system32/ntoskrnl.exe"},
		{filepath.Join(patchedDir, "hal.dll"), "::/ReactOS/system32/hal.dll"},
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
		{stage2FreeldrPath, "::/freeldr.ini"},
	}
	for _, pair := range copies {
		if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, pair[0], pair[1]); err != nil {
			return fmt.Errorf("mcopy %s -> %s: %w", pair[0], pair[1], err)
		}
	}

	// Stage 2 boots under OVMF UEFI with pure modern VirtIO 1.0 storage and
	// networking, completes GUI syssetup, runs stage2-late.cmd, and reboots.
	// Use -smp 1 to match ReactOS amd64's APIC UP HAL during syssetup.
	tc.Logf("Stage 2: running unattended GUI setup on UEFI + VirtIO 1.0...")
	s2Log := filepath.Join(tmpDir, "stage2.log")
	s2Args := []string{
		"-name", "reactos-amd64-stage2",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "1",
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

	// Stage 3 verifies live SSH over UEFI + pure VirtIO 1.0 and shuts down cleanly.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("Stage 3: verifying live SSH on UEFI + VirtIO 1.0 (port %d)...", sshPort)
	s3Log := filepath.Join(tmpDir, "stage3.log")
	s3Args := []string{
		"-name", "reactos-amd64-verify",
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
	tc.Logf("shutting down ReactOS amd64 VM...")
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

func buildReactOSAMD64CISSHD(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, outPath string) error {
	portagoBin := cfg.ExtraOr("portago", filepath.Join(os.Getenv("HOME"), "src", "github.com", "go4org", "portago", "bin", "go"))
	if _, err := os.Stat(portagoBin); err != nil {
		return fmt.Errorf("portago toolchain not found at %s (pass --extra=portago=... or --extra=cisshd=...)", portagoBin)
	}
	tc.Logf("cross-compiling cisshd.exe (windows/amd64) with %s...", portagoBin)
	cmd := exec.CommandContext(ctx, portagoBin, "build", "-buildmode=exe", "-trimpath", "-ldflags=-s -w", "-o", outPath, "./guests/reactos/cisshd")
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GOROOT=") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("portago build cisshd: %w\n%s", err, out)
	}
	return nil
}

func ensurePatchedReactOSAMD64(ctx context.Context, tc *buildy.TargetContext, patchedDir string) error {
	needed := []string{
		"uefildr.efi",
		"ntoskrnl.exe",
		"hal.dll",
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
		tc.Logf("reusing cached patched ReactOS amd64 binaries in %s", patchedDir)
		return nil
	}

	if err := os.MkdirAll(patchedDir, 0o755); err != nil {
		return err
	}
	workDir, err := os.MkdirTemp("", "reactos-amd64-src-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	// Build a Debian trixie cross-compile container with mingw-w64.
	dockerfile := `FROM debian:trixie
RUN apt-get update && apt-get install -y --no-install-recommends \
    cmake ninja-build gcc g++ gcc-mingw-w64-x86-64 g++-mingw-w64-x86-64 \
    binutils-mingw-w64-x86-64 flex bison pkg-config libgmp-dev git ca-certificates \
    && rm -rf /var/lib/apt/lists/*
`
	if err := os.WriteFile(filepath.Join(workDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	tc.Logf("building ReactOS x64 mingw-w64 Docker build image...")
	if err := tc.Command(ctx, "docker", "build", "-q", "-t", "ostopia-reactos-x64-build", workDir); err != nil {
		return err
	}

	srcDir := filepath.Join(workDir, "src")
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	patchFile := filepath.Join(workDir, "nitro-amd64.patch")
	if err := os.WriteFile(patchFile, []byte(nitroAMD64Patch), 0o644); err != nil {
		return err
	}
	shimFile := filepath.Join(workDir, "realtime_shim.c")
	if err := os.WriteFile(shimFile, []byte(realtimeShimC), 0o644); err != nil {
		return err
	}

	tc.Logf("cloning ReactOS %s and applying nitro-amd64.patch...", reactosGitCommit[:12])
	buildScript := fmt.Sprintf(`set -e
git init -q /src
git -C /src remote add origin %s
git -C /src fetch -q --depth 1 origin %s
git -C /src checkout -q FETCH_HEAD
git -C /src apply /work/nitro-amd64.patch
cd /out
cmake -G Ninja /src \
  -DARCH=amd64 \
  -DCMAKE_TOOLCHAIN_FILE=/src/toolchain-gcc.cmake \
  -DCMAKE_C_FLAGS="-Wno-incompatible-pointer-types"
ninja -j$(nproc) uefildr ntoskrnl hal kdcom storport ndis netkvm vgapnp i8042prt boot/bootdata/SETUPREG.HIV
x86_64-w64-mingw32-gcc -O2 -shared -nostdlib /work/realtime_shim.c -o /out/api-ms-win-core-realtime-l1-1-1.dll -Wl,--entry=0
for f in ntoskrnl/ntoskrnl.exe hal/halx86/hal.dll drivers/base/kdrosdbg/kdcom.dll \
         drivers/storage/port/storport/storport.sys drivers/network/ndis/ndis.sys \
         drivers/network/dd/netkvm/netkvm.sys win32ss/drivers/miniport/vbe/vgapnp.sys \
         drivers/input/i8042prt/i8042prt.sys; do
  x86_64-w64-mingw32-strip --strip-debug "/out/$f"
done
`, reactosGitRepo, reactosGitCommit)

	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", workDir+":/work",
		"-v", srcDir+":/src",
		"-v", outDir+":/out",
		"ostopia-reactos-x64-build", "bash", "-c", buildScript); err != nil {
		return err
	}

	// Copy artifacts into patchedDir and sanitize uefildr.efi's empty ImportDir
	// so strict UEFI loaders (AWS Nitro) accept the image.
	artifacts := map[string]string{
		"ntoskrnl.exe":                       filepath.Join(outDir, "ntoskrnl", "ntoskrnl.exe"),
		"hal.dll":                            filepath.Join(outDir, "hal", "halx86", "hal.dll"),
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
	efiData, err := os.ReadFile(filepath.Join(outDir, "boot", "freeldr", "freeldr", "uefildr.efi"))
	if err != nil {
		return err
	}
	if err := clearPEImportDirAndChecksum(efiData); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(patchedDir, "uefildr.efi"), efiData, 0o644)
}

// clearPEImportDirAndChecksum zeroes the empty PE32+ Import Directory entry
// emitted by GNU ld for uefildr.efi and recomputes the PE header checksum.
func clearPEImportDirAndChecksum(data []byte) error {
	if len(data) < 0x40 {
		return fmt.Errorf("PE image too short")
	}
	peOff := int(binary.LittleEndian.Uint32(data[0x3c:0x40]))
	optOff := peOff + 24
	if optOff+128 > len(data) {
		return fmt.Errorf("PE optional header out of bounds")
	}
	binary.LittleEndian.PutUint32(data[optOff+120:optOff+124], 0)
	binary.LittleEndian.PutUint32(data[optOff+124:optOff+128], 0)
	binary.LittleEndian.PutUint32(data[optOff+64:optOff+68], 0)
	var ck uint32
	for i := 0; i+1 < len(data); i += 2 {
		ck += uint32(binary.LittleEndian.Uint16(data[i : i+2]))
		ck = (ck & 0xffff) + (ck >> 16)
	}
	if len(data)%2 == 1 {
		ck += uint32(data[len(data)-1])
		ck = (ck & 0xffff) + (ck >> 16)
	}
	ck += uint32(len(data))
	binary.LittleEndian.PutUint32(data[optOff+64:optOff+68], ck)
	return nil
}
