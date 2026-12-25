// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/tailscale/ostopia/buildy"
)

// CIGocacher returns the component that builds tailscale.com/cmd/cigocacher
// for the target architecture and installs it at /home/ubuntu/bin/cigocacher
// with GOCACHEPROG in /etc/environment.
func CIGocacher() Component {
	return NewBinaryComponent(BinarySpec{
		ComponentName: "cigocacher",
		Desc:          "Build cigocacher binary (GOCACHEPROG client)",
		GuestPath:     "/home/ubuntu/bin/cigocacher",
		UID:           GuestUbuntuUID,
		GID:           GuestUbuntuGID,
		EnvLine:       `GOCACHEPROG="/home/ubuntu/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"`,
		Build: func(ctx context.Context, env *Env, tc *buildy.TargetContext, outPath string) error {
			cmd := exec.CommandContext(ctx, env.Config.GoBin, "build", "-buildvcs=false", "-o", outPath, "tailscale.com/cmd/cigocacher")
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+env.Spec.Arch, "CGO_ENABLED=0")
			return tc.RunCmd(ctx, cmd)
		},
	})
}

// GoModFS returns the component that installs github.com/tailscale/gomodfs at
// /usr/local/bin/gomodfs. If version is empty, it builds from the caller's
// module graph; otherwise it runs "go install ...@version".
func GoModFS(version string) Component {
	return NewBinaryComponent(BinarySpec{
		ComponentName: "gomodfs",
		Desc:          "Build gomodfs FUSE/NFS Go module cache binary",
		GuestPath:     "/usr/local/bin/gomodfs",
		UID:           0,
		GID:           0,
		Build: func(ctx context.Context, env *Env, tc *buildy.TargetContext, outPath string) error {
			if version == "" {
				cmd := exec.CommandContext(ctx, env.Config.GoBin, "build", "-buildvcs=false", "-o", outPath, "github.com/tailscale/gomodfs/cmd/gomodfs")
				cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+env.Spec.Arch, "CGO_ENABLED=0")
				return tc.RunCmd(ctx, cmd)
			}
			return goInstallSingle(ctx, env, tc, "github.com/tailscale/gomodfs/cmd/gomodfs@"+version, outPath)
		},
	})
}

// GoPickGo returns the component that installs github.com/bradfitz/gopickgo at
// /usr/local/bin/gopickgo with "go" and "gofmt" symlinked to it.
func GoPickGo(version string) Component {
	if version == "" {
		version = DefaultGoPickGoVersion
	}
	return NewBinaryComponent(BinarySpec{
		ComponentName: "gopickgo",
		Desc:          "Build gopickgo (go/gofmt toolchain wrapper)",
		GuestPath:     "/usr/local/bin/gopickgo",
		UID:           0,
		GID:           0,
		Symlinks:      []string{"go", "gofmt"},
		Build: func(ctx context.Context, env *Env, tc *buildy.TargetContext, outPath string) error {
			return goInstallSingle(ctx, env, tc, "github.com/bradfitz/gopickgo@"+version, outPath)
		},
	})
}

func goInstallSingle(ctx context.Context, env *Env, tc *buildy.TargetContext, pkgAtVer, outPath string) error {
	tmpDir, err := os.MkdirTemp("", "ostopia-goinstall-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	cmd := exec.CommandContext(ctx, env.Config.GoBin, "install", pkgAtVer)
	cmd.Env = append(os.Environ(), "GOBIN="+tmpDir, "GOOS=linux", "GOARCH="+env.Spec.Arch, "CGO_ENABLED=0")
	if err := tc.RunCmd(ctx, cmd); err != nil {
		return err
	}
	var found string
	_ = filepath.WalkDir(tmpDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found = p
		}
		return nil
	})
	if found == "" {
		return os.ErrNotExist
	}
	return copyFileSimple(found, outPath)
}
