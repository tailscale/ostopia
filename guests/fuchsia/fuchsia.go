// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package fuchsia builds Google Fuchsia (Zircon + Netstack3 + Fxfs) QCOW2 +
// direct-kernel images for amd64 and arm64 from official Fuchsia minimal
// product bundles published on Google Cloud Storage.
//
// Each build injects OStopia's deterministic CI ed25519 SSH authorized key
// into fuchsia.zbi's BOOTFS (in pure Go, without needing ffx or zbi), expands
// fxfs.sparse.blk into a 4 GiB disk compacted as zstd qcow2, and writes
// kernel, initrd (fuchsia.zbi), disk.qcow2, and manifest.json.
package fuchsia

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

//go:embed uefiarm64/bootaa64.c
var uefiARM64LoaderC string

const (
	fuchsiaVersion = "34"
	fuchsiaSDKVer  = "34.20261227.6.1"

	gcsBaseAMD64 = "https://storage.googleapis.com/fuchsia-public-artifacts-release/builds/8661240067174873713/product_bundles/minimal.x64/system_a/"
	gcsBaseARM64 = "https://storage.googleapis.com/fuchsia-public-artifacts-release/builds/8661240067174873729/product_bundles/minimal.arm64/system_a/"

	kernelNameAMD64   = "linux-x86-boot-shim.bin"
	kernelSHA256AMD64 = "4b38013fe3b5025abfc197e1528efe768db50e64a788edaec075aa6fea18da70"
	zbiSHA256AMD64    = "2cbb04c0b7ffe6bcb8bfa41a2c871a0584add74f2d9607439e3387cdacf8d21a"
	fxfsSHA256AMD64   = "82c0ee4976bb957fbcbd6049948c3ae2c84c23914b5dfd5afa331ed91b94ff76"

	kernelNameARM64   = "linux-arm64-boot-shim.bin"
	kernelSHA256ARM64 = "1d101d172d25e147b25f1bb61dd24e1b7ad6c7e5fadbf5f8046401a857b01667"
	zbiSHA256ARM64    = "8fc6b58de78a98626748b179e82250fbb289bfc85e9e9ab8f9d8639d8a19615f"
	fxfsSHA256ARM64   = "a47140b836dc6757df1f9697a5533b31aec49589ecee96e31faeccce916aa256"

	arm64UEFICmdline = "TERM=xterm-256color kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"

	minDiskBytes = 4 << 30
	espSizeBytes = 96 << 20
)

type builder struct {
	arch string
}

// New returns the builder for the Google Fuchsia amd64 guest image.
func New() ostopia.Builder { return builder{arch: "amd64"} }

// NewARM64 returns the builder for the Google Fuchsia arm64 guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64"} }

func (b builder) Spec() image.Spec {
	return image.Spec{OS: "fuchsia", Version: fuchsiaVersion, Arch: b.arch}
}

func (b builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"fuchsia-arm64", "fuchsia-" + fuchsiaVersion + "-arm64"}
	}
	return []string{"fuchsia", "fuchsia-" + fuchsiaVersion}
}

func (b builder) Desc() string {
	return "Google Fuchsia " + fuchsiaVersion + " (Zircon)"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	baseURL := gcsBaseAMD64
	kernelName, kernelSHA := kernelNameAMD64, kernelSHA256AMD64
	zbiSHA, fxfsSHA := zbiSHA256AMD64, fxfsSHA256AMD64
	if b.arch == "arm64" {
		baseURL = gcsBaseARM64
		kernelName, kernelSHA = kernelNameARM64, kernelSHA256ARM64
		zbiSHA, fxfsSHA = zbiSHA256ARM64, fxfsSHA256ARM64
	}

	cacheDir := filepath.Join(cfg.CacheRoot, "fuchsia-image", fuchsiaSDKVer, b.arch)
	kernelSrc := filepath.Join(cacheDir, kernelName)
	zbiSrc := filepath.Join(cacheDir, "fuchsia.zbi")
	fxfsSrc := filepath.Join(cacheDir, "fxfs.sparse.blk")

	var reqBins []string
	if b.arch == "arm64" {
		reqBins = []string{"clang", "mkfs.vfat", "mmd", "mcopy", "sfdisk"}
	}

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: reqBins,
		Downloads: []ostopia.DownloadSpec{
			{Dest: kernelSrc, URL: baseURL + kernelName, SHA256: kernelSHA},
			{Dest: zbiSrc, URL: baseURL + "fuchsia.zbi", SHA256: zbiSHA},
			{Dest: fxfsSrc, URL: baseURL + "fxfs.sparse.blk", SHA256: fxfsSHA},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: "kernel",
			InitrdFile: "initrd",
		},
		UploadFiles: []string{"disk.qcow2", "kernel", "initrd"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, b.arch, kernelSrc, zbiSrc, fxfsSrc, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, arch, kernelSrc, zbiSrc, fxfsSrc string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "fuchsia-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	tc.Logf("copying Zircon boot shim -> %s", filepath.Join(vd.Dir, "kernel"))
	if err := qemubuild.CopyFile(kernelSrc, filepath.Join(vd.Dir, "kernel")); err != nil {
		return fmt.Errorf("copying kernel: %w", err)
	}

	tc.Logf("injecting CI SSH authorized_keys into fuchsia.zbi BOOTFS...")
	zbiRaw, err := os.ReadFile(zbiSrc)
	if err != nil {
		return fmt.Errorf("reading %s: %w", zbiSrc, err)
	}
	_, pubKey := CISSHKeyPair()
	patchedZBI, err := InjectAuthorizedKeys(zbiRaw, []byte(pubKey))
	if err != nil {
		return fmt.Errorf("injecting SSH keys into ZBI: %w", err)
	}
	initrdDst := filepath.Join(vd.Dir, "initrd")
	if err := os.WriteFile(initrdDst, patchedZBI, 0644); err != nil {
		return fmt.Errorf("writing %s: %w", initrdDst, err)
	}

	fxfsRaw := filepath.Join(tmpDir, "fxfs.raw")
	tc.Logf("expanding fxfs.sparse.blk -> %s (4 GiB sparse raw)...", fxfsRaw)
	if err := ExpandSparse(fxfsSrc, fxfsRaw, minDiskBytes); err != nil {
		return fmt.Errorf("expanding fxfs.sparse.blk: %w", err)
	}

	rawDisk := fxfsRaw
	if arch == "arm64" {
		gptDisk := filepath.Join(tmpDir, "disk.raw")
		if err := buildARM64UEFIDisk(ctx, tc, tmpDir, patchedZBI, fxfsRaw, gptDisk); err != nil {
			return fmt.Errorf("building arm64 UEFI GPT disk: %w", err)
		}
		rawDisk = gptDisk
	}

	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	tc.Logf("compacting zstd qcow2 -> %s", outDisk)
	if err := qemubuild.CompactQCOW2(ctx, tc, rawDisk, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	return nil
}

// buildARM64UEFIDisk wraps fxfsRaw in a dual-boot GPT disk whose partition 1
// is a 64 MiB FAT32 ESP containing our freestanding BOOTAA64.EFI ZBI loader
// and the Nitro-patched FUCHSIA.ZBI, and whose partition 2 ("fvm") holds the
// 4 GiB Fxfs filesystem (discovered automatically by fshost on both QEMU
// direct-kernel boots and AWS Nitro UEFI boots).
func buildARM64UEFIDisk(ctx context.Context, tc *buildy.TargetContext, tmpDir string, sshZBI []byte, fxfsRaw, outGPT string) error {
	tc.Logf("compiling freestanding arm64 UEFI ZBI loader (BOOTAA64.EFI)...")
	srcC := filepath.Join(tmpDir, "bootaa64.c")
	if err := os.WriteFile(srcC, []byte(uefiARM64LoaderC), 0644); err != nil {
		return err
	}
	efiBin := filepath.Join(tmpDir, "BOOTAA64.EFI")
	if err := tc.Command(ctx, "clang",
		"--target=aarch64-unknown-windows", "-fuse-ld=lld", "-O2",
		"-ffreestanding", "-fno-stack-protector", "-mno-stack-arg-probe", "-nostdlib",
		"-Wl,-subsystem:efi_application", "-Wl,-entry:efi_main",
		srcC, "-o", efiBin,
	); err != nil {
		return fmt.Errorf("compiling BOOTAA64.EFI: %w", err)
	}

	tc.Logf("patching arm64 ZBI for AWS Nitro UEFI (GICv3 ITS + PCIe root)...")
	nitroZBI, err := PatchARM64NitroZBI(sshZBI, arm64UEFICmdline)
	if err != nil {
		return err
	}
	nitroZBIPath := filepath.Join(tmpDir, "FUCHSIA.ZBI")
	if err := os.WriteFile(nitroZBIPath, nitroZBI, 0644); err != nil {
		return err
	}

	tc.Logf("patching arm64 ZBI for Cloud Hypervisor UEFI (thv-kvm GICv3 ITS + PCIe root)...")
	cloudHVZBI, err := PatchARM64CloudHVZBI(sshZBI, arm64UEFICmdline)
	if err != nil {
		return err
	}
	cloudHVZBIPath := filepath.Join(tmpDir, "CLOUDHV.ZBI")
	if err := os.WriteFile(cloudHVZBIPath, cloudHVZBI, 0644); err != nil {
		return err
	}

	espImg := filepath.Join(tmpDir, "esp.img")
	ef, err := os.Create(espImg)
	if err != nil {
		return err
	}
	if err := ef.Truncate(espSizeBytes); err != nil {
		ef.Close()
		return err
	}
	ef.Close()

	if err := tc.Command(ctx, "mkfs.vfat", "-F", "32", "-s", "1", "-n", "FUCHSIA", espImg); err != nil {
		return fmt.Errorf("mkfs.vfat: %w", err)
	}
	if err := tc.Command(ctx, "mmd", "-i", espImg, "::/EFI", "::/EFI/BOOT", "::/EFI/FUCHSIA"); err != nil {
		return fmt.Errorf("mmd ESP dirs: %w", err)
	}
	if err := tc.Command(ctx, "mcopy", "-i", espImg, efiBin, "::/EFI/BOOT/BOOTAA64.EFI"); err != nil {
		return fmt.Errorf("mcopy BOOTAA64.EFI: %w", err)
	}
	if err := tc.Command(ctx, "mcopy", "-i", espImg, nitroZBIPath, "::/EFI/FUCHSIA/FUCHSIA.ZBI"); err != nil {
		return fmt.Errorf("mcopy FUCHSIA.ZBI: %w", err)
	}
	if err := tc.Command(ctx, "mcopy", "-i", espImg, cloudHVZBIPath, "::/EFI/FUCHSIA/CLOUDHV.ZBI"); err != nil {
		return fmt.Errorf("mcopy CLOUDHV.ZBI: %w", err)
	}

	fxfsInfo, err := os.Stat(fxfsRaw)
	if err != nil {
		return err
	}
	const (
		espStartMiB = 1
		espSizeMiB  = espSizeBytes >> 20
		fvmStartMiB = espStartMiB + espSizeMiB
	)
	fxfsSectors := fxfsInfo.Size() / 512
	totalBytes := int64(fvmStartMiB+1)<<20 + fxfsInfo.Size()

	gf, err := os.Create(outGPT)
	if err != nil {
		return err
	}
	if err := gf.Truncate(totalBytes); err != nil {
		gf.Close()
		return err
	}
	gf.Close()

	sfdiskScript := fmt.Sprintf(
		"label: gpt\nunit: sectors\n"+
			"start=%d, size=%d, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name=\"fuchsia-esp\"\n"+
			"start=%d, size=%d, type=41D0E340-57E3-954E-8C1E-17ECAC44CFF5, name=\"fvm\"\n",
		espStartMiB*2048, espSizeMiB*2048,
		fvmStartMiB*2048, fxfsSectors,
	)
	cmd := exec.CommandContext(ctx, "sfdisk", "--no-reread", "--no-tell-kernel", outGPT)
	cmd.Stdin = strings.NewReader(sfdiskScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("sfdisk GPT: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	if err := tc.Command(ctx, "dd", "if="+espImg, "of="+outGPT, "bs=1M", fmt.Sprintf("seek=%d", espStartMiB), "conv=notrunc", "status=none"); err != nil {
		return fmt.Errorf("writing ESP to GPT: %w", err)
	}
	if err := tc.Command(ctx, "dd", "if="+fxfsRaw, "of="+outGPT, "bs=1M", fmt.Sprintf("seek=%d", fvmStartMiB), "conv=notrunc,sparse", "status=none"); err != nil {
		return fmt.Errorf("writing Fxfs to GPT: %w", err)
	}
	return nil
}
