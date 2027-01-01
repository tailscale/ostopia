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
	// Tart OCI image (ASIF disk format converted to sparse raw on macOS,
	// admin/admin, Homebrew + CLT + SSH).
	goldenGateTartRef = "ghcr.io/cirruslabs/macos-golden-gate-base@sha256:c0d35e8553bbf76548ee27eaf7399b87520ce9774c21d1872cfac3c41dee79f6"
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
		DiskFile:   tartoci.DiskFile,
	}

	var minted *ostopia.VersionDir

	b.Target("download", &buildy.Target{
		Desc:      "Pull base macOS Tart OCI image via tartoci",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if customDir != "" {
				tc.Logf("using caller-supplied Tart VM directory %s", customDir)
				return verifyTartDir(customDir)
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
			if err := verifyTartDir(sourceDir); err != nil {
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
			copies := [][2]string{
				{filepath.Join(sourceDir, tartoci.ConfigFile), filepath.Join(vd.Dir, tartoci.ConfigFile)},
				{nvramSrc, filepath.Join(vd.Dir, tartoci.NVRAMFile)},
				{filepath.Join(sourceDir, tartoci.DiskFile), filepath.Join(vd.Dir, tartoci.DiskFile)},
			}
			for _, cp := range copies {
				tc.Logf("copying %s...", filepath.Base(cp[1]))
				if err := cloneOrCopyFile(ctx, cp[0], cp[1]); err != nil {
					return fmt.Errorf("copying %s: %w", filepath.Base(cp[1]), err)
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
				if err := provisionMacOS(ctx, tc, mb.spec, vd.Dir, cacherBin); err != nil {
					return err
				}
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
			uploadFiles := []string{tartoci.DiskFile, tartoci.NVRAMFile, tartoci.ConfigFile}
			return ostopia.Publish(ctx, cfg, minted, manifest, uploadFiles, tc.Logf)
		},
	})

	return nil
}

// downloadTartImage pulls a Tart OCI image into cacheDir. Raw disk images use
// tartoci.Download directly; ASIF disk images (such as macOS 27 Golden Gate)
// are downloaded chunk-by-chunk with resume support and converted to a sparse
// raw disk.img via macOS diskutil so mantsana and guestbd can serve them over
// NBD.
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
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("downloading ASIF Tart image %s requires macOS (diskutil image create from --format RAW); pass --extra=tart-dir=... with a pre-converted raw image", im.Ref)
	}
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
	asifPath := filepath.Join(cacheDir, "disk.asif")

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
	tc.Logf("downloaded disk.asif in %v; converting ASIF to sparse raw disk.img via diskutil...", time.Since(t0).Round(time.Second))

	rawTmp := filepath.Join(cacheDir, "disk.raw.img")
	_ = os.Remove(rawTmp)
	tConv := time.Now()
	if err := tc.Command(ctx, "/usr/sbin/diskutil", "image", "create", "from", "--format", "RAW", asifPath, rawTmp); err != nil {
		_ = os.Remove(rawTmp)
		return fmt.Errorf("converting ASIF to raw disk.img: %w", err)
	}
	if err := os.Rename(rawTmp, filepath.Join(cacheDir, tartoci.DiskFile)); err != nil {
		return err
	}
	tc.Logf("converted ASIF to sparse raw disk.img in %v", time.Since(tConv).Round(time.Second))

	rawCfgJSON, err := rewriteDiskFormatRaw(cfgJSON)
	if err != nil {
		return fmt.Errorf("rewriting Tart config diskFormat to raw: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(cacheDir, tartoci.ManifestFile), im.RawManifest, 0o644); err != nil {
		return err
	}
	// Write config.json last so its presence marks the cached directory complete.
	if err := writeFileAtomic(filepath.Join(cacheDir, tartoci.ConfigFile), rawCfgJSON, 0o644); err != nil {
		return err
	}
	_ = os.Remove(asifPath)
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

func verifyTartDir(dir string) error {
	for _, name := range []string{tartoci.ConfigFile, tartoci.DiskFile} {
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("missing %s in Tart VM directory %s: %w", name, dir, err)
		}
		if st.IsDir() {
			return fmt.Errorf("%s is a directory, want file", p)
		}
	}
	_, err := findNVRAMFile(dir)
	return err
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
// macOS so multi-gigabyte sparse disk.img copies are instantaneous.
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
