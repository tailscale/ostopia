// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package serenity builds a SerenityOS (x86_64) Multiboot1 + UEFI + QCOW2 image
// from a pinned upstream SerenityOS commit inside Docker, applying OStopia's
// modern VirtIO 1.0, MSI-X, MCFG, and HPET-less TSC/APIC patches and bundling
// the Dropbear SSH server port configured to autostart in both headless text
// mode (default CI) and graphical desktop mode (on-demand --gui / ostopia web).
package serenity

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"golang.org/x/crypto/ssh"
)

// CISSHKeyPair returns the deterministic ed25519 signer and OpenSSH
// authorized_keys line baked into OStopia's ephemeral SerenityOS test images.
//
// SerenityOS's Dropbear port disables password auth at compile time, so public
// key authentication is required for automated SSH.
func CISSHKeyPair() (ssh.Signer, string) {
	seed := sha256.Sum256([]byte("ostopia-ci-ephemeral-serenity-ssh-key-v1"))
	priv := ed25519.NewKeyFromSeed(seed[:])
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		panic("serenity: creating ed25519 SSH signer: " + err.Error())
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " ostopia-ci"
	return signer, pub
}

//go:embed Dockerfile.serenity
var dockerfile []byte

//go:embed patches/*.patch
var patchesFS embed.FS

const (
	serenityCommit = "6a3a84a2a3e28f4b0f8f1a78a4b0de9fadeddb01"
	serenitySHA256 = "56728c036d9214ec1e97d373500249221638785300efa0f2e28716c20022a538"
)

type builder struct{}

// New returns the builder for the SerenityOS amd64 guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec {
	return image.Spec{OS: "serenity", Version: "rolling", Arch: "amd64"}
}

func (builder) Aliases() []string {
	return []string{"serenity", "serenityos"}
}

func (builder) Desc() string {
	return "SerenityOS (" + serenityCommit[:8] + ")"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"docker"},
		Manifest: ostopia.ManifestSpec{
			Spec:          spec,
			Hypervisor:    image.HypervisorQEMU,
			DiskFile:      "disk.qcow2",
			KernelFile:    "kernel",
			EFIKernelFile: "kernel.efi",
		},
		UploadFiles: []string{"disk.qcow2", "kernel", "kernel.efi"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "serenity-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	dfPath := filepath.Join(tmpDir, "Dockerfile")
	if err := os.WriteFile(dfPath, dockerfile, 0644); err != nil {
		return err
	}

	patchDir := filepath.Join(tmpDir, "patches")
	if err := os.MkdirAll(patchDir, 0755); err != nil {
		return err
	}
	entries, err := fs.ReadDir(patchesFS, "patches")
	if err != nil {
		return fmt.Errorf("reading embedded patches: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := patchesFS.ReadFile("patches/" + e.Name())
		if err != nil {
			return fmt.Errorf("reading embedded patch %s: %w", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(patchDir, e.Name()), data, 0644); err != nil {
			return err
		}
	}

	_, pubKey := CISSHKeyPair()
	tag := "ostopia-serenity:" + serenityCommit[:12]
	tc.Logf("building SerenityOS (%s) in Docker image %s...", serenityCommit[:12], tag)
	buildCmd := exec.CommandContext(ctx, "docker", "build",
		"-t", tag,
		"--build-arg", "SERENITY_COMMIT="+serenityCommit,
		"--build-arg", "SERENITY_SHA256="+serenitySHA256,
		"--build-arg", "SERENITY_SSH_PUBKEY="+pubKey,
		"-f", dfPath,
		tmpDir,
	)
	if err := tc.RunCmd(ctx, buildCmd); err != nil {
		return fmt.Errorf("docker build SerenityOS: %w", err)
	}

	out, err := exec.CommandContext(ctx, "docker", "create", tag, "/out/kernel").Output()
	if err != nil {
		return fmt.Errorf("docker create %s: %w", tag, err)
	}
	cid := strings.TrimSpace(string(out))
	defer func() { _ = exec.Command("docker", "rm", "-f", cid).Run() }()

	kernelDst := filepath.Join(vd.Dir, "kernel")
	kernelEFIDst := filepath.Join(vd.Dir, "kernel.efi")
	rawDisk := filepath.Join(tmpDir, "disk.raw")
	tc.Logf("extracting Kernel.multiboot, Kernel.efi, and ext2 rootfs from %s...", tag)
	if err := tc.Command(ctx, "docker", "cp", cid+":/out/kernel", kernelDst); err != nil {
		return fmt.Errorf("extracting kernel: %w", err)
	}
	if err := tc.Command(ctx, "docker", "cp", cid+":/out/kernel.efi", kernelEFIDst); err != nil {
		return fmt.Errorf("extracting kernel.efi: %w", err)
	}
	if err := tc.Command(ctx, "docker", "cp", cid+":/out/disk.raw", rawDisk); err != nil {
		return fmt.Errorf("extracting disk.raw: %w", err)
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
