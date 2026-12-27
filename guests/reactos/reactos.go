// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package reactos builds a ReactOS 0.4.16 (i386) QCOW2 image via ReactOS's
// native unattended installer (unattend.inf) and installs cisshd.exe (built
// from guests/reactos/cisshd with a ReactOS-compatible Go toolchain) for SSH
// automation and interactive web/yardparty sessions.
package reactos

import (
	"context"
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

const (
	reactosVersion   = "0.4.16"
	isoZipName       = "ReactOS-" + reactosVersion + "-i386.zip"
	isoName          = "ReactOS-" + reactosVersion + "-i386.iso"
	isoZipURL        = "https://github.com/reactos/reactos/releases/download/" + reactosVersion + "-release/" + isoZipName
	isoZipSHA256     = "e5851510cf5b79ef51a76b8155dd5ef7faca1155f44d0a1d41c35b77ece4ce2a"
	cisshdMirrorRef  = "ghcr.io/tailscale/ostopia/upstream-mirrors:reactos-cisshd-v1"
	cisshdSHA256     = "e473c2241e2b31442c3922577abd9d3c20798c79b71668d8124afcf14b98a9ba"
	guestUser        = "Administrator"
	guestPassword    = "admin"
	unattendFreeldr  = "[FREELOADER]\r\nDefaultOS=Setup_Debug\r\nTimeOut=0\r\n\r\n[Display]\r\nTitleText=ReactOS Boot Media\r\nMinimalUI=Yes\r\n\r\n[Operating Systems]\r\nSetup_Debug=\"Setup (Debug)\"\r\n\r\n[Setup_Debug]\r\nBootType=ReactOSSetup\r\nOptions=/DEBUG /DEBUGPORT=COM1 /BAUDRATE=115200 /NOGUIBOOT /SIFOPTIONSOVERRIDE\r\n"
	installedFreeldr = "[FREELOADER]\r\nTimeOut=0\r\nDefaultOS=ReactOS\r\n\r\n[Display]\r\nTitleText=ReactOS Boot Manager\r\nMinimalUI=Yes\r\n\r\n[Operating Systems]\r\nReactOS=\"ReactOS\"\r\nReactOS_Debug=\"ReactOS (Debug)\"\r\n\r\n[ReactOS]\r\nBootType=Windows2003\r\nSystemPath=multi(0)disk(0)rdisk(0)partition(1)\\ReactOS\r\nOptions=/FASTDETECT\r\n\r\n[ReactOS_Debug]\r\nBootType=Windows2003\r\nSystemPath=multi(0)disk(0)rdisk(0)partition(1)\\ReactOS\r\nOptions=/DEBUG /DEBUGPORT=COM1 /BAUDRATE=115200 /SOS\r\n"
)

var spec = image.Spec{OS: "reactos", Version: reactosVersion, Arch: "386"}

type builder struct{}

// New returns the builder for the ReactOS 0.4.16 (386) image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"reactos", "reactos-" + reactosVersion} }
func (builder) Desc() string      { return "ReactOS " + reactosVersion }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "reactos-image", reactosVersion)
	isoZipPath := filepath.Join(cacheDir, isoZipName)
	cisshdPath := filepath.Join(cacheDir, "cisshd.exe")

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"xorriso", "unzip", "mcopy", "sfdisk"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:   isoZipPath,
				URL:    isoZipURL,
				SHA256: isoZipSHA256,
			},
			{
				Dest:   cisshdPath,
				OCIRef: cisshdMirrorRef,
				SHA256: cisshdSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildReactOS(ctx, tc, cfg, isoZipPath, cisshdPath, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildReactOS(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, isoZipPath, cisshdPath, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "reactos-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "8G")
	ramMB := cfg.ExtraOr("ram", "1024")
	cpus := cfg.ExtraOr("cpus", "2")

	// Extract the release ISO from the zip archive.
	isoDir := filepath.Join(tmpDir, "iso")
	if err := os.MkdirAll(isoDir, 0o755); err != nil {
		return err
	}
	tc.Logf("extracting %s...", isoName)
	if err := tc.Command(ctx, "unzip", "-q", "-o", "-d", isoDir, isoZipPath, isoName); err != nil {
		return fmt.Errorf("extracting %s: %w", isoName, err)
	}
	baseISO := filepath.Join(isoDir, isoName)

	// Remaster the ISO with unattended setup enabled and zero-delay Setup_Debug.
	freeldrPath := filepath.Join(tmpDir, "freeldr.ini")
	if err := os.WriteFile(freeldrPath, []byte(unattendFreeldr), 0o644); err != nil {
		return err
	}
	unattendINF := strings.ReplaceAll(unattendTemplate, "\n", "\r\n")
	unattendPath := filepath.Join(tmpDir, "unattend.inf")
	if err := os.WriteFile(unattendPath, []byte(unattendINF), 0o644); err != nil {
		return err
	}
	unattendISO := filepath.Join(tmpDir, "unattend.iso")
	tc.Logf("creating unattended ReactOS install ISO...")
	if err := tc.Command(ctx, "xorriso",
		"-indev", baseISO,
		"-outdev", unattendISO,
		"-boot_image", "any", "replay",
		"-update", freeldrPath, "/freeldr.ini",
		"-update", unattendPath, "/i386/unattend.inf",
	); err != nil {
		return fmt.Errorf("remastering unattended ISO: %w", err)
	}

	rawDisk := filepath.Join(tmpDir, "disk.raw")
	tc.Logf("creating %s raw disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "raw", rawDisk, diskSize); err != nil {
		return err
	}

	bin, machine, cpu := qemu.BootDefaultsForArch("386")

	// Stage 1: text-mode unattended setup partitions, formats FAT32, copies
	// ReactOS files, writes MBR/VBR, and reboots (caught cleanly by -no-reboot).
	tc.Logf("Stage 1: running unattended text-mode ReactOS setup...")
	s1Log := filepath.Join(tmpDir, "stage1.log")
	s1Args := []string{
		"-name", "reactos-stage1",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=0,media=disk,cache=writeback", rawDisk),
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=2,media=cdrom,readonly=on", unattendISO),
		"-boot", "once=d",
		"-serial", "file:" + s1Log,
		"-display", "none",
	}
	if err := runBoundedQEMU(ctx, bin, s1Args, s1Log, 5*time.Minute, tc); err != nil {
		return fmt.Errorf("Stage 1 setup: %w", err)
	}

	// Inject cisshd.exe and the Stage 2 registry configuration batch file
	// directly into the newly formatted FAT32 partition via mcopy.
	partOffset, err := firstPartitionByteOffset(ctx, rawDisk)
	if err != nil {
		return fmt.Errorf("finding FAT32 partition offset: %w", err)
	}
	mImg := fmt.Sprintf("%s@@%d", rawDisk, partOffset)

	stage2CmdPath := filepath.Join(tmpDir, "stage2-late.cmd")
	stage2Cmd := strings.ReplaceAll(stage2LateTemplate, "\n", "\r\n")
	if err := os.WriteFile(stage2CmdPath, []byte(stage2Cmd), 0o644); err != nil {
		return err
	}
	instFreeldrPath := filepath.Join(tmpDir, "installed-freeldr.ini")
	if err := os.WriteFile(instFreeldrPath, []byte(installedFreeldr), 0o644); err != nil {
		return err
	}
	tc.Logf("injecting cisshd.exe and Stage 2 setup files into FAT32 partition...")
	if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, cisshdPath, "::/ReactOS/system32/cisshd.exe"); err != nil {
		return fmt.Errorf("copying cisshd.exe: %w", err)
	}
	if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, stage2CmdPath, "::/ReactOS/stage2-late.cmd"); err != nil {
		return fmt.Errorf("copying stage2-late.cmd: %w", err)
	}
	if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, instFreeldrPath, "::/ReactOS/freeldr-final.ini"); err != nil {
		return fmt.Errorf("copying freeldr-final.ini: %w", err)
	}

	// Stage 2: GUI unattended setup installs built-in VirtIO 1.0 NetKVM,
	// USB HID tablet/keyboard, Bochs VGA, and runs stage2-late.cmd (auto-logon
	// + cisshd autostart + final freeldr.ini), then reboots cleanly (-no-reboot).
	tc.Logf("Stage 2: running unattended GUI setup and driver installation...")
	s2Log := filepath.Join(tmpDir, "stage2.log")
	s2Args := []string{
		"-name", "reactos-stage2",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=0,media=disk,cache=writeback", rawDisk),
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=2,media=cdrom,readonly=on", unattendISO),
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", "user,id=net0",
		"-device", "piix3-usb-uhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-boot", "c",
		"-serial", "file:" + s2Log,
		"-display", "none",
	}
	if err := runBoundedQEMU(ctx, bin, s2Args, s2Log, 5*time.Minute, tc); err != nil {
		return fmt.Errorf("Stage 2 setup: %w", err)
	}

	// Stage 3: boot the installed disk without CD-ROM, verify live SSH via
	// cisshd.exe, and cleanly shut down before converting to compacted QCOW2.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("Stage 3: booting installed ReactOS to verify SSH (port %d)...", sshPort)
	s3Log := filepath.Join(tmpDir, "stage3.log")
	s3Args := []string{
		"-name", "reactos-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=0,media=disk,cache=writeback", rawDisk),
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "piix3-usb-uhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-boot", "c",
		"-serial", "file:" + s3Log,
		"-display", "none",
	}
	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, bin, s3Args, s3Log, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting Stage 3 verify VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 3*time.Minute, tc.Logf)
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
	tc.Logf("shutting down ReactOS VM...")
	_ = qemubuild.SSHRun(sc, "shutdown /s /t 0", tc.Logf)
	sc.Close()
	if err := vm.Wait(2 * time.Minute); err != nil {
		tc.Logf("ReactOS QEMU exited with: %v", err)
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
