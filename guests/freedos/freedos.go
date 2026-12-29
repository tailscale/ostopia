// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package freedos builds a FreeDOS 1.4 (386) QCOW2 image for the OStopia
// playground under QEMU (VGA VNC console, no SSH server or Nitro support).
package freedos

import (
	"bytes"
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
)

const (
	freedosVersion = "1.4"
	zipName        = "FD14-LiteUSB.zip"
	imgName        = "FD14LITE.img"
	zipURL         = "https://www.ibiblio.org/pub/micro/pc-stuff/freedos/files/distributions/" + freedosVersion + "/" + zipName
	zipSHA256      = "857dcd2ebf9d3d094320154db5fb5b830acba6fb98f981a95a0ca7ab3350338b"
	readyMarker    = "FREEDOS_READY"
)

var spec = image.Spec{OS: "freedos", Version: freedosVersion, Arch: "386"}

type builder struct{}

// New returns the builder for the FreeDOS 1.4 (386) playground image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"freedos", "freedos-" + freedosVersion, "dos"} }
func (builder) Desc() string      { return "FreeDOS " + freedosVersion + " (VNC playground, no SSH)" }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "freedos-image", freedosVersion)
	zipPath := filepath.Join(cacheDir, zipName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"unzip", "mcopy", "mdel", "sfdisk"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:   zipPath,
				URL:    zipURL,
				SHA256: zipSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildFreeDOS(ctx, tc, zipPath, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildFreeDOS(ctx context.Context, tc *buildy.TargetContext, zipPath, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "freedos-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	tc.Logf("extracting %s...", imgName)
	if err := tc.Command(ctx, "unzip", "-q", "-o", "-d", tmpDir, zipPath, imgName); err != nil {
		return fmt.Errorf("extracting %s: %w", imgName, err)
	}
	rawDisk := filepath.Join(tmpDir, imgName)

	partOff, err := firstPartitionByteOffset(ctx, rawDisk)
	if err != nil {
		return fmt.Errorf("finding FAT16 partition offset: %w", err)
	}
	mImg := fmt.Sprintf("%s@@%d", rawDisk, partOff)

	// Extract CTMOUSE.EXE and DEBUG.COM from the bundled BASE packages so mouse
	// support works in EDIT and DEBUG is directly on PATH.
	extras := [][2]string{
		{"::/PACKAGES/BASE/CTMOUSE.ZIP", "BIN/CTMOUSE.EXE"},
		{"::/PACKAGES/BASE/DEBUG.ZIP", "BIN/DEBUG.COM"},
	}
	for _, ex := range extras {
		pkgZip := filepath.Join(tmpDir, filepath.Base(ex[0]))
		if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, ex[0], pkgZip); err != nil {
			return fmt.Errorf("extracting %s from image: %w", ex[0], err)
		}
		if err := tc.Command(ctx, "unzip", "-q", "-o", "-j", "-d", tmpDir, pkgZip, ex[1]); err != nil {
			return fmt.Errorf("unzipping %s from %s: %w", ex[1], ex[0], err)
		}
		base := filepath.Base(ex[1])
		if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, filepath.Join(tmpDir, base), "::/FREEDOS/BIN/"+base); err != nil {
			return fmt.Errorf("copying %s into FREEDOS/BIN: %w", base, err)
		}
	}

	// Replace FDAUTO.BAT so FreeDOS boots directly to C:\> with APM idle HLT,
	// PS/2 mouse driver, and a COM1 readiness marker for QEMU smoke testing.
	fdAutoPath := filepath.Join(tmpDir, "FDAUTO.BAT")
	if err := os.WriteFile(fdAutoPath, []byte(strings.ReplaceAll(fdAutoTemplate, "\n", "\r\n")), 0o644); err != nil {
		return err
	}
	if err := tc.Command(ctx, "mcopy", "-o", "-i", mImg, fdAutoPath, "::/FDAUTO.BAT"); err != nil {
		return fmt.Errorf("updating FDAUTO.BAT: %w", err)
	}
	_ = exec.CommandContext(ctx, "mdel", "-i", mImg, "::/SETUP.BAT").Run()

	// Verify FreeDOS boots cleanly under QEMU and reaches FDAUTO.BAT.
	tc.Logf("verifying FreeDOS %s boot under QEMU...", freedosVersion)
	bin, machine, cpu := qemu.BootDefaultsForArch("386")
	serialLog := filepath.Join(tmpDir, "verify.log")
	args := []string{
		"-name", "freedos-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-m", "64",
		"-nodefaults",
		"-no-reboot",
		"-device", "VGA",
		"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,index=0,media=disk,snapshot=on", rawDisk),
		"-serial", "file:" + serialLog,
		"-display", "none",
	}
	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting QEMU verify VM: %w", err)
	}
	if err := waitSerialMarker(ctx, serialLog, readyMarker, 30*time.Second); err != nil {
		vm.Kill()
		return fmt.Errorf("verifying FreeDOS boot: %w", err)
	}
	tc.Logf("FreeDOS ready on COM1 after %v", time.Since(start).Round(time.Millisecond))
	vm.Kill()
	_ = vm.Wait(10 * time.Second)

	tc.Logf("converting raw disk to compacted QCOW2 -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", rawDisk, outQCOW2); err != nil {
		return fmt.Errorf("converting disk to qcow2: %w", err)
	}
	if fi, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func waitSerialMarker(ctx context.Context, serialLog, marker string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	want := []byte(marker)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if b, err := os.ReadFile(serialLog); err == nil && bytes.Contains(b, want) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting %v for %q on serial console", timeout, marker)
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

const fdAutoTemplate = `@echo off
SET DOSDIR=C:\FREEDOS
SET PATH=%DOSDIR%\BIN
SET TEMP=%DOSDIR%\TEMP
SET TMP=%TEMP%
SET DIRCMD=/P /OGN /Y
SET OS_NAME=FreeDOS
SET OS_VERSION=1.4
if exist %DOSDIR%\NLS\NUL set NLSPATH=%DOSDIR%\NLS
if exist %DOSDIR%\HELP\NUL set HELPPATH=%DOSDIR%\HELP
if not exist %DOSDIR%\TEMP\NUL mkdir %DOSDIR%\TEMP
FDAPM APMDOS
if exist %DOSDIR%\BIN\CTMOUSE.EXE CTMOUSE /P > NUL
alias reboot=fdapm warmboot
alias halt=fdapm poweroff
alias shutdown=fdapm poweroff
echo.
echo Welcome to FreeDOS 1.4 (OStopia Playground)!
echo Try: DIR, EDIT, MEM, DEBUG, HELP, VER, or HALT to power off.
echo.
echo ` + readyMarker + ` > COM1
`
