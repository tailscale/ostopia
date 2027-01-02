// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package windows builds and snapshots Windows Server 2022 and 2025 QCOW2
// images for QEMU-based CI VMs.
//
// Passing --extra=nitro=1 (or nitro=true) builds a GPT/UEFI image prepared for
// AWS Nitro Sandboxes, which boot via UEFI and resume from ACPI S4 hibernation
// rather than QEMU migration snapshots.
package windows

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	jsonv1 "encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

//go:embed autounattend.xml
var autounattendTemplate []byte

//go:embed setup.ps1
var setupPS1 []byte

//go:embed autounattend-arm64.xml
var autounattendARM64Template []byte

//go:embed setup-arm64.ps1
var setupARM64PS1 []byte

//go:embed autounattend-win10.xml
var autounattendWin10Template []byte

//go:embed setup-win10.ps1
var setupWin10PS1 []byte

const (
	virtioURL             = "https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso"
	virtioOSPlaceholder   = "@VIRTIO_OS@"
	wimIndexPlaceholder   = "@WIM_INDEX@"
	productKeyPlaceholder = "@PRODUCT_KEY_XML@"
	// genericWinProKey is Microsoft's standard generic install key for
	// Windows 10/11 Pro so retail multi-edition setup proceeds unattended.
	genericWinProKey = "VK7JG-NPHTM-C97JM-9MPGT-3V66T"
)

var virtioOSDir = map[string]string{
	"2022": "2k22",
	"2025": "2k25",
	"10":   "w10",
	"11":   "w11",
}

type builder struct {
	spec       image.Spec
	aliases    []string
	winVersion string
	arch       string
	clientISO  string // default ISO filename in ~/.cache/windows-iso for client/arm64
	wimIndex   string // edition index inside sources\install.wim
	productKey string // optional generic install key for retail client ISOs
}

// New2022 returns the builder for Windows Server 2022.
func New2022() ostopia.Builder {
	return &builder{
		spec:       image.Spec{OS: "windows", Distro: "server", Version: "2022", Arch: "amd64"},
		aliases:    []string{"windows", "windows-2022"},
		winVersion: "2022",
		arch:       "amd64",
	}
}

// New2025 returns the builder for Windows Server 2025.
func New2025() ostopia.Builder {
	return &builder{
		spec:       image.Spec{OS: "windows", Distro: "server", Version: "2025", Arch: "amd64"},
		aliases:    []string{"windows-2025"},
		winVersion: "2025",
		arch:       "amd64",
	}
}

// New10Client returns the builder for the Windows 10 Pro (22H2) amd64 image.
func New10Client() ostopia.Builder {
	return &builder{
		spec:       image.Spec{OS: "windows", Distro: "client", Version: "10", Arch: "amd64"},
		aliases:    []string{"windows-10", "windows-client-10"},
		winVersion: "10",
		arch:       "amd64",
		clientISO:  "Win10_22H2_English_x64v1.iso",
		wimIndex:   "6",
		productKey: genericWinProKey,
	}
}

// New11ClientAMD64 returns the builder for the Windows 11 Pro client amd64 image.
func New11ClientAMD64() ostopia.Builder {
	return &builder{
		spec:       image.Spec{OS: "windows", Distro: "client", Version: "11", Arch: "amd64"},
		aliases:    []string{"windows-11-amd64", "windows-client-11-amd64"},
		winVersion: "11",
		arch:       "amd64",
		clientISO:  "Windows11_Client_x64_en-us_26300_9457.iso",
		wimIndex:   "6",
		productKey: genericWinProKey,
	}
}

// New11Client returns the builder for the Windows 11 Pro client arm64 image.
func New11Client() ostopia.Builder {
	return &builder{
		spec:       image.Spec{OS: "windows", Distro: "client", Version: "11", Arch: "arm64"},
		aliases:    []string{"windows-11", "windows-client-11"},
		winVersion: "11",
		arch:       "arm64",
		clientISO:  "Windows11_Client_arm64_en-us_26300_9457.iso",
		wimIndex:   "3",
		productKey: genericWinProKey,
	}
}

// New11LTSC returns the builder for the Windows 11 IoT Enterprise LTSC 2024
// evaluation arm64 image.
func New11LTSC() ostopia.Builder {
	return &builder{
		spec:       image.Spec{OS: "windows", Distro: "ltsc", Version: "11", Arch: "arm64"},
		aliases:    []string{"windows-ltsc", "windows-ltsc-11"},
		winVersion: "11",
		arch:       "arm64",
		clientISO:  "win-arm64-ltsc-CLIENT_IOT_LTSC_EVAL_A64FRE_en-us.iso",
		wimIndex:   "1",
	}
}

func (w *builder) Spec() image.Spec  { return w.spec }
func (w *builder) Aliases() []string { return w.aliases }
func (w *builder) Desc() string {
	if w.winVersion == "10" {
		return "Windows 10 Pro (amd64, 22H2)"
	}
	if w.spec.Distro == "client" && w.winVersion == "11" && w.arch == "amd64" {
		return "Windows 11 Pro (amd64, 26300)"
	}
	if w.arch == "arm64" {
		if w.spec.Distro == "ltsc" {
			return "Windows 11 IoT Enterprise LTSC 2024 (arm64, eval)"
		}
		return "Windows 11 Pro (arm64, 26300)"
	}
	return "Windows Server " + w.winVersion + " + fast-restore migration snapshot"
}

func (w *builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	if w.arch == "arm64" {
		return w.registerARM64(b, cfg)
	}
	if w.spec.Distro == "client" {
		return w.registerWin10(b, cfg)
	}
	nitro, err := parseNitro(cfg)
	if err != nil {
		return err
	}
	isoDir := filepath.Join(cfg.CacheRoot, "windows-iso")
	winISO := cfg.ExtraOr("win-iso", filepath.Join(isoDir, "windows-server-"+w.winVersion+".iso"))
	virtioISO := cfg.ExtraOr("virtio-iso", filepath.Join(isoDir, "virtio-win.iso"))
	evalURL := "https://www.microsoft.com/en-us/evalcenter/download-windows-server-" + w.winVersion

	var minted *ostopia.VersionDir

	b.Target("deps", &buildy.Target{
		Desc:      "Ensure QEMU and xorriso are installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.EnsureBins(ctx, []string{"xorriso"}, tc.Logf); err != nil {
				return err
			}
			return ostopia.EnsureQEMUPinned(ctx, cfg, tc.Logf)
		},
	})

	b.Target("download", &buildy.Target{
		Desc:      "Download VirtIO drivers ISO and verify Windows Server ISO",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         virtioISO,
				URL:          virtioURL,
				S3MirrorName: "virtio-win.iso",
			}, tc.Logf); err != nil {
				return err
			}
			return ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         winISO,
				S3MirrorName: "windows-server-" + w.winVersion + ".iso",
				ManualInstructions: fmt.Sprintf(
					"Download Windows Server %s (64-bit, English) manually from:\n  %s\nSave to:\n  %s",
					w.winVersion, evalURL, winISO),
			}, tc.Logf)
		},
	})

	b.Target("image", &buildy.Target{
		Desc:      "Build base Windows Server " + w.winVersion + " QCOW2 via unattended install",
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, w.spec)
			if err != nil {
				return err
			}
			minted = vd
			return w.buildBaseImage(ctx, tc, cfg, winISO, virtioISO, filepath.Join(vd.Dir, "disk.qcow2"), nitro)
		},
	})

	b.Target("build", &buildy.Target{
		Desc:      "Build Windows base image, create migration snapshot, and write manifest.json",
		Deps:      []string{"image"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built Windows version dir available to snapshot")
			}
			if !nitro {
				if err := w.buildSnapshot(ctx, tc, cfg, filepath.Join(minted.Dir, "disk.qcow2"), filepath.Join(minted.Dir, "vm-state.bin")); err != nil {
					return err
				}
			}
			_, err := ostopia.WriteManifest(minted, w.manifestSpec(nitro))
			return err
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      "Build, snapshot, record boot extents, and upload Windows image to S3",
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built Windows version dir available to push")
			}
			files := []string{"disk.qcow2"}
			if !nitro {
				files = append(files, "vm-state.bin", "vm-state-overlay.qcow2")
			}
			return ostopia.Publish(ctx, cfg, minted, w.manifestSpec(nitro), files, tc.Logf)
		},
	})

	return nil
}

func parseNitro(cfg ostopia.Config) (bool, error) {
	v := cfg.ExtraOr("nitro", "")
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("invalid nitro extra value %q: %w", v, err)
	}
	return b, nil
}

func (w *builder) manifestSpec(nitro bool) ostopia.ManifestSpec {
	ms := ostopia.ManifestSpec{
		Spec:       w.spec,
		Hypervisor: image.HypervisorQEMU,
		DiskFile:   "disk.qcow2",
		USBTablet:  true,
	}
	if !nitro && w.arch != "arm64" && w.spec.Distro != "client" {
		ms.SnapshotFile = "vm-state.bin"
	}
	return ms
}

// RenderAutounattend substitutes virtioOS into the embedded autounattend.xml template.
func RenderAutounattend(virtioOS string) ([]byte, error) {
	if !bytes.Contains(autounattendTemplate, []byte(virtioOSPlaceholder)) {
		return nil, fmt.Errorf("autounattend.xml missing %s placeholder", virtioOSPlaceholder)
	}
	return bytes.ReplaceAll(autounattendTemplate, []byte(virtioOSPlaceholder), []byte(virtioOS)), nil
}

func (w *builder) buildBaseImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, winISO, virtioISO, outDisk string, nitro bool) error {
	virtioOS, ok := virtioOSDir[w.winVersion]
	if !ok {
		return fmt.Errorf("unsupported Windows version %q", w.winVersion)
	}
	tmpDir, err := os.MkdirTemp("", "win-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	answerDir := filepath.Join(tmpDir, "answer")
	if err := os.MkdirAll(answerDir, 0755); err != nil {
		return err
	}
	auBytes, err := RenderAutounattend(virtioOS)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(answerDir, "autounattend.xml"), auBytes, 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(answerDir, "setup.ps1"), setupPS1, 0644); err != nil {
		return err
	}
	if nitro {
		if err := os.WriteFile(filepath.Join(answerDir, "nitro.txt"), []byte("nitro\n"), 0644); err != nil {
			return err
		}
	}

	// Cross-compile cigocacher and gomodfs for windows/amd64 into answer ISO.
	tc.Logf("cross-compiling cigocacher (windows/amd64)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", filepath.Join(answerDir, "cigocacher.exe"), "windows", "amd64", ""); err != nil {
		return err
	}
	gomodfsVer := cfg.ExtraOr("gomodfs-version", "v0.0.0-20261214230314-71d419dd0a52")
	tc.Logf("cross-compiling gomodfs %s (windows/amd64)...", gomodfsVer)
	if err := installWindowsGoBin(ctx, tc, cfg, "github.com/tailscale/gomodfs/cmd/gomodfs@"+gomodfsVer, filepath.Join(answerDir, "gomodfs.exe")); err != nil {
		return err
	}

	answerISO := filepath.Join(tmpDir, "answer.iso")
	if err := tc.Command(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-o", answerISO, "-J", "-r", answerDir); err != nil {
		return err
	}

	diskSize := cfg.ExtraOr("disk-size", "40G")
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-f", "qcow2", outDisk, diskSize); err != nil {
		return err
	}

	serialSock := filepath.Join(tmpDir, "serial.sock")
	qmpSock := filepath.Join(tmpDir, "qmp.sock")

	args := []string{
		"-name", "windows-build",
		"-machine", qemu.Machine,
		"-cpu", qemu.CPU,
		"-smp", cpus,
		"-m", ramMB,
	}
	if nitro {
		// Install onto virtio-blk (viostor) so UEFI VirtioBlkDxe (such as
		// NitroBoot.efi or OVMF) boots the GPT ESP disk directly.
		args = append(args,
			"-device", "virtio-blk-pci,drive=hd0",
			"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=unsafe", outDisk),
		)
	} else {
		args = append(args,
			"-device", "virtio-scsi-pci,id=scsi0",
			"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
			"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=unsafe", outDisk),
		)
	}
	args = append(args,
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", "user,id=net0",
		"-drive", fmt.Sprintf("file=%s,index=0,media=cdrom,readonly=on", winISO),
		"-drive", fmt.Sprintf("file=%s,index=1,media=cdrom,readonly=on", virtioISO),
		"-drive", fmt.Sprintf("file=%s,index=2,media=cdrom,readonly=on", answerISO),
		"-serial", fmt.Sprintf("unix:%s,server,nowait", serialSock),
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-display", "none",
		"-boot", "d",
	)

	tc.Logf("starting Windows Server %s unattended install...", w.winVersion)
	vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, "", tc.Output(), tc.Logf)
	if err != nil {
		return err
	}

	serialDone := make(chan bool, 1)
	go func() { serialDone <- readWindowsSerial(serialSock, tc.Logf) }()

	// Press Enter periodically via QMP to get past "Press any key to boot from CD".
	go func() {
		for range 10 {
			time.Sleep(2 * time.Second)
			if qc, err := qemubuild.DialQMPTimeout(qmpSock, time.Second); err == nil {
				_ = qc.SendKey("ret")
				qc.Close()
			}
		}
	}()

	timeout := time.After(60 * time.Minute)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	start := time.Now()
	var lastRead, lastWritten int64

waitLoop:
	for {
		select {
		case err := <-vm.Done:
			if err != nil {
				tc.Logf("QEMU exited with error: %v", err)
			}
			break waitLoop
		case <-ticker.C:
			elapsed := time.Since(start).Round(time.Second)
			size := "?"
			if fi, err := os.Stat(outDisk); err == nil {
				size = qemubuild.FormatSize(fi.Size())
			}
			rd, wr := queryDiskIO(qmpSock)
			var ioPart string
			if rd > 0 || wr > 0 {
				ioPart = fmt.Sprintf(", disk: %s read / %s written", qemubuild.FormatSize(rd), qemubuild.FormatSize(wr))
				if lastRead > 0 || lastWritten > 0 {
					ioPart += fmt.Sprintf(" (+%s/+%s)", qemubuild.FormatSize(rd-lastRead), qemubuild.FormatSize(wr-lastWritten))
				}
				lastRead, lastWritten = rd, wr
			}
			tc.Logf("  %v elapsed, image: %s%s", elapsed, size, ioPart)
		case <-timeout:
			vm.Kill()
			return errors.New("Windows build timed out after 60m")
		case <-ctx.Done():
			vm.Kill()
			return ctx.Err()
		}
	}

	select {
	case complete := <-serialDone:
		if !complete {
			return errors.New("Windows guest provisioning did not complete")
		}
	case <-time.After(10 * time.Second):
		return errors.New("timed out waiting for Windows serial console EOF")
	}
	if nitro {
		// After mbr2gpt converts the disk under SeaBIOS, the very first UEFI
		// boot performs a one-time Windows Boot Manager / PnP reboot. Settle
		// that reboot once under OVMF with modern VirtIO 1.0 devices so every
		// subsequent boot on thv-kvm (--guest-reset-action=exit-vmm), thv-whpx,
		// and thv-nitro reaches SSH on the first boot.
		if err := settleNitroUEFI(ctx, tc, outDisk); err != nil {
			return fmt.Errorf("settling Nitro UEFI first boot: %w", err)
		}
	}
	return nil
}

func settleNitroUEFI(ctx context.Context, tc *buildy.TargetContext, disk string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return errors.New("OVMF amd64 UEFI firmware not found")
	}
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "win-uefi-settle-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	bin, machine, cpu := qemu.BootDefaultsForArch("amd64")
	serialLog := filepath.Join(tmpDir, "serial.log")
	args := []string{
		"-name", "windows-uefi-settle",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "4",
		"-m", "4096",
		"-nodefaults",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-device", "VGA",
		"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=writeback", disk),
		"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on,bootindex=1",
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-serial", "file:" + serialLog,
		"-display", "none",
	}
	tc.Logf("settling post-mbr2gpt UEFI first boot under OVMF (SSH port %d)...", sshPort)
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "Administrator", []ssh.AuthMethod{ssh.Password("admin")}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}
	_ = qemubuild.SSHRun(sc, "Remove-Item 'HKLM:\\SYSTEM\\CurrentControlSet\\Control\\GraphicsDrivers\\Configuration\\*' -Recurse -Force -ErrorAction SilentlyContinue; Stop-Computer -Force", tc.Logf)
	sc.Close()
	if err := vm.Wait(2 * time.Minute); err != nil {
		vm.Kill()
	}
	return nil
}

// RenderAutounattendARM64 substitutes the VirtIO OS directory (w11), WIM
// image index, and optional product key into the embedded arm64 answer file.
func RenderAutounattendARM64(virtioOS, wimIndex, productKey string) ([]byte, error) {
	keyXML := ""
	if productKey != "" {
		keyXML = "<Key>" + productKey + "</Key>"
	}
	out := autounattendARM64Template
	for _, sub := range []struct{ placeholder, value string }{
		{virtioOSPlaceholder, virtioOS},
		{wimIndexPlaceholder, wimIndex},
		{productKeyPlaceholder, keyXML},
	} {
		if !bytes.Contains(out, []byte(sub.placeholder)) {
			return nil, fmt.Errorf("arm64 autounattend.xml missing %s placeholder", sub.placeholder)
		}
		out = bytes.ReplaceAll(out, []byte(sub.placeholder), []byte(sub.value))
	}
	return out, nil
}

func (w *builder) registerARM64(b *buildy.Build, cfg ostopia.Config) error {
	isoDir := filepath.Join(cfg.CacheRoot, "windows-iso")
	winISO := cfg.ExtraOr("win-iso", filepath.Join(isoDir, w.clientISO))
	virtioISO := cfg.ExtraOr("virtio-iso", filepath.Join(isoDir, "virtio-win.iso"))

	var minted *ostopia.VersionDir

	b.Target("deps", &buildy.Target{
		Desc:      "Ensure arm64 QEMU and xorriso are installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.EnsureBins(ctx, []string{"xorriso"}, tc.Logf); err != nil {
				return err
			}
			return ostopia.EnsureQEMUForArch(ctx, cfg, "arm64", tc.Logf)
		},
	})

	b.Target("download", &buildy.Target{
		Desc:      "Verify Windows arm64 ISO and VirtIO drivers ISO",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         virtioISO,
				URL:          virtioURL,
				S3MirrorName: "virtio-win.iso",
			}, tc.Logf); err != nil {
				return err
			}
			return ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         winISO,
				S3MirrorName: w.clientISO,
				ManualInstructions: fmt.Sprintf(
					"Download the Windows 11 arm64 ISO manually (it is not redistributable).\nSave to:\n  %s", winISO),
			}, tc.Logf)
		},
	})

	b.Target("image", &buildy.Target{
		Desc:      "Build base " + w.spec.ID() + " QCOW2 via unattended install",
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, w.spec)
			if err != nil {
				return err
			}
			minted = vd
			return w.buildARM64Image(ctx, tc, cfg, winISO, virtioISO, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})

	b.Target("build", &buildy.Target{
		Desc:      "Build Windows arm64 base image, verify boot, and write manifest.json",
		Deps:      []string{"image"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built Windows version dir available")
			}
			if err := w.verifyARM64Image(ctx, tc, cfg, filepath.Join(minted.Dir, "disk.qcow2")); err != nil {
				return err
			}
			_, err := ostopia.WriteManifest(minted, w.manifestSpec(true))
			return err
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      "Build, verify, record boot extents, and upload " + w.spec.ID() + " image to S3",
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built Windows version dir available to push")
			}
			return ostopia.Publish(ctx, cfg, minted, w.manifestSpec(true), []string{"disk.qcow2"}, tc.Logf)
		},
	})

	return nil
}

// statusDiskSizeBytes is the size of the small FAT status disk attached to
// arm64 install VMs. setup-arm64.ps1 writes ASCII progress lines that the host
// polls directly from the raw file.
const statusDiskSizeBytes = 64 << 20

func (w *builder) buildARM64Image(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, winISO, virtioISO, outDisk string) error {
	virtioOS := virtioOSDir[w.winVersion]
	if virtioOS == "" {
		return fmt.Errorf("unsupported Windows version %q", w.winVersion)
	}
	tmpDir, err := os.MkdirTemp("", "win-arm64-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	answerDir := filepath.Join(tmpDir, "answer")
	if err := os.MkdirAll(answerDir, 0755); err != nil {
		return err
	}
	auBytes, err := RenderAutounattendARM64(virtioOS, w.wimIndex, w.productKey)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(answerDir, "autounattend.xml"), auBytes, 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(answerDir, "setup-arm64.ps1"), setupARM64PS1, 0644); err != nil {
		return err
	}

	cigocacherDst := filepath.Join(answerDir, "cigocacher.exe")
	if prebuilt := cfg.ExtraOr("cigocacher", ""); prebuilt != "" {
		tc.Logf("using prebuilt cigocacher.exe from %s", prebuilt)
		if err := qemubuild.CopyFile(prebuilt, cigocacherDst); err != nil {
			return err
		}
	} else {
		tc.Logf("cross-compiling cigocacher (windows/arm64)...")
		if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cigocacherDst, "windows", "arm64", ""); err != nil {
			return err
		}
	}

	answerISO := filepath.Join(tmpDir, "answer.iso")
	if err := tc.Command(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-o", answerISO, "-J", "-r", answerDir); err != nil {
		return err
	}

	defaultDisk := "40G"
	if w.spec.Distro == "client" {
		defaultDisk = "50G"
	}
	diskSize := cfg.ExtraOr("disk-size", defaultDisk)
	ramMB := cfg.ExtraOr("ram", "6144")
	cpus := cfg.ExtraOr("cpus", "4")

	workDisk := filepath.Join(tmpDir, "work.qcow2")
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-f", "qcow2", workDisk, diskSize); err != nil {
		return err
	}

	// Create the small FAT status disk that setup-arm64.ps1 writes ASCII
	// progress lines into. Pre-formatting it with mkfs.vfat when available
	// lets Windows auto-mount it with label STATUS immediately.
	statusDisk := filepath.Join(tmpDir, "status.raw")
	sf, err := os.Create(statusDisk)
	if err != nil {
		return err
	}
	if err := sf.Truncate(statusDiskSizeBytes); err != nil {
		sf.Close()
		return err
	}
	if err := sf.Close(); err != nil {
		return err
	}
	mkfs := ""
	for _, cand := range []string{"mkfs.vfat", "/usr/sbin/mkfs.vfat", "/sbin/mkfs.vfat"} {
		if p, err := exec.LookPath(cand); err == nil {
			mkfs = p
			break
		}
	}
	if mkfs != "" {
		if err := tc.Command(ctx, mkfs, "-F", "32", "-n", "STATUS", statusDisk); err != nil {
			tc.Logf("warning: mkfs.vfat failed (%v); guest will initialize status disk", err)
		}
	}

	fw := qemu.FindARM64Firmware()
	if fw == "" {
		return fmt.Errorf("arm64 UEFI firmware not found (install qemu-efi-aarch64/AAVMF)")
	}
	bin, machine, cpu := qemu.DefaultsForArch("arm64")

	qmpSock := filepath.Join(tmpDir, "qmp.sock")
	serialLog := filepath.Join(tmpDir, "serial.log")

	args := []string{
		"-name", "windows-arm64-build",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-bios", fw,
		// The Windows root disk (virtio-blk / viostor ARM64 driver).
		"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=unsafe", workDisk),
		"-device", "virtio-blk-pci,drive=hd0,bootindex=1",
		// The FAT status disk polled by the host.
		"-drive", fmt.Sprintf("id=sd0,file=%s,format=raw,if=none,cache=writeback", statusDisk),
		"-device", "virtio-blk-pci,drive=sd0",
		// Attach the Windows, VirtIO, and answer ISOs over xHCI usb-storage
		// with media=cdrom. AAVMF lacks an AHCI/SATA driver, whereas both
		// AAVMF (XhciDxe) and WinPE (USBXHCI + USBSTOR) support USB CD-ROMs
		// out of the box before VirtIO drivers load.
		"-device", "qemu-xhci,id=xhci,p2=8,p3=8",
		"-drive", fmt.Sprintf("file=%s,media=cdrom,readonly=on,if=none,id=cd0", winISO),
		"-device", "usb-storage,drive=cd0,bus=xhci.0,bootindex=2",
		"-drive", fmt.Sprintf("file=%s,media=cdrom,readonly=on,if=none,id=cd1", virtioISO),
		"-device", "usb-storage,drive=cd1,bus=xhci.0",
		"-drive", fmt.Sprintf("file=%s,media=cdrom,readonly=on,if=none,id=cd2", answerISO),
		"-device", "usb-storage,drive=cd2,bus=xhci.0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", "user,id=net0",
		"-device", "virtio-rng-pci",
		"-device", "ramfb",
		"-device", "usb-kbd,bus=xhci.0",
		"-device", "usb-tablet,bus=xhci.0",
		"-serial", "file:"+serialLog,
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-display", "none",
	}

	tc.Logf("starting %s unattended install under UEFI (AARCH64)...", w.spec.ID())
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}

	// Press Enter briefly via QMP to pass the UEFI "Press any key to boot
	// from CD or DVD" prompt on the first boot without colliding with WinPE
	// once Setup starts (~10s in).
	go func() {
		for range 6 {
			time.Sleep(time.Second)
			if qc, err := qemubuild.DialQMPTimeout(qmpSock, time.Second); err == nil {
				_ = qc.SendKey("ret")
				qc.Close()
			}
		}
	}()

	timeout := time.After(90 * time.Minute)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	start := time.Now()
	loggedStatus := map[string]bool{}
	var completeDeadline <-chan time.Time

waitInstall:
	for {
		select {
		case err := <-vm.Done:
			if err != nil {
				tc.Logf("QEMU exited with error: %v", err)
			}
			if err := checkARM64StatusDisk(statusDisk, loggedStatus, tc.Logf); err != nil {
				return err
			}
			break waitInstall
		case <-ticker.C:
			elapsed := time.Since(start).Round(time.Second)
			size := "?"
			if fi, err := os.Stat(workDisk); err == nil {
				size = qemubuild.FormatSize(fi.Size())
			}
			rd, wr := queryDiskIO(qmpSock)
			ioPart := ""
			if rd > 0 || wr > 0 {
				ioPart = fmt.Sprintf(", disk: %s read / %s written", qemubuild.FormatSize(rd), qemubuild.FormatSize(wr))
			}
			tc.Logf("  %v elapsed, image: %s%s", elapsed, size, ioPart)
			done, err := pollARM64StatusDisk(statusDisk, loggedStatus, tc.Logf)
			if done && err != nil {
				vm.Kill()
				<-vm.Done
				return err
			}
			if done && completeDeadline == nil {
				// Let Stop-Computer flush NTFS and registry hives cleanly.
				tc.Logf("setup script reported completion; waiting for clean guest shutdown...")
				completeDeadline = time.After(3 * time.Minute)
			}
		case <-completeDeadline:
			tc.Logf("guest did not power off within 3m after completion; killing QEMU...")
			vm.Kill()
			<-vm.Done
			break waitInstall
		case <-timeout:
			vm.Kill()
			<-vm.Done
			return errors.New("Windows arm64 build timed out after 90m")
		case <-ctx.Done():
			vm.Kill()
			<-vm.Done
			return ctx.Err()
		}
	}

	tc.Logf("compacting QCOW2 with zstd -> %s...", outDisk)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "qcow2", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", workDisk, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	if fi, err := os.Stat(outDisk); err == nil {
		tc.Logf("built %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func isStatusLine(line string) bool {
	return strings.HasPrefix(line, "STEP ") ||
		strings.HasPrefix(line, "INFO:") ||
		strings.HasPrefix(line, "WARN:") ||
		strings.HasPrefix(line, "FAIL:") ||
		(strings.HasPrefix(line, "ALL ") && strings.HasSuffix(line, " STEPS COMPLETE"))
}

// pollARM64StatusDisk reads the raw FAT status disk, logs any new ASCII
// progress lines, and reports whether the setup script finished (either
// successfully or with a failure).
func pollARM64StatusDisk(statusDisk string, logged map[string]bool, logf func(string, ...any)) (done bool, err error) {
	raw, rerr := os.ReadFile(statusDisk)
	if rerr != nil || len(raw) == 0 {
		return false, nil
	}
	for _, line := range extractASCIILines(raw) {
		if !isStatusLine(line) {
			continue
		}
		if !logged[line] {
			logged[line] = true
			logf("  [setup] %s", line)
		}
		if strings.HasPrefix(line, "FAIL:") {
			return true, errors.New("Windows arm64 setup script failed: " + strings.TrimPrefix(line, "FAIL:"))
		}
		if strings.HasPrefix(line, "ALL ") && strings.HasSuffix(line, " STEPS COMPLETE") {
			return true, nil
		}
	}
	return false, nil
}

// checkARM64StatusDisk validates the final status disk contents once the
// install VM has exited.
func checkARM64StatusDisk(statusDisk string, logged map[string]bool, logf func(string, ...any)) error {
	raw, err := os.ReadFile(statusDisk)
	if err != nil {
		return fmt.Errorf("reading status disk: %w", err)
	}
	sawComplete := false
	for _, line := range extractASCIILines(raw) {
		if !isStatusLine(line) {
			continue
		}
		if !logged[line] {
			logged[line] = true
			logf("  [setup] %s", line)
		}
		if strings.HasPrefix(line, "FAIL:") {
			return errors.New("Windows arm64 setup script failed: " + strings.TrimPrefix(line, "FAIL:"))
		}
		if strings.HasPrefix(line, "ALL ") && strings.HasSuffix(line, " STEPS COMPLETE") {
			sawComplete = true
		}
	}
	if !sawComplete {
		return errors.New("Windows arm64 guest provisioning did not complete")
	}
	return nil
}

// extractASCIILines extracts printable ASCII runs of at least 8 characters
// from a raw FAT image so the host can read progress.txt without mounting it.
func extractASCIILines(raw []byte) []string {
	var lines []string
	start := -1
	for i, b := range raw {
		printable := b >= 0x20 && b < 0x7f
		if printable {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			if run := raw[start:i]; len(run) >= 8 {
				lines = append(lines, strings.TrimSpace(string(run)))
			}
			start = -1
		}
	}
	if start >= 0 {
		if run := raw[start:]; len(run) >= 8 {
			lines = append(lines, strings.TrimSpace(string(run)))
		}
	}
	return lines
}

func (w *builder) verifyARM64Image(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, disk string) error {
	tmpDir, err := os.MkdirTemp("", "win-arm64-verify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	fw := qemu.FindARM64Firmware()
	if fw == "" {
		return fmt.Errorf("arm64 UEFI firmware not found")
	}
	bin, machine, cpu := qemu.DefaultsForArch("arm64")
	serialLog := filepath.Join(tmpDir, "serial.log")

	tc.Logf("booting installed %s without install media to verify SSH...", w.spec.ID())
	args := []string{
		"-name", "windows-arm64-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "4",
		"-m", "4096",
		"-nodefaults",
		"-bios", fw,
		"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,snapshot=on,cache=unsafe", disk),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-rng-pci",
		"-device", "ramfb",
		"-device", "qemu-xhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-serial", "file:"+serialLog,
		"-display", "none",
	}
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	defer vm.Kill()

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "Administrator", []ssh.AuthMethod{ssh.Password("admin")}, 15*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("verify SSH: %w", err)
	}
	defer sc.Close()

	checks := []string{
		`cmd /c ver`,
		`git --version`,
		`dir C:\tsci\bin\cigocacher.exe`,
		`systeminfo | findstr /B /C:"OS Name" /C:"OS Version"`,
	}
	for _, c := range checks {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}

	tc.Logf("shutting down verification VM...")
	_ = qemubuild.SSHRun(sc, `Stop-Computer -Force`, tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}
	vm.SerialLog = ""
	return nil
}

// RenderAutounattendWin10 substitutes the VirtIO OS directory (w10), WIM
// image index, and optional product key into the embedded Windows 10 UEFI
// answer file template.
func RenderAutounattendWin10(virtioOS, wimIndex, productKey string) ([]byte, error) {
	keyXML := ""
	if productKey != "" {
		keyXML = "<Key>" + productKey + "</Key>"
	}
	out := autounattendWin10Template
	for _, sub := range []struct{ placeholder, value string }{
		{virtioOSPlaceholder, virtioOS},
		{wimIndexPlaceholder, wimIndex},
		{productKeyPlaceholder, keyXML},
	} {
		if !bytes.Contains(out, []byte(sub.placeholder)) {
			return nil, fmt.Errorf("win10 autounattend.xml missing %s placeholder", sub.placeholder)
		}
		out = bytes.ReplaceAll(out, []byte(sub.placeholder), []byte(sub.value))
	}
	return out, nil
}

func (w *builder) registerWin10(b *buildy.Build, cfg ostopia.Config) error {
	isoDir := filepath.Join(cfg.CacheRoot, "windows-iso")
	winISO := cfg.ExtraOr("win-iso", filepath.Join(isoDir, w.clientISO))
	virtioISO := cfg.ExtraOr("virtio-iso", filepath.Join(isoDir, "virtio-win.iso"))

	var minted *ostopia.VersionDir

	b.Target("deps", &buildy.Target{
		Desc:      "Ensure amd64 QEMU and xorriso are installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.EnsureBins(ctx, []string{"xorriso"}, tc.Logf); err != nil {
				return err
			}
			return ostopia.EnsureQEMUForArch(ctx, cfg, "amd64", tc.Logf)
		},
	})

	b.Target("download", &buildy.Target{
		Desc:      "Verify Windows 10 ISO and VirtIO drivers ISO",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         virtioISO,
				URL:          virtioURL,
				S3MirrorName: "virtio-win.iso",
			}, tc.Logf); err != nil {
				return err
			}
			return ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
				Dest:         winISO,
				S3MirrorName: w.clientISO,
				ManualInstructions: fmt.Sprintf(
					"Download the Windows 10 22H2 x64 ISO manually (it is not redistributable).\nSave to:\n  %s", winISO),
			}, tc.Logf)
		},
	})

	b.Target("image", &buildy.Target{
		Desc:      "Build base " + w.spec.ID() + " QCOW2 via unattended UEFI install",
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, w.spec)
			if err != nil {
				return err
			}
			minted = vd
			return w.buildWin10Image(ctx, tc, cfg, winISO, virtioISO, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})

	b.Target("build", &buildy.Target{
		Desc:      "Build Windows 10 amd64 base image, verify SSH boot, and write manifest.json",
		Deps:      []string{"image"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built Windows version dir available")
			}
			if err := w.verifyWin10Image(ctx, tc, cfg, filepath.Join(minted.Dir, "disk.qcow2")); err != nil {
				return err
			}
			_, err := ostopia.WriteManifest(minted, w.manifestSpec(true))
			return err
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      "Build, verify, record boot extents, and upload " + w.spec.ID() + " image to S3",
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built Windows version dir available to push")
			}
			return ostopia.Publish(ctx, cfg, minted, w.manifestSpec(true), []string{"disk.qcow2"}, tc.Logf)
		},
	})

	return nil
}

func (w *builder) buildWin10Image(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, winISO, virtioISO, outDisk string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return fmt.Errorf("OVMF firmware not found (install ovmf)")
	}
	tmpDir, err := os.MkdirTemp("", "win10-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	answerDir := filepath.Join(tmpDir, "answer")
	if err := os.MkdirAll(answerDir, 0o755); err != nil {
		return err
	}
	auBytes, err := RenderAutounattendWin10(virtioOSDir[w.winVersion], w.wimIndex, w.productKey)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(answerDir, "autounattend.xml"), auBytes, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(answerDir, "setup-win10.ps1"), setupWin10PS1, 0o644); err != nil {
		return err
	}

	cigocacherDst := filepath.Join(answerDir, "cigocacher.exe")
	if prebuilt := cfg.ExtraOr("cigocacher", ""); prebuilt != "" {
		tc.Logf("using prebuilt cigocacher.exe from %s", prebuilt)
		if err := qemubuild.CopyFile(prebuilt, cigocacherDst); err != nil {
			return err
		}
	} else {
		tc.Logf("cross-compiling cigocacher (windows/amd64)...")
		if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cigocacherDst, "windows", "amd64", ""); err != nil {
			return err
		}
	}

	answerISO := filepath.Join(tmpDir, "answer.iso")
	if err := tc.Command(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-o", answerISO, "-J", "-r", answerDir); err != nil {
		return err
	}

	defaultDisk := "40G"
	if w.winVersion == "11" {
		defaultDisk = "50G"
	}
	diskSize := cfg.ExtraOr("disk-size", defaultDisk)
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	workDisk := filepath.Join(tmpDir, "work.qcow2")
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-f", "qcow2", workDisk, diskSize); err != nil {
		return err
	}

	serialSock := filepath.Join(tmpDir, "serial.sock")
	qmpSock := filepath.Join(tmpDir, "qmp.sock")
	bin, machine, cpu := qemu.BootDefaultsForArch("amd64")

	args := []string{
		"-name", "win10-amd64-build",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-device", "VGA",
		"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=unsafe", workDisk),
		"-device", "virtio-blk-pci,drive=hd0,bootindex=1",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", "user,id=net0",
		"-device", "virtio-rng-pci",
		"-drive", fmt.Sprintf("file=%s,if=none,media=cdrom,readonly=on,id=cd0", winISO),
		"-device", "ide-cd,drive=cd0,bus=ide.0,unit=0,bootindex=2",
		"-drive", fmt.Sprintf("file=%s,if=none,media=cdrom,readonly=on,id=cd1", virtioISO),
		"-device", "ide-cd,drive=cd1,bus=ide.0,unit=1",
		"-drive", fmt.Sprintf("file=%s,if=none,media=cdrom,readonly=on,id=cd2", answerISO),
		"-device", "ide-cd,drive=cd2,bus=ide.1,unit=0",
		"-device", "piix3-usb-uhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-serial", fmt.Sprintf("unix:%s,server,nowait", serialSock),
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-display", "none",
	}

	tc.Logf("starting %s unattended install under UEFI (amd64)...", w.spec.ID())
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, "", tc.Output(), tc.Logf)
	if err != nil {
		return err
	}

	serialDone := make(chan bool, 1)
	go func() { serialDone <- readWindowsSerial(serialSock, tc.Logf) }()

	// Press Enter briefly via QMP to clear UEFI's "Press any key to boot from
	// CD or DVD" prompt without colliding with Setup once WinPE starts.
	go func() {
		for range 6 {
			time.Sleep(time.Second)
			if qc, err := qemubuild.DialQMPTimeout(qmpSock, time.Second); err == nil {
				_ = qc.SendKey("ret")
				qc.Close()
			}
		}
	}()

	timeout := time.After(60 * time.Minute)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	start := time.Now()
	var lastRead, lastWritten int64

waitLoop:
	for {
		select {
		case err := <-vm.Done:
			if err != nil {
				tc.Logf("QEMU exited with error: %v", err)
			}
			break waitLoop
		case <-ticker.C:
			elapsed := time.Since(start).Round(time.Second)
			size := "?"
			if fi, err := os.Stat(workDisk); err == nil {
				size = qemubuild.FormatSize(fi.Size())
			}
			rd, wr := queryDiskIO(qmpSock)
			var ioPart string
			if rd > 0 || wr > 0 {
				ioPart = fmt.Sprintf(", disk: %s read / %s written", qemubuild.FormatSize(rd), qemubuild.FormatSize(wr))
				if lastRead > 0 || lastWritten > 0 {
					ioPart += fmt.Sprintf(" (+%s/+%s)", qemubuild.FormatSize(rd-lastRead), qemubuild.FormatSize(wr-lastWritten))
				}
				lastRead, lastWritten = rd, wr
			}
			tc.Logf("  %v elapsed, image: %s%s", elapsed, size, ioPart)
		case <-timeout:
			vm.Kill()
			return errors.New("Windows 10 build timed out after 60m")
		case <-ctx.Done():
			vm.Kill()
			return ctx.Err()
		}
	}

	select {
	case complete := <-serialDone:
		if !complete {
			return errors.New("Windows 10 guest provisioning did not complete")
		}
	case <-time.After(10 * time.Second):
		return errors.New("timed out waiting for Windows 10 serial console EOF")
	}

	tc.Logf("compacting QCOW2 with zstd -> %s...", outDisk)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "qcow2", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", workDisk, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	if fi, err := os.Stat(outDisk); err == nil {
		tc.Logf("built %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func (w *builder) verifyWin10Image(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, disk string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return fmt.Errorf("OVMF firmware not found")
	}
	tmpDir, err := os.MkdirTemp("", "win10-verify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	bin, machine, cpu := qemu.BootDefaultsForArch("amd64")
	serialLog := filepath.Join(tmpDir, "serial.log")

	tc.Logf("booting installed %s without install media to verify SSH...", w.spec.ID())
	args := []string{
		"-name", "win10-amd64-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "4",
		"-m", "4096",
		"-nodefaults",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-device", "VGA",
		"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,snapshot=on,cache=unsafe", disk),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-rng-pci",
		"-device", "piix3-usb-uhci",
		"-device", "usb-kbd",
		"-device", "usb-tablet",
		"-serial", "file:" + serialLog,
		"-display", "none",
	}
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	defer vm.Kill()

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "Administrator", []ssh.AuthMethod{ssh.Password("admin")}, 10*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("verify SSH: %w", err)
	}
	defer sc.Close()

	for _, c := range []string{
		`cmd /c ver`,
		`git --version`,
		`dir C:\tsci\bin\cigocacher.exe`,
		`Get-CimInstance Win32_OperatingSystem | Format-List Caption,Version`,
	} {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}

	tc.Logf("shutting down verification VM...")
	_ = qemubuild.SSHRun(sc, `Stop-Computer -Force`, tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}
	vm.SerialLog = ""
	return nil
}

func (w *builder) buildSnapshot(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseDisk, outState string) error {
	absBase, err := filepath.Abs(baseDisk)
	if err != nil {
		return err
	}
	absOut, err := filepath.Abs(outState)
	if err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "win-snapshot-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	overlayDst := strings.TrimSuffix(strings.TrimSuffix(absOut, ".zst"), ".bin") + "-overlay.qcow2"
	backingRel, err := filepath.Rel(filepath.Dir(overlayDst), absBase)
	if err != nil {
		return err
	}
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-f", "qcow2", "-F", "qcow2", "-b", backingRel, overlayDst); err != nil {
		return err
	}

	bridge := cfg.ExtraOr("bridge", "br-vm1")
	if exec.CommandContext(ctx, "ip", "link", "show", bridge).Run() != nil {
		tc.Logf("creating ephemeral bridge %s", bridge)
		if err := tc.Command(ctx, "sudo", "ip", "link", "add", "name", bridge, "type", "bridge"); err != nil {
			return err
		}
		if err := tc.Command(ctx, "sudo", "ip", "link", "set", bridge, "up"); err != nil {
			return err
		}
	}

	tapName := cfg.ExtraOr("tap", "snap-tap0")
	_ = exec.Command("sudo", "ip", "link", "del", tapName).Run()
	if err := tc.Command(ctx, "sudo", "ip", "tuntap", "add", "dev", tapName, "mode", "tap", "user", strconv.Itoa(os.Getuid())); err != nil {
		return err
	}
	defer func() { _ = exec.Command("sudo", "ip", "link", "del", tapName).Run() }()
	if err := tc.Command(ctx, "sudo", "ip", "link", "set", tapName, "up"); err != nil {
		return err
	}
	if err := tc.Command(ctx, "sudo", "ip", "link", "set", tapName, "master", bridge); err != nil {
		return err
	}

	mgmtPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	ramMB, _ := strconv.Atoi(cfg.ExtraOr("ram", "4096"))
	ramGB := max(ramMB/1024, 4)
	cpus := cfg.ExtraOr("cpus", "4")

	qmpSock := filepath.Join(tmpDir, "qmp.sock")
	gaSock := filepath.Join(tmpDir, "ga.sock")

	args := []string{
		"-name", "windows-snapshot",
		"-machine", qemu.Machine,
		"-cpu", qemu.CPU,
		"-smp", cpus,
		"-m", fmt.Sprintf("2G,maxmem=%dG,slots=1", ramGB),
		"-net", "none",
		"-device", "virtio-scsi-pci,id=scsi0,addr=0x4",
		"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
		"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=unsafe", overlayDst),
		"-chardev", fmt.Sprintf("socket,path=%s,server=on,wait=off,id=ga0", gaSock),
		"-device", "virtio-serial,addr=0x7",
		"-device", "virtserialport,chardev=ga0,name=org.qemu.guest_agent.0",
		"-device", "qemu-xhci,id=xhci0,addr=0x8",
		"-device", "usb-tablet,bus=xhci0.0",
		"-serial", fmt.Sprintf("unix:%s,server,nowait", filepath.Join(tmpDir, "serial.sock")),
		"-display", "none",
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-netdev", fmt.Sprintf("tap,id=net0,ifname=%s,script=no,downscript=no", tapName),
		"-device", "virtio-net-pci,netdev=net0,id=nic0,addr=0x5,mac=" + qemu.WindowsNICMAC,
		"-netdev", fmt.Sprintf("user,id=mgmt,hostfwd=tcp:127.0.0.1:%d-:22", mgmtPort),
		"-device", "virtio-net-pci,netdev=mgmt,id=nic1,addr=0x6",
	}

	tc.Logf("booting Windows for migration snapshot (mgmt SSH port %d)...", mgmtPort)
	vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, "", tc.Output(), tc.Logf)
	if err != nil {
		return err
	}

	sc, err := qemubuild.WaitForSSH(ctx, mgmtPort, "Administrator", []ssh.AuthMethod{ssh.Password("admin")}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}
	defer sc.Close()

	sshExec := func(command string) (string, error) {
		sess, err := sc.NewSession()
		if err != nil {
			return "", err
		}
		defer sess.Close()
		out, err := sess.CombinedOutput(command)
		return strings.TrimSpace(string(out)), err
	}

	if err := validateWindowsImage(sshExec, gaSock, tc.Logf); err != nil {
		vm.Kill()
		return err
	}

	_, _ = sshExec(`Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\Tcpip\Parameters' -Name 'InitialRetransmissionInterval' -Value 500 -Type DWord -Force`)
	adapters, _ := sshExec(`(Get-NetAdapter -Physical | Sort-Object InterfaceIndex).Name -join ','`)
	primaryName := strings.TrimSpace(strings.Split(adapters, ",")[0])
	if primaryName == "" {
		primaryName = "Ethernet 2"
	}

	for _, ps := range []string{
		fmt.Sprintf(`Remove-NetIPAddress -InterfaceAlias '%s' -Confirm:$false -ErrorAction SilentlyContinue`, primaryName),
		fmt.Sprintf(`Remove-NetRoute -InterfaceAlias '%s' -Confirm:$false -ErrorAction SilentlyContinue`, primaryName),
		fmt.Sprintf(`Set-NetIPInterface -InterfaceAlias '%s' -Dhcp Enabled`, primaryName),
		fmt.Sprintf(`Set-NetIPInterface -InterfaceAlias '%s' -AddressFamily IPv4 -DadTransmits 0`, primaryName),
		`Set-NetFirewallProfile -All -Enabled False`,
	} {
		out, err := sshExec(ps)
		tc.Logf("  %s -> err=%v out=%q", ps, err, out)
	}

	qc, err := qemubuild.DialQMPTimeout(qmpSock, 10*time.Second)
	if err != nil {
		vm.Kill()
		return err
	}
	defer qc.Close()

	_ = os.Remove(absOut)
	migrateURI := fmt.Sprintf("exec:cat > %s", absOut)
	tc.Logf("starting QEMU migration snapshot -> %s", absOut)
	if _, err := qc.Cmd("migrate", map[string]any{"uri": migrateURI}); err != nil {
		vm.Kill()
		return fmt.Errorf("QMP migrate: %w", err)
	}
	for {
		time.Sleep(time.Second)
		ret, err := qc.Cmd("query-migrate", nil)
		if err != nil {
			vm.Kill()
			return fmt.Errorf("query-migrate: %w", err)
		}
		var st struct {
			Status string `json:"status"`
		}
		_ = jsonv1.Unmarshal(ret, &st)
		tc.Logf("  migration status: %s", st.Status)
		if st.Status == "completed" {
			break
		}
		if st.Status == "failed" || st.Status == "cancelled" {
			vm.Kill()
			return fmt.Errorf("QEMU migration %s", st.Status)
		}
	}

	_, _ = qc.Cmd("quit", nil)
	<-vm.Done
	return nil
}

func validateWindowsImage(sshExec func(string) (string, error), gaSock string, logf func(string, ...any)) error {
	script := `
$checks = @(
  @{ Name='oobe-complete'; Expr={ if (Test-Path C:\oobe-complete.txt) { 'ok' } else { 'FAIL file missing' } } },
  @{ Name='sshd'; Expr={ $s = (Get-Service sshd -EA SilentlyContinue).Status; if ($s -eq 'Running') { 'ok' } else { "FAIL status=$s" } } },
  @{ Name='git'; Expr={ if (Test-Path 'C:\Program Files\Git\cmd\git.exe') { 'ok' } else { 'FAIL not found' } } },
  @{ Name='pwsh'; Expr={ if (Test-Path 'C:\Program Files\PowerShell\7\pwsh.exe') { 'ok' } else { 'FAIL not found' } } },
  @{ Name='winfsp'; Expr={ if (Test-Path 'C:\Program Files (x86)\WinFsp\bin\winfsp-x64.dll') { 'ok' } else { 'FAIL not found' } } },
  @{ Name='gcc'; Expr={ if ((Test-Path 'C:\msys64\mingw64\bin\gcc.exe') -and (Test-Path 'C:\msys64\mingw32\bin\gcc.exe')) { 'ok' } else { 'FAIL not found' } } },
  @{ Name='gomodfs'; Expr={ if (Test-Path 'C:\tsci\bin\gomodfs.exe') { 'ok' } else { 'FAIL not found' } } },
  @{ Name='actions-runner'; Expr={ if (Test-Path 'C:\actions-runner\run.cmd') { 'ok' } else { 'FAIL not found' } } },
  @{ Name='no-defender'; Expr={ if (Get-Service WinDefend -EA SilentlyContinue) { 'FAIL still installed' } else { 'ok' } } },
  @{ Name='qemu-ga'; Expr={ $s = (Get-Service QEMU-GA -EA SilentlyContinue).Status; if ($s -eq 'Running') { 'ok' } else { "FAIL status=$s" } } },
  @{ Name='usb-tablet'; Expr={ $d = Get-PnpDevice -Class Mouse -Status OK -EA SilentlyContinue | Where-Object { $_.InstanceId -like 'HID\*' }; if ($d) { 'ok' } else { 'FAIL no HID mouse device' } } }
)
foreach ($c in $checks) { "CHECK $($c.Name): $(& $c.Expr)" }
`
	out, err := sshExec(script)
	if err != nil {
		return fmt.Errorf("validation script failed: %w (%s)", err, out)
	}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "CHECK ") {
			continue
		}
		parts := strings.SplitN(line[len("CHECK "):], ": ", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.HasPrefix(parts[1], "FAIL") {
			return fmt.Errorf("validation failed: %s: %s", parts[0], parts[1])
		}
		logf("  check %s: %s", parts[0], parts[1])
	}

	ga, err := qemubuild.DialGuestAgent(gaSock, 5*time.Second)
	if err != nil {
		return fmt.Errorf("connecting guest agent: %w", err)
	}
	defer ga.Close()
	_ = ga.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := ga.Cmd("guest-sync", map[string]any{"id": 42}); err != nil {
		return fmt.Errorf("guest-sync failed: %w", err)
	}
	_ = ga.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := ga.Cmd("guest-exec", map[string]any{
		"path":           "cmd",
		"arg":            []string{"/c", "echo", "ga-exec-test"},
		"capture-output": true,
	}); err != nil {
		return fmt.Errorf("guest-exec failed: %w", err)
	}
	return nil
}

func readWindowsSerial(sockPath string, logf func(string, ...any)) bool {
	var conn net.Conn
	for range 50 {
		var err error
		conn, err = net.Dial("unix", sockPath)
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if conn == nil {
		return false
	}
	defer conn.Close()

	var complete bool
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		logf("  [guest] %s", line)
		if strings.HasPrefix(line, "ALL ") && strings.HasSuffix(line, " STEPS COMPLETE") {
			complete = true
		}
	}
	return complete
}

func queryDiskIO(qmpSock string) (read, written int64) {
	qc, err := qemubuild.DialQMPTimeout(qmpSock, 2*time.Second)
	if err != nil {
		return 0, 0
	}
	defer qc.Close()
	ret, err := qc.Cmd("query-blockstats", nil)
	if err != nil {
		return 0, 0
	}
	var stats []struct {
		Device string `json:"device"`
		Stats  struct {
			RdBytes int64 `json:"rd_bytes"`
			WrBytes int64 `json:"wr_bytes"`
		} `json:"stats"`
	}
	if err := jsonv1.Unmarshal(ret, &stats); err != nil {
		return 0, 0
	}
	for _, s := range stats {
		if s.Device == "hd0" {
			return s.Stats.RdBytes, s.Stats.WrBytes
		}
	}
	return 0, 0
}

func installWindowsGoBin(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, pkgAtVer, dst string) error {
	tmpDir, err := os.MkdirTemp("", "win-gobin-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	cmd := exec.CommandContext(ctx, cfg.GoBin, "install", pkgAtVer)
	// go install rejects GOBIN when cross-compiling; use GOPATH instead so it
	// writes to $GOPATH/bin/windows_amd64/.
	cmd.Env = append(os.Environ(), "GOPATH="+tmpDir, "GOBIN=", "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if err := tc.RunCmd(ctx, cmd); err != nil {
		return err
	}
	// Cross-compiled go install writes under $GOBIN/windows_amd64/ or $GOBIN/.
	var found string
	_ = filepath.WalkDir(tmpDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".exe") {
			found = p
		}
		return nil
	})
	if found == "" {
		return fmt.Errorf("no .exe produced by go install %s", pkgAtVer)
	}
	return qemubuild.CopyFile(found, dst)
}
