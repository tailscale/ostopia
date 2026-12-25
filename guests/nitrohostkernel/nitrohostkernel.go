// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package nitrohostkernel builds the host Linux kernel .deb for Nitro Sandbox
// CI hosts inside an ubuntu:24.04 container.
package nitrohostkernel

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
)

//go:embed build.sh
var buildScript []byte

const (
	// KernelVersion is the pinned Linux kernel version built for Nitro hosts.
	KernelVersion = "6.18.65"
	KernelSHA256  = "c92606f956f09dc50b5a0e2af9e86763fce27ada1647de97f8d1ac8cfc95801d"
	PatchBaseURL  = "https://github.com/amazonlinux/linux/commit"
	Arch          = "amd64"
	DebFilename   = "linux-image-" + KernelVersion + "-nitro_" + Arch + ".deb"
)

// Patches lists the pinned Amazon Linux Nitro Sandbox commits (<commit>:<sha256>)
// applied in order onto kernel.org KernelVersion.
var Patches = []string{
	"e0e7c40ff9bcfefa800d90e2760d755aa0f666bc:0c8592c292867db5e8a1707420c44f4f4502a861db0a08a183fafa9f36d6db75",
	"21c37907c9d9223e341e0ad38ef1f3ddb46c1fd1:7c77265a23a7b722710a312fb95cf81272fc02f0219c7cb13e0c58919307df8d",
	"fabfacbaed21f4dc5f100467286112ce1422fc6e:d1dc5a3ed8bbc8a7c68d419d23456774862c0c6d51592170e39fff349bf885e9",
	"aaf9e9a5a8b7a92fcb1b7737322f0fcc9fc06fb6:e8047426d6ad12225530c2ce163150bdb24632f47d94f7e9b4c17c29a9dbaeb0",
	"ba2b0c56903e5ca0595f85ee16b2f9a06920a17a:e6c35bf58d3e39b30cc4241770269fd5fcf94e94a1dca01f4c34ba471b3aa4aa",
	"c77d84789dc828ffafc450d8145b880aa03bef36:d69ff58e3788890ff3350f751d05e61fe125ac096d0c4131579ba56a750d80ac",
	"d3eaccd25e76815cda929e4047d8e0717b350173:0b5c9fab8f80c6531083d784780cdf079ad48d787d016fdb27fcc1af5ecfaa14",
	"471eb63ea154f5400b222eb06a391ad80d553c7c:f925a195e48df715df8812bcfbf80aec7662dc1d5ded399eeca0da76bcbf7434",
	"a68215bd01abd3827ab7518d4507735f05dff710:8f3004eff25c599e74e28f5f40c57029f433f9df168034472fcaeb80c0ecaf99",
	"79dee173de8473b66eb4ab79e4b8ae0311dd4c15:c5356f987469ff439d198795ec928de8db85fdea1c9fbe76410398d51e6e6dc2",
	"2a8f34a57c680a96ffbaf629ff4cf26dcb5c0f46:53463cb0987dad6dddaf02286f85e5f89af461824079d5336fcd7d46354be2c5",
	"01c891403a9e4bc377bd21c6ef92ca2662b6b118:caac387fec0b08d321a67d281e84b277f0904478b3eff3af24120737d5129354",
}

type builder struct{}

// New returns the builder for the Nitro Sandbox host kernel .deb package.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec {
	return image.Spec{OS: "hostkernel", Distro: "nitro", Version: "6.18", Arch: Arch}
}

func (builder) Aliases() []string { return []string{"nitrohostkernel", "nitro-host-kernel"} }
func (builder) Desc() string      { return "Nitro Sandbox host kernel .deb (" + KernelVersion + ")" }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	var minted *ostopia.VersionDir

	b.Target("build", &buildy.Target{
		Desc:      "Build Nitro Sandbox host kernel .deb in Docker",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, (builder{}).Spec())
			if err != nil {
				return err
			}
			verWithKernel := vd.Version + "-" + KernelVersion
			newDir := filepath.Join(filepath.Dir(vd.Dir), verWithKernel)
			if err := os.Rename(vd.Dir, newDir); err != nil {
				return err
			}
			vd.Dir = newDir
			vd.Version = verWithKernel
			minted = vd

			scriptDir, err := os.MkdirTemp("", "nitrokernel-script-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(scriptDir)
			if err := os.WriteFile(filepath.Join(scriptDir, "build.sh"), buildScript, 0755); err != nil {
				return err
			}

			tc.Logf("building Nitro host kernel %s into %s", KernelVersion, vd.Dir)
			return tc.Command(ctx, "docker", "run", "--rm", "--platform", "linux/"+Arch,
				"-e", "DEB_ARCH="+Arch,
				"-e", "DEB="+DebFilename,
				"-e", "KERNEL_VERSION="+KernelVersion,
				"-e", "KERNEL_SHA256="+KernelSHA256,
				"-e", "AL_COMMIT="+PatchBaseURL,
				"-e", "PATCHES="+strings.Join(Patches, " "),
				"-e", "VERSION="+vd.Version,
				"-e", "TIMESTAMP="+vd.Timestamp,
				"-e", "GIT_HASH="+vd.GitHash,
				"-e", "BUILD_URL="+os.Getenv("BUILDKITE_BUILD_URL"),
				"-e", fmt.Sprintf("HOST_UID=%d", os.Getuid()),
				"-e", fmt.Sprintf("HOST_GID=%d", os.Getgid()),
				"-v", scriptDir+":/scripts:ro",
				"-v", vd.Dir+":/output",
				"ubuntu:24.04", "/scripts/build.sh", "/output")
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      "Build and upload Nitro host kernel .deb and manifest.json to S3",
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built nitro-host-kernel version dir available")
			}
			if cfg.S3Bucket == "" {
				return errors.New("S3Bucket is required to push nitrohostkernel")
			}
			cli, err := ostopia.NewS3Client(ctx, cfg.S3Region)
			if err != nil {
				return err
			}
			prefix := minted.S3Prefix()
			for _, f := range []string{DebFilename, "manifest.json"} {
				key := prefix + "/" + f
				tc.Logf("uploading s3://%s/%s", cfg.S3Bucket, key)
				if err := ostopia.UploadS3File(ctx, cli, cfg.S3Bucket, key, filepath.Join(minted.Dir, f), cfg.S3KMSKey, ""); err != nil {
					return err
				}
			}
			sum, err := sha256OfFile(filepath.Join(minted.Dir, DebFilename))
			if err != nil {
				return err
			}
			tc.Logf("key: %s/%s\nsha256: %s", prefix, DebFilename, sum)
			return nil
		},
	})

	return nil
}

func sha256OfFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
