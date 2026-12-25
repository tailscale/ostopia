// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tailscale/ostopia/buildy"
)

// NixConfig configures the Nix squashfs Ubuntu component.
// Callers supply RepoRoot (containing shell.nix) and InputFiles (globs
// relative to RepoRoot that invalidate the cached squashfs).
type NixConfig struct {
	RepoRoot     string   // repository root containing shell.nix
	NixVersion   string   // defaults to DefaultNixVersion
	InputFiles   []string // globs relative to RepoRoot, e.g. shell.nix, flake.lock, nix/*
	HostStoreDir string   // defaults to <CacheRoot>/nix-store-<arch>
}

// Nix returns the component that evaluates a repo's shell.nix in a container,
// packs the closure into nix.sqfs, caches it in S3, mounts/extracts home files,
// wires the boot-time squashfs+overlayfs mount into /etc/fstab, and configures
// /etc/nix/nix.conf to use /var/tmp/nix-builds on plain ext4.
func Nix(cfg NixConfig) Component {
	return &nixComponent{cfg: cfg}
}

type nixComponent struct {
	cfg      NixConfig
	sqfsPath string
}

func (c *nixComponent) Name() string { return "nix" }

func (c *nixComponent) Register(b *buildy.Build, env *Env) (string, error) {
	nixVer := c.cfg.NixVersion
	if nixVer == "" {
		nixVer = DefaultNixVersion
	}
	arch := env.Spec.Arch
	if arch == "" {
		arch = "amd64"
	}
	hostStore := c.cfg.HostStoreDir
	if hostStore == "" {
		hostStore = filepath.Join(env.Config.CacheRoot, "nix-store-"+arch)
	}
	c.sqfsPath = filepath.Join(env.ComponentsDir, "nix.sqfs")
	nixEnvImg := "ostopia-nixenv-" + arch + ":latest"

	if b.Lookup("build-nixenv") == nil {
		b.Target("build-nixenv", &buildy.Target{
			Desc: "Build lightweight Docker container for Nix closure builds",
			Inputs: buildy.Inputs{
				DockerContext: map[string]buildy.ContextSource{
					"Dockerfile": buildy.EmbedFileSource(assetsFS, "assets/Dockerfile.nixenv"),
				},
				HashFunc: func(_ context.Context, w io.Writer) error {
					_, err := fmt.Fprintf(w, "arch=%s\n", arch)
					return err
				},
			},
			Output: buildy.DockerOutput(nixEnvImg),
			Run: func(ctx context.Context, tc *buildy.TargetContext) error {
				return tc.Command(ctx, "docker", "buildx", "build", "-q",
					"--platform", "linux/"+arch,
					"--tag", nixEnvImg, "--load", tc.DockerContextDir)
			},
		})
	}

	inputGlobs := make([]string, 0, len(c.cfg.InputFiles))
	for _, f := range c.cfg.InputFiles {
		if filepath.IsAbs(f) {
			inputGlobs = append(inputGlobs, f)
		} else {
			inputGlobs = append(inputGlobs, filepath.Join(c.cfg.RepoRoot, f))
		}
	}

	var cache buildy.Cache
	if env.Config.S3Bucket != "" {
		keyPrefix := "cache/component-nix"
		if arch != "amd64" {
			keyPrefix += "-" + arch
		}
		cache = buildy.NewS3Cache(buildy.S3CacheConfig{
			Bucket:    env.Config.S3Bucket,
			Region:    env.Config.S3Region,
			KeyPrefix: keyPrefix,
			KeySuffix: ".sqfs",
			LocalFile: c.sqfsPath,
			KMSKeyID:  env.Config.S3KMSKey,
		})
	}

	targetName := "component-nix"
	b.Target(targetName, &buildy.Target{
		Desc: "Build Nix shell closure squashfs (/nix.sqfs)",
		Deps: []string{"build-nixenv"},
		Inputs: buildy.Inputs{
			Files: inputGlobs,
			Embed: []buildy.EmbedInput{{
				FS:    assetsFS,
				Paths: []string{"assets/component-nix.sh"},
			}},
			HashFunc: func(_ context.Context, w io.Writer) error {
				_, err := fmt.Fprintf(w, "nix_version=%s arch=%s\n", nixVer, arch)
				return err
			},
		},
		Output: buildy.FileOutput(c.sqfsPath),
		Cache:  cache,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := os.MkdirAll(env.ComponentsDir, 0755); err != nil {
				return err
			}
			if err := os.MkdirAll(hostStore, 0755); err != nil {
				return err
			}
			nixtarBin := filepath.Join(env.ComponentsDir, "nixtar")
			defer os.Remove(nixtarBin)

			buildCmd := exec.CommandContext(ctx, env.Config.GoBin, "build", "-buildvcs=false", "-o", nixtarBin,
				"github.com/tailscale/ostopia/guests/ubuntu/nixtar")
			buildCmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
			if err := tc.RunCmd(ctx, buildCmd); err != nil {
				return err
			}

			scriptsDir, err := extractAssetsToTemp([]string{"assets/component-nix.sh"})
			if err != nil {
				return err
			}
			defer os.RemoveAll(scriptsDir)

			return tc.Command(ctx, "docker", "run", "--rm", "--privileged",
				"--platform", "linux/"+arch,
				"-e", "NIX_VERSION="+nixVer,
				"-e", fmt.Sprintf("HOST_UID=%d", os.Getuid()),
				"-e", fmt.Sprintf("HOST_GID=%d", os.Getgid()),
				"-v", c.cfg.RepoRoot+":/repo:ro",
				"-v", hostStore+":/nix",
				"-v", env.ComponentsDir+":/output",
				"-v", scriptsDir+":/scripts:ro",
				nixEnvImg,
				"/bin/bash", "/scripts/component-nix.sh")
		},
	})
	return targetName, nil
}

func (c *nixComponent) Extract(ctx context.Context, _ *Env, tc *buildy.TargetContext, mnt string) error {
	if err := tc.Command(ctx, "sudo", "cp", c.sqfsPath, filepath.Join(mnt, "nix.sqfs")); err != nil {
		return err
	}
	nixMnt, err := os.MkdirTemp("", "ostopia-nix-sqfs-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = exec.Command("sudo", "umount", nixMnt).Run()
		_ = os.Remove(nixMnt)
	}()
	if err := tc.Command(ctx, "sudo", "mount", "-o", "loop,ro", c.sqfsPath, nixMnt); err != nil {
		return err
	}
	return tc.Command(ctx, "sudo", "cp", "-a", filepath.Join(nixMnt, "home", "."), filepath.Join(mnt, "home"))
}

func (c *nixComponent) Finalize(ctx context.Context, _ *Env, tc *buildy.TargetContext, mnt string) error {
	for _, rel := range []string{"nix.lower", "nix.upper/upper", "nix.upper/work", "etc/nix", "var/tmp/nix-builds"} {
		if err := tc.Command(ctx, "sudo", "mkdir", "-p", filepath.Join(mnt, rel)); err != nil {
			return err
		}
	}
	uidGid := fmt.Sprintf("%d:%d", GuestUbuntuUID, GuestUbuntuGID)
	if err := tc.Command(ctx, "sudo", "chown", uidGid, filepath.Join(mnt, "var/tmp/nix-builds")); err != nil {
		return err
	}
	// Put Nix's build directory on plain ext4 rather than /nix (overlayfs) to
	// avoid overlay write overhead and file-handle errors during VM builds.
	if err := sudoWriteFile(ctx, tc, filepath.Join(mnt, "etc/nix/nix.conf"), "build-dir = /var/tmp/nix-builds\n", "", 0644); err != nil {
		return err
	}

	fstab := filepath.Join(mnt, "etc", "fstab")
	existing, _ := os.ReadFile(fstab)
	if strings.Contains(string(existing), "/nix.sqfs") {
		return nil
	}
	entry := `# Nix store: read-only squashfs with writable ext4 overlay.
/nix.sqfs   /nix.lower  squashfs  loop,ro,nodev  0 0
overlay     /nix        overlay   lowerdir=/nix.lower/nix,upperdir=/nix.upper/upper,workdir=/nix.upper/work,x-systemd.requires-mounts-for=/nix.lower  0 0
`
	return sudoAppendFile(ctx, tc, fstab, entry)
}
