// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package macos implements OStopia builders for Apple Silicon macOS guest VM
// images backed by Tart OCI pulls and the mantsana Virtualization.framework
// backend.
//
// Because macOS images are subject to Apple's EULA, they are never published
// to public GHCR by GitHub Actions; they are built and stored locally (or in
// private registries/S3).
package macos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/tartoci"
)

const (
	// sequoiaTartRef is the pinned Cirrus Labs macOS 15 (Sequoia) base Tart
	// OCI image (raw disk format, admin/admin, Homebrew + CLT + SSH).
	sequoiaTartRef = "ghcr.io/cirruslabs/macos-sequoia-base@sha256:9221c8e58f8c16d20571fd17ea6ede7655cfb0256a9a5efc947bf81280949738"

	// tahoeTartRef is the pinned Cirrus Labs macOS 26 (Tahoe) base Tart OCI
	// image (raw disk format, admin/admin, Homebrew + CLT + SSH).
	tahoeTartRef = "ghcr.io/cirruslabs/macos-tahoe-base@sha256:f747a1980f560701c3f91ea5559371df4d12d2ff78a4b0bf34ba2d48135bb51a"

	// goldenGateTartRef is the pinned Cirrus Labs macOS 27 (Golden Gate) base
	// Tart OCI image (ASIF disk format, admin/admin, Homebrew + CLT + SSH).
	goldenGateTartRef = "ghcr.io/cirruslabs/macos-golden-gate-base@sha256:c0d35e8553bbf76548ee27eaf7399b87520ce9774c21d1872cfac3c41dee79f6"

	// asifDiskFile is the filename used inside cache and work dirs when a Tart
	// OCI image declares diskFormat "asif".
	asifDiskFile = "disk.asif"

	// qcow2DiskFile is the cluster-compressed zstd QCOW2 filename emitted into
	// built macOS version directories.
	qcow2DiskFile = "disk.qcow2"
)

// Builder builds a macOS arm64 VM image from a Tart OCI image pull.
type Builder struct {
	spec    image.Spec
	aliases []string
	desc    string
	tartRef string
}

// NewSequoia returns the builder for macOS 15 (Sequoia) arm64.
func NewSequoia() ostopia.Builder {
	return &Builder{
		spec:    image.Spec{OS: "macos", Version: "15", Arch: "arm64"},
		aliases: []string{"macos-15", "macos-sequoia", "sequoia"},
		desc:    "macOS 15 (Sequoia)",
		tartRef: sequoiaTartRef,
	}
}

// NewTahoe returns the builder for macOS 26 (Tahoe) arm64.
func NewTahoe() ostopia.Builder {
	return &Builder{
		spec:    image.Spec{OS: "macos", Version: "26", Arch: "arm64"},
		aliases: []string{"macos", "macos-26", "macos-tahoe", "tahoe"},
		desc:    "macOS 26 (Tahoe)",
		tartRef: tahoeTartRef,
	}
}

// NewGoldenGate returns the builder for macOS 27 (Golden Gate) arm64.
func NewGoldenGate() ostopia.Builder {
	return &Builder{
		spec:    image.Spec{OS: "macos", Version: "27", Arch: "arm64"},
		aliases: []string{"macos-27", "macos-golden-gate", "macos-goldengate", "golden-gate", "goldengate"},
		desc:    "macOS 27 (Golden Gate)",
		tartRef: goldenGateTartRef,
	}
}

// Spec implements [ostopia.Builder].
func (mb *Builder) Spec() image.Spec { return mb.spec }

// Aliases implements [ostopia.Builder].
func (mb *Builder) Aliases() []string { return mb.aliases }

// Desc implements [ostopia.Builder].
func (mb *Builder) Desc() string { return mb.desc }

// Register implements [ostopia.Builder].
func (mb *Builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	refStr := cfg.ExtraOr("tart-ref", mb.tartRef)
	customDir := cfg.ExtraOr("tart-dir", "")
	cacheDir := filepath.Join(cfg.CacheRoot, "macos-image", mb.spec.Version)
	sourceDir := cacheDir
	if customDir != "" {
		sourceDir = customDir
	}

	manifest := ostopia.ManifestSpec{
		Spec:       mb.spec,
		Hypervisor: image.HypervisorTart,
		DiskFile:   qcow2DiskFile,
	}

	var minted *ostopia.VersionDir

	b.Target("download", &buildy.Target{
		Desc:      "Pull base macOS Tart OCI image via tartoci",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if customDir != "" {
				tc.Logf("using caller-supplied Tart VM directory %s", customDir)
				_, _, err := verifyTartDir(customDir)
				return err
			}
			ref, err := tartoci.ParseRef(refStr)
			if err != nil {
				return fmt.Errorf("parsing Tart OCI ref %q: %w", refStr, err)
			}
			return downloadTartImage(ctx, tc, ref, cacheDir)
		},
	})

	b.Target("build", &buildy.Target{
		Desc:      fmt.Sprintf("Build %s image into a fresh version dir", mb.spec.ID()),
		Deps:      []string{"download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			diskSrc, diskFormat, err := verifyTartDir(sourceDir)
			if err != nil {
				return err
			}
			vd, err := ostopia.MintVersionDir(cfg, mb.spec)
			if err != nil {
				return err
			}
			minted = vd
			tc.Logf("building %s image into %s", mb.spec.ID(), vd.Dir)

			nvramSrc, err := findNVRAMFile(sourceDir)
			if err != nil {
				return err
			}

			// Stage a writable working copy on the same volume as vd.Dir so
			// APFS cp -c cloning is instantaneous.
			workDir, err := os.MkdirTemp(filepath.Dir(vd.Dir), "."+mb.spec.ID()+"-work-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(workDir)

			workDiskName := tartoci.DiskFile
			if diskFormat == "asif" {
				workDiskName = asifDiskFile
			}
			workDisk := filepath.Join(workDir, workDiskName)
			workNVRAM := filepath.Join(workDir, tartoci.NVRAMFile)
			workCfg := filepath.Join(workDir, tartoci.ConfigFile)

			copies := [][2]string{
				{filepath.Join(sourceDir, tartoci.ConfigFile), workCfg},
				{nvramSrc, workNVRAM},
				{diskSrc, workDisk},
			}
			for _, cp := range copies {
				tc.Logf("cloning %s...", filepath.Base(cp[1]))
				if err := cloneOrCopyFile(ctx, cp[0], cp[1]); err != nil {
					return fmt.Errorf("cloning %s: %w", filepath.Base(cp[1]), err)
				}
			}

			if cfg.ExtraOr("skip-provision", "") != "true" {
				tmpDir, err := os.MkdirTemp("", mb.spec.ID()+"-cacher-*")
				if err != nil {
					return err
				}
				defer os.RemoveAll(tmpDir)

				cacherBin := filepath.Join(tmpDir, "cigocacher")
				tc.Logf("cross-compiling cigocacher (darwin/arm64)...")
				if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherBin, "darwin", "arm64", ""); err != nil {
					return fmt.Errorf("cross-compiling cigocacher: %w", err)
				}
				if err := provisionMacOS(ctx, tc, mb.spec, workDir, cacherBin); err != nil {
					return err
				}
			}

			outQCOW2 := filepath.Join(vd.Dir, qcow2DiskFile)
			if err := convertDiskToZstdQCOW2(ctx, tc, workDisk, diskFormat, outQCOW2); err != nil {
				return err
			}
			if err := cloneOrCopyFile(ctx, workNVRAM, filepath.Join(vd.Dir, tartoci.NVRAMFile)); err != nil {
				return fmt.Errorf("copying %s: %w", tartoci.NVRAMFile, err)
			}
			cfgBytes, err := os.ReadFile(workCfg)
			if err != nil {
				return err
			}
			rawCfg, err := rewriteDiskFormatRaw(cfgBytes)
			if err != nil {
				return fmt.Errorf("rewriting Tart config diskFormat to raw: %w", err)
			}
			if err := writeFileAtomic(filepath.Join(vd.Dir, tartoci.ConfigFile), rawCfg, 0o644); err != nil {
				return err
			}

			_, err = ostopia.WriteManifest(vd, manifest)
			return err
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      fmt.Sprintf("Build and upload %s image to S3", mb.spec.ID()),
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built version dir available to push")
			}
			uploadFiles := []string{qcow2DiskFile, tartoci.NVRAMFile, tartoci.ConfigFile}
			return ostopia.Publish(ctx, cfg, minted, manifest, uploadFiles, tc.Logf)
		},
	})

	return nil
}

// convertDiskToZstdQCOW2 converts a provisioned macOS disk (either raw or
// Apple Sparse Image Format) directly into a cluster-compressed zstd QCOW2
// file. For ASIF images on macOS, it attaches the ASIF container read-only via
// diskutil and streams the raw block device directly into qemu-img without
// writing an intermediate raw disk file.
func convertDiskToZstdQCOW2(ctx context.Context, tc *buildy.TargetContext, srcPath, diskFormat, outQCOW2 string) error {
	qemuImg := qemu.ResolveBin("qemu-img")
	t0 := time.Now()
	if diskFormat != "asif" {
		tc.Logf("converting raw disk to zstd %s...", filepath.Base(outQCOW2))
		if err := tc.Command(ctx, qemuImg, "convert", "-c", "-f", "raw", "-O", "qcow2",
			"-o", "cluster_size=65536,compression_type=zstd", srcPath, outQCOW2); err != nil {
			return fmt.Errorf("converting raw disk to zstd qcow2: %w", err)
		}
		tc.Logf("converted raw disk to zstd %s in %v", filepath.Base(outQCOW2), time.Since(t0).Round(time.Second))
		return nil
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("converting ASIF disk %s to qcow2 requires macOS (diskutil image attach)", srcPath)
	}

	tc.Logf("attaching ASIF disk read-only via diskutil for single-pass zstd QCOW2 conversion...")
	attachOut, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "image", "attach", "--readOnly", "--noMount", "--plist", srcPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("diskutil image attach %s: %w\n%s", srcPath, err, attachOut)
	}
	devEntry, err := extractDiskutilDevEntry(ctx, attachOut)
	if err != nil {
		return fmt.Errorf("parsing diskutil attach plist: %w\n%s", err, attachOut)
	}
	devBase := strings.TrimPrefix(devEntry, "/dev/")
	devNode := "/dev/" + devBase
	rdevNode := "/dev/r" + devBase
	defer func() {
		ejectCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = exec.CommandContext(ejectCtx, "/usr/sbin/diskutil", "eject", devNode).Run()
	}()

	tc.Logf("streaming %s -> zstd %s...", rdevNode, filepath.Base(outQCOW2))
	if err := tc.Command(ctx, qemuImg, "convert", "-c", "-f", "raw", "-O", "qcow2",
		"-o", "cluster_size=65536,compression_type=zstd", rdevNode, outQCOW2); err != nil {
		return fmt.Errorf("converting ASIF device %s to zstd qcow2: %w", rdevNode, err)
	}
	tc.Logf("converted ASIF disk to zstd %s in %v", filepath.Base(outQCOW2), time.Since(t0).Round(time.Second))
	return nil
}

func extractDiskutilDevEntry(ctx context.Context, plistXML []byte) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "system-entities.0.dev-entry", "raw", "-")
	cmd.Stdin = bytes.NewReader(plistXML)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("plutil: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	dev := strings.TrimSpace(string(out))
	if dev == "" {
		return "", errors.New("empty dev-entry in diskutil attach plist")
	}
	return dev, nil
}

// downloadTartImage pulls a Tart OCI image into cacheDir. Raw disk images use
// tartoci.Download directly; ASIF disk images (such as macOS 27 Golden Gate)
// are downloaded chunk-by-chunk with resume support into disk.asif so the
// build target can provision directly on ASIF and convert to zstd QCOW2 in a
// single pass.
func downloadTartImage(ctx context.Context, tc *buildy.TargetContext, ref tartoci.Ref, cacheDir string) error {
	if _, err := os.Stat(filepath.Join(cacheDir, tartoci.ConfigFile)); err == nil {
		tc.Logf("cached Tart image %s is already complete", cacheDir)
		return nil
	}

	im, err := tartoci.Open(ctx, ref)
	if err != nil {
		return err
	}
	cfg, cfgJSON, err := im.Config(ctx)
	if err != nil {
		return err
	}
	if cfg.DiskFormat == "" || cfg.DiskFormat == "raw" {
		tc.Logf("pulling %s -> %s", ref, cacheDir)
		err := tartoci.Download(ctx, ref, cacheDir, tartoci.Options{
			Logf: tc.Logf,
		})
		if errors.Is(err, tartoci.ErrComplete) {
			tc.Logf("cached Tart image %s is already complete", cacheDir)
			return nil
		}
		return err
	}
	if cfg.DiskFormat != "asif" {
		return fmt.Errorf("unsupported Tart disk format %q (expected raw or asif)", cfg.DiskFormat)
	}
	return downloadASIFTartImage(ctx, tc, im, cfgJSON, cacheDir)
}

func downloadASIFTartImage(ctx context.Context, tc *buildy.TargetContext, im *tartoci.Image, cfgJSON []byte, cacheDir string) error {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}

	tc.Logf("%s (%s): %d ASIF disk chunks, %.1f GB uncompressed, %.1f GB to download",
		im.Ref, im.ManifestDigest[:min(19, len(im.ManifestDigest))],
		len(im.Chunks), float64(im.DiskSize)/1e9, float64(im.CompressedSize)/1e9)

	nvram, err := im.NVRAM(ctx)
	if err != nil {
		return fmt.Errorf("downloading NVRAM: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(cacheDir, tartoci.NVRAMFile), nvram, 0o644); err != nil {
		return err
	}

	const progressName = ".asif-download-progress"
	progressPath := filepath.Join(cacheDir, progressName)
	asifPath := filepath.Join(cacheDir, asifDiskFile)

	done := map[int]bool{}
	resume := false
	if b, err := os.ReadFile(progressPath); err == nil {
		if parsed, ok := parseASIFProgress(b, im.ManifestDigest); ok && len(parsed) > 0 {
			done = parsed
			resume = true
		} else {
			tc.Logf("existing ASIF download is of a different image; starting over")
		}
	}

	flags := os.O_RDWR | os.O_CREATE
	if !resume {
		flags |= os.O_TRUNC
		if err := writeFileAtomic(progressPath, formatASIFProgress(im.ManifestDigest, done), 0o644); err != nil {
			return err
		}
	}
	asifFile, err := os.OpenFile(asifPath, flags, 0o644)
	if err != nil {
		return err
	}
	asifOpen := true
	defer func() {
		if asifOpen {
			asifFile.Close()
		}
	}()
	if !resume {
		if err := asifFile.Truncate(im.DiskSize); err != nil {
			return err
		}
	} else {
		tc.Logf("resuming ASIF download: %d of %d chunks already done", len(done), len(im.Chunks))
	}

	t0 := time.Now()
	skip := maps.Clone(done)
	var mu sync.Mutex
	err = im.ReadDisk(ctx, tartoci.ReadOptions{
		Parallel: 8,
		Logf:     tc.Logf,
		Skip:     func(i int) bool { return skip[i] },
		Done: func(i int) error {
			if err := asifFile.Sync(); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			done[i] = true
			return writeFileAtomic(progressPath, formatASIFProgress(im.ManifestDigest, done), 0o644)
		},
	}, func(off int64, b []byte) error {
		return writeSparseNonZero(asifFile, b, off)
	})
	if err != nil {
		return fmt.Errorf("%w (rerun the same command to resume)", err)
	}
	asifOpen = false
	if err := asifFile.Close(); err != nil {
		return err
	}
	tc.Logf("downloaded %s in %v", asifDiskFile, time.Since(t0).Round(time.Second))

	if err := writeFileAtomic(filepath.Join(cacheDir, tartoci.ManifestFile), im.RawManifest, 0o644); err != nil {
		return err
	}
	// Write config.json last so its presence marks the cached directory complete.
	if err := writeFileAtomic(filepath.Join(cacheDir, tartoci.ConfigFile), cfgJSON, 0o644); err != nil {
		return err
	}
	_ = os.Remove(progressPath)
	return nil
}

// rewriteDiskFormatRaw sets "diskFormat" to "raw" in a Tart config.json payload
// while preserving all other fields verbatim.
func rewriteDiskFormatRaw(cfgJSON []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(cfgJSON, &m); err != nil {
		return nil, err
	}
	m["diskFormat"] = "raw"
	return json.Marshal(m)
}

var zeroPage [4096]byte

func writeSparseNonZero(w io.WriterAt, b []byte, off int64) error {
	for len(b) > 0 {
		n := min(len(b), len(zeroPage))
		chunk := b[:n]
		if !bytes.Equal(chunk, zeroPage[:n]) {
			if _, err := w.WriteAt(chunk, off); err != nil {
				return err
			}
		}
		b = b[n:]
		off += int64(n)
	}
	return nil
}

func formatASIFProgress(digest string, done map[int]bool) []byte {
	var sb strings.Builder
	sb.WriteString(digest)
	sb.WriteByte('\n')
	indices := make([]int, 0, len(done))
	for i := range done {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	for _, i := range indices {
		sb.WriteString(strconv.Itoa(i))
		sb.WriteByte('\n')
	}
	return []byte(sb.String())
}

func parseASIFProgress(b []byte, wantDigest string) (map[int]bool, bool) {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 || lines[0] != wantDigest {
		return nil, false
	}
	done := make(map[int]bool, len(lines)-1)
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		i, err := strconv.Atoi(line)
		if err != nil {
			return nil, false
		}
		done[i] = true
	}
	return done, true
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// verifyTartDir validates dir as a Tart VM source directory and returns the
// disk image path and normalized format ("raw" or "asif").
func verifyTartDir(dir string) (diskPath, diskFormat string, err error) {
	cfgPath := filepath.Join(dir, tartoci.ConfigFile)
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", "", fmt.Errorf("reading %s in Tart VM directory %s: %w", tartoci.ConfigFile, dir, err)
	}
	cfg, err := tartoci.ParseConfig(cfgBytes)
	if err != nil {
		return "", "", fmt.Errorf("parsing %s: %w", cfgPath, err)
	}
	diskFormat = cfg.DiskFormat
	if diskFormat == "" {
		diskFormat = "raw"
	}
	if diskFormat != "raw" && diskFormat != "asif" {
		return "", "", fmt.Errorf("unsupported disk format %q in %s", diskFormat, cfgPath)
	}
	diskNames := []string{tartoci.DiskFile}
	if diskFormat == "asif" {
		diskNames = []string{asifDiskFile, tartoci.DiskFile}
	}
	for _, name := range diskNames {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			diskPath = p
			break
		}
	}
	if diskPath == "" {
		return "", "", fmt.Errorf("missing disk image (%v) in Tart VM directory %s", diskNames, dir)
	}
	if _, err := findNVRAMFile(dir); err != nil {
		return "", "", err
	}
	return diskPath, diskFormat, nil
}

func findNVRAMFile(dir string) (string, error) {
	for _, name := range []string{tartoci.NVRAMFile, "nvram.bin"} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("missing %s (or nvram.bin) in Tart VM directory %s", tartoci.NVRAMFile, dir)
}

// cloneOrCopyFile copies src to dst, preferring an APFS copy-on-write clone on
// macOS so multi-gigabyte sparse disk copies are instantaneous.
func cloneOrCopyFile(ctx context.Context, src, dst string) error {
	if runtime.GOOS == "darwin" {
		if err := exec.CommandContext(ctx, "cp", "-c", src, dst).Run(); err == nil {
			return nil
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
