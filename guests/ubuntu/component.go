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

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
)

// Env provides shared paths, target image spec, and deployment config to
// Ubuntu [Component] implementations.
type Env struct {
	Spec          image.Spec
	Config        ostopia.Config
	WorkDir       string // working dir for intermediate outputs (kernel, rootfs.ext4)
	ComponentsDir string // dir for component binaries, state, and staging
}

// Component is a modular, pluggable piece of an Ubuntu guest rootfs.
// Both generic components (CIGocacher, GoModFS, GoPickGo, GoSDK, GHRunner) and
// caller-configured repo cache components (Nix, Terraform, PNPMCache, ToolCache)
// implement Component and are registered dynamically via [Builder.AddComponent].
type Component interface {
	// Name is the short component name (e.g. "ghrunner", "pnpmcache", "nix").
	// Its buildy target is named "component-" + Name.
	Name() string

	// Register adds this component's target (and any prerequisites) to b,
	// returning the name of the target that ext4-img should depend on.
	Register(b *buildy.Build, env *Env) (targetName string, err error)

	// Extract copies the component's artifact into the loop-mounted ext4 rootfs
	// at mnt. Extract runs concurrently with rootfs-base and other components,
	// so each component must write only to disjoint paths.
	Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error

	// Finalize runs sequentially after rootfs-base and all Extract calls finish
	// (for /usr/local/bin installs, symlinks, fstab, /etc/nix, or /etc/environment).
	Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error
}

// DockerHomeSpec describes a component whose Stage callback populates
// <stagingDir>/rootfs/home/ubuntu/..., packed into a scratch Docker image owned
// by 1234:1234, cached in ECR by input hash, and extracted into ext4 via
// "docker export | tar xf - home/".
type DockerHomeSpec struct {
	ComponentName string
	Desc          string
	Deps          []string
	Inputs        buildy.Inputs
	Stage         func(ctx context.Context, env *Env, tc *buildy.TargetContext, stagingDir string) error
	FinalizeFn    func(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error
}

type dockerHomeComponent struct {
	spec DockerHomeSpec
}

// NewDockerHomeComponent wraps spec as a [Component].
func NewDockerHomeComponent(spec DockerHomeSpec) Component {
	return &dockerHomeComponent{spec: spec}
}

func (c *dockerHomeComponent) Name() string { return c.spec.ComponentName }

func (c *dockerHomeComponent) imageTag(env *Env) string {
	return fmt.Sprintf("ostopia-%s-component-%s:latest", env.Spec.ID(), c.spec.ComponentName)
}

func (c *dockerHomeComponent) Register(b *buildy.Build, env *Env) (string, error) {
	targetName := "component-" + c.spec.ComponentName
	img := c.imageTag(env)
	tagPrefix := targetName
	if env.Spec.Arch != "" && env.Spec.Arch != "amd64" {
		tagPrefix += "-" + env.Spec.Arch
	}
	var cache buildy.Cache
	if env.Config.ECRRepo != "" {
		cache = buildy.NewECRCache(buildy.ECRCacheConfig{
			ECRRepo:    env.Config.ECRRepo,
			AWSRegion:  env.Config.S3Region,
			LocalImage: img,
			TagPrefix:  tagPrefix,
			S3Bucket:   env.Config.S3Bucket,
			S3KMSKeyID: env.Config.S3KMSKey,
		})
	}
	b.Target(targetName, &buildy.Target{
		Desc:   c.spec.Desc,
		Deps:   c.spec.Deps,
		Inputs: c.spec.Inputs,
		Output: buildy.DockerOutput(img),
		Cache:  cache,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			staging := filepath.Join(env.ComponentsDir, c.spec.ComponentName+"-staging")
			if err := os.RemoveAll(staging); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(staging, "rootfs"), 0755); err != nil {
				return err
			}
			defer os.RemoveAll(staging)

			if err := c.spec.Stage(ctx, env, tc, staging); err != nil {
				return err
			}

			dockerfile := fmt.Sprintf("FROM scratch\nCOPY --chown=%d:%d rootfs/ /\n", GuestUbuntuUID, GuestUbuntuGID)
			cmd := exec.CommandContext(ctx, "docker", "build", "-q", "-t", img, "-f", "-", staging)
			cmd.Stdin = strings.NewReader(dockerfile)
			return tc.RunCmd(ctx, cmd)
		},
	})
	return targetName, nil
}

func (c *dockerHomeComponent) Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return dockerExportPaths(ctx, tc, c.imageTag(env), mnt, "home/")
}

func (c *dockerHomeComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	if c.spec.FinalizeFn != nil {
		return c.spec.FinalizeFn(ctx, env, tc, mnt)
	}
	return nil
}

func dockerExportPaths(ctx context.Context, tc *buildy.TargetContext, img, mnt string, paths ...string) error {
	cid, err := tc.CommandOutput(ctx, "docker", "create", img, "/nonexistent")
	if err != nil {
		return fmt.Errorf("docker create %s: %w", img, err)
	}
	defer func() {
		_ = exec.Command("docker", "rm", cid).Run()
	}()

	exportCmd := exec.CommandContext(ctx, "docker", "export", cid)
	tarArgs := append([]string{"tar", "xf", "-", "-C", mnt}, paths...)
	tarCmd := exec.CommandContext(ctx, "sudo", tarArgs...)

	pr, pw := io.Pipe()
	exportCmd.Stdout = pw
	exportCmd.Stderr = tc.Output()
	tarCmd.Stdin = pr
	tarCmd.Stdout = tc.Output()
	tarCmd.Stderr = tc.Output()

	if err := exportCmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		return err
	}
	if err := tarCmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		_ = exportCmd.Process.Kill()
		_ = exportCmd.Wait()
		return err
	}

	exportErr := make(chan error, 1)
	go func() {
		err := exportCmd.Wait()
		pw.CloseWithError(err)
		exportErr <- err
	}()

	tarErr := tarCmd.Wait()
	pr.Close()
	expErr := <-exportErr
	if expErr != nil {
		return fmt.Errorf("docker export %s: %w", img, expErr)
	}
	if tarErr != nil {
		return fmt.Errorf("tar extract %s: %w", img, tarErr)
	}
	return nil
}

// BinarySpec describes a fast-to-build standalone binary component installed
// into the rootfs during Finalize (cigocacher, gomodfs, gopickgo).
type BinarySpec struct {
	ComponentName string
	Desc          string
	GuestPath     string
	UID           int
	GID           int
	Symlinks      []string
	EnvLine       string
	Build         func(ctx context.Context, env *Env, tc *buildy.TargetContext, outPath string) error
}

type binaryComponent struct {
	spec BinarySpec
}

// NewBinaryComponent wraps spec as a [Component].
func NewBinaryComponent(spec BinarySpec) Component {
	return &binaryComponent{spec: spec}
}

func (c *binaryComponent) Name() string { return c.spec.ComponentName }

func (c *binaryComponent) hostBinPath(env *Env) string {
	return filepath.Join(env.ComponentsDir, c.spec.ComponentName)
}

func (c *binaryComponent) Register(b *buildy.Build, env *Env) (string, error) {
	targetName := "component-" + c.spec.ComponentName
	binPath := c.hostBinPath(env)
	b.Target(targetName, &buildy.Target{
		Desc:      c.spec.Desc,
		Output:    buildy.FileOutput(binPath),
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := os.MkdirAll(filepath.Dir(binPath), 0755); err != nil {
				return err
			}
			return c.spec.Build(ctx, env, tc, binPath)
		},
	})
	return targetName, nil
}

func (c *binaryComponent) Extract(context.Context, *Env, *buildy.TargetContext, string) error {
	return nil
}

func (c *binaryComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	dst := filepath.Join(mnt, strings.TrimPrefix(c.spec.GuestPath, "/"))
	dstDir := filepath.Dir(dst)
	uid := fmt.Sprintf("%d", c.spec.UID)
	gid := fmt.Sprintf("%d", c.spec.GID)

	if err := tc.Command(ctx, "sudo", "install", "-d", "-o", uid, "-g", gid, dstDir); err != nil {
		return err
	}
	if err := tc.Command(ctx, "sudo", "install", "-o", uid, "-g", gid, "-m", "0755", c.hostBinPath(env), dst); err != nil {
		return err
	}
	base := filepath.Base(dst)
	for _, sym := range c.spec.Symlinks {
		if err := tc.Command(ctx, "sudo", "ln", "-sf", base, filepath.Join(dstDir, sym)); err != nil {
			return err
		}
	}
	if c.spec.EnvLine != "" {
		envFile := filepath.Join(mnt, "etc", "environment")
		key, _, _ := strings.Cut(c.spec.EnvLine, "=")
		existing, _ := os.ReadFile(envFile)
		if !strings.Contains(string(existing), key+"=") {
			cmd := exec.CommandContext(ctx, "sudo", "tee", "-a", envFile)
			cmd.Stdin = strings.NewReader(c.spec.EnvLine + "\n")
			cmd.Stdout = io.Discard
			cmd.Stderr = tc.Output()
			if err := tc.RunCmd(ctx, cmd); err != nil {
				return err
			}
		}
	}
	return nil
}
