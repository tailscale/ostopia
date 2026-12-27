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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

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
			tc.Logf("pulling %s -> %s", refStr, cacheDir)
			err = tartoci.Download(ctx, ref, cacheDir, tartoci.Options{
				Logf: tc.Logf,
			})
			if errors.Is(err, tartoci.ErrComplete) {
				tc.Logf("cached Tart image %s is already complete", cacheDir)
				return nil
			}
			return err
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
