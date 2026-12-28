// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmm/qemu"
)

func runOCI(reg *ostopia.Registry, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printOCIUsage()
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch args[0] {
	case "push":
		return runOCIPush(ctx, reg, args[1:])
	case "pull":
		return runOCIPull(ctx, args[1:])
	case "inspect":
		return runOCIInspect(ctx, args[1:])
	case "push-file":
		return runOCIPushFile(ctx, args[1:])
	case "pull-file":
		return runOCIPullFile(ctx, args[1:])
	case "promote":
		return runOCIPromote(ctx, reg, args[1:])
	default:
		printOCIUsage()
		return fmt.Errorf("unknown oci subcommand %q", args[0])
	}
}

func printOCIUsage() {
	fmt.Println("Usage:")
	fmt.Println("  ostopia oci push [--repo-prefix=ghcr.io/tailscale/ostopia] [--image-dir=DIR | <image>] [flags]")
	fmt.Println("  ostopia oci pull [--output-root=DIR | --dst=DIR] [--arch=ARCH] <ref>")
	fmt.Println("  ostopia oci inspect [--arch=ARCH] [--json] <ref>")
	fmt.Println("  ostopia oci promote [--repo-prefix=ghcr.io/tailscale/ostopia] [--json] <image>...")
	fmt.Println("  ostopia oci push-file [--chunk-size=67108864] [-j=6] <file> <ref>")
	fmt.Println("  ostopia oci pull-file [--sha256=HEX] [-j=6] <ref> <dst>")
}

func ociClientFromFlags(username, password string, insecureHTTP bool) *oci.Client {
	u := cmp.Or(username, os.Getenv("OCI_USERNAME"), os.Getenv("GITHUB_ACTOR"))
	p := cmp.Or(password, os.Getenv("OCI_PASSWORD"), os.Getenv("GITHUB_TOKEN"))
	return &oci.Client{
		Auth:         oci.Auth{Username: u, Password: p},
		InsecureHTTP: insecureHTTP,
	}
}

// ociWriteClientFromFlags returns an OCI client for mutating operations (push,
// push-file, promote). When no explicit password/token is provided via flags or
// environment variables, it falls back to the GitHub CLI's stored token. Read
// commands intentionally use ociClientFromFlags instead so public GHCR reads
// stay anonymous and cannot be broken by an unprivileged or placeholder gh token.
func ociWriteClientFromFlags(username, password string, insecureHTTP bool) *oci.Client {
	cli := ociClientFromFlags(username, password, insecureHTTP)
	if cli.Auth.Password == "" {
		if tok, err := exec.Command("gh", "auth", "token").Output(); err == nil {
			p := strings.TrimSpace(string(tok))
			if p != "" && p != "unused" {
				cli.Auth.Password = p
				if cli.Auth.Username == "" {
					if login, err := exec.Command("gh", "api", "user", "--jq", ".login").Output(); err == nil {
						cli.Auth.Username = strings.TrimSpace(string(login))
					}
				}
			}
		}
	}
	return cli
}

func runOCIPush(ctx context.Context, reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia oci push", flag.ContinueOnError)
	var (
		repoPrefix   = fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix (e.g. ghcr.io/tailscale/ostopia)")
		sourceURL    = fs.String("source-url", "https://github.com/tailscale/ostopia", "org.opencontainers.image.source annotation")
		outputRoot   = fs.String("output-root", "", "output root directory containing built images (default ./output)")
		imageDir     = fs.String("image-dir", "", "push a specific image version directory directly (containing manifest.json)")
		version      = fs.String("version", string(image.VersionStable), "image version to resolve: stable, unstable, or exact version dir")
		chunkSize    = fs.Int64("chunk-size", oci.DefaultChunkSize, "disk chunk size in bytes (default 64 MiB)")
		blockSize    = fs.Int64("block-size", 0, "block-hash granularity in bytes (0 = dynamic 256 KiB <=2 GiB, 512 KiB >2 GiB)")
		parallel     = fs.Int("j", 6, "parallel chunk upload concurrency")
		compress     = fs.Bool("compress", true, "repack disk.qcow2 with cluster compression (zstd if supported, else zlib) before slicing")
		skipIndex    = fs.Bool("skip-index", false, "push only immutable and per-arch tags without updating the multi-arch OCI Index")
		username     = fs.String("username", "", "registry username (defaults to $OCI_USERNAME or $GITHUB_ACTOR)")
		password     = fs.String("password", "", "registry password/token (defaults to $OCI_PASSWORD or $GITHUB_TOKEN)")
		insecureHTTP = fs.Bool("insecure-http", false, "use http:// instead of https:// (for local test registries)")
		jsonOut      = fs.Bool("json", false, "emit JSON push result to stdout")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := resolveImageDir(reg, *outputRoot, *imageDir, *version, fs.Args())
	if err != nil {
		return err
	}

	pushDir := dir
	if *compress {
		staged, cleanup, err := stageCompressedQCOW2(ctx, dir)
		if err != nil {
			return err
		}
		defer cleanup()
		pushDir = staged
	}

	cli := ociWriteClientFromFlags(*username, *password, *insecureHTTP)
	res, err := cli.PushDir(ctx, pushDir, oci.PushOptions{
		RepoPrefix: *repoPrefix,
		SourceURL:  *sourceURL,
		ChunkSize:  *chunkSize,
		BlockSize:  *blockSize,
		Parallel:   *parallel,
		SkipIndex:  *skipIndex,
		Logf: func(format string, a ...any) {
			fmt.Fprintf(os.Stderr, "[oci push] "+format+"\n", a...)
		},
	})
	if err != nil {
		return err
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Printf("Published OCI VM image:\n")
	fmt.Printf("  immutable: %s\n", res.Refs.Immutable)
	fmt.Printf("  arch:      %s\n", res.Refs.Arch)
	if res.IndexDigest != "" {
		fmt.Printf("  index:     %s (%s)\n", res.Refs.Index, res.IndexDigest)
	}
	fmt.Printf("  manifest:  %s\n", res.ManifestDigest)
	fmt.Printf("  disk:      %d bytes (%d chunks, %d KiB verified blocks)\n", res.DiskSize, res.NumChunks, res.BlockSize>>10)
	return nil
}

func runOCIPull(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ostopia oci pull", flag.ContinueOnError)
	var (
		outputRoot   = fs.String("output-root", "", "output root directory (default ./output)")
		dstDir       = fs.String("dst", "", "explicit destination directory (overrides --output-root)")
		arch         = fs.String("arch", "", "target architecture when pulling a multi-arch index")
		parallel     = fs.Int("j", 6, "parallel chunk download concurrency")
		username     = fs.String("username", "", "registry username (optional for public repos)")
		password     = fs.String("password", "", "registry password/token (optional for public repos)")
		insecureHTTP = fs.Bool("insecure-http", false, "use http:// instead of https:// (for local test registries)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: ostopia oci pull [--output-root=DIR | --dst=DIR] [--arch=ARCH] <ref>")
	}

	cli := ociClientFromFlags(*username, *password, *insecureHTTP)
	img, err := cli.Open(ctx, fs.Arg(0), oci.OpenOptions{Arch: *arch})
	if err != nil {
		return err
	}

	dst := *dstDir
	if dst == "" {
		outRoot := *outputRoot
		if outRoot == "" {
			wd, err := os.Getwd()
			if err != nil {
				return err
			}
			outRoot = filepath.Join(wd, "output")
		}
		id := img.Manifest.ID
		if id == "" {
			id = img.Manifest.Spec().ID()
		}
		ver := img.Manifest.Version
		if ver == "" {
			ver = strings.TrimPrefix(img.ManifestDigest, "sha256:")[:12]
		}
		dst = filepath.Join(outRoot, id, ver)
	}

	pulled, err := img.PullToDir(ctx, dst, oci.PullOptions{
		Parallel: *parallel,
		Logf: func(format string, a ...any) {
			fmt.Fprintf(os.Stderr, "[oci pull] "+format+"\n", a...)
		},
	})
	if err != nil {
		return err
	}
	fmt.Printf("Pulled %s -> %s\n", img.Ref, filepath.Dir(pulled.Disk))
	return nil
}

func runOCIInspect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ostopia oci inspect", flag.ContinueOnError)
	var (
		arch         = fs.String("arch", "", "target architecture when inspecting a multi-arch index")
		username     = fs.String("username", "", "registry username (optional for public repos)")
		password     = fs.String("password", "", "registry password/token (optional for public repos)")
		insecureHTTP = fs.Bool("insecure-http", false, "use http:// instead of https:// (for local test registries)")
		jsonOut      = fs.Bool("json", false, "emit raw OCI manifest JSON")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: ostopia oci inspect [--arch=ARCH] [--json] <ref>")
	}

	cli := ociClientFromFlags(*username, *password, *insecureHTTP)
	img, err := cli.Open(ctx, fs.Arg(0), oci.OpenOptions{Arch: *arch})
	if err != nil {
		return err
	}
	if *jsonOut {
		_, err := os.Stdout.Write(img.RawManifest)
		return err
	}
	fmt.Printf("Ref:          %s\n", img.Ref)
	fmt.Printf("Digest:       %s\n", img.ManifestDigest)
	fmt.Printf("Image ID:     %s\n", img.Manifest.ID)
	fmt.Printf("Version:      %s (%s)\n", img.Manifest.Version, img.Manifest.Channel)
	fmt.Printf("Disk:         %s (%d bytes physical, %d bytes virtual, %d chunks)\n",
		img.DiskFile, img.DiskSize, img.VirtualDiskSize, len(img.Chunks))
	if img.BlockHashes != nil {
		fmt.Printf("BlockHashes:  %d KiB blocks (%d bytes, %s)\n", img.BlockSize>>10, img.BlockHashes.Size, img.BlockHashes.Digest)
	}
	if img.BootExtents != nil {
		fmt.Printf("BootExtents:  %d bytes (%s)\n", img.BootExtents.Size, img.BootExtents.Digest)
	}
	if img.Kernel != nil {
		fmt.Printf("Kernel:       %d bytes (%s)\n", img.Kernel.Size, img.Kernel.Digest)
	}
	if img.EFIKernel != nil {
		fmt.Printf("EFIKernel:    %d bytes (%s)\n", img.EFIKernel.Size, img.EFIKernel.Digest)
	}
	if img.Initrd != nil {
		fmt.Printf("Initrd:       %d bytes (%s)\n", img.Initrd.Size, img.Initrd.Digest)
	}
	return nil
}

func runOCIPushFile(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ostopia oci push-file", flag.ContinueOnError)
	var (
		sourceURL    = fs.String("source-url", "https://github.com/tailscale/ostopia", "org.opencontainers.image.source annotation")
		chunkSize    = fs.Int64("chunk-size", oci.DefaultChunkSize, "chunk size in bytes (default 64 MiB)")
		parallel     = fs.Int("j", 6, "parallel chunk upload concurrency")
		username     = fs.String("username", "", "registry username (defaults to $OCI_USERNAME or $GITHUB_ACTOR)")
		password     = fs.String("password", "", "registry password/token (defaults to $OCI_PASSWORD or $GITHUB_TOKEN)")
		insecureHTTP = fs.Bool("insecure-http", false, "use http:// instead of https:// (for local test registries)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: ostopia oci push-file [--chunk-size=67108864] [-j=6] <file> <ref>")
	}

	cli := ociWriteClientFromFlags(*username, *password, *insecureHTTP)
	res, err := cli.PushFile(ctx, fs.Arg(0), fs.Arg(1), oci.PushFileOptions{
		SourceURL: *sourceURL,
		ChunkSize: *chunkSize,
		Parallel:  *parallel,
		Logf: func(format string, a ...any) {
			fmt.Fprintf(os.Stderr, "[oci push-file] "+format+"\n", a...)
		},
	})
	if err != nil {
		return err
	}
	fmt.Printf("Published OCI file mirror:\n")
	fmt.Printf("  ref:      %s\n", res.Ref)
	fmt.Printf("  manifest: %s\n", res.ManifestDigest)
	fmt.Printf("  file:     %s (%d bytes, %d chunks, %s)\n", res.FileName, res.FileSize, res.NumChunks, res.FileSHA256)
	return nil
}

func runOCIPullFile(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ostopia oci pull-file", flag.ContinueOnError)
	var (
		wantSHA256   = fs.String("sha256", "", "optional expected SHA-256 hex digest")
		parallel     = fs.Int("j", 6, "parallel chunk download concurrency")
		username     = fs.String("username", "", "registry username (optional for public repos)")
		password     = fs.String("password", "", "registry password/token (optional for public repos)")
		insecureHTTP = fs.Bool("insecure-http", false, "use http:// instead of https:// (for local test registries)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: ostopia oci pull-file [--sha256=HEX] [-j=6] <ref> <dst>")
	}

	cli := ociClientFromFlags(*username, *password, *insecureHTTP)
	if err := cli.PullFile(ctx, fs.Arg(0), fs.Arg(1), oci.PullFileOptions{
		Parallel:   *parallel,
		WantSHA256: *wantSHA256,
		Logf: func(format string, a ...any) {
			fmt.Fprintf(os.Stderr, "[oci pull-file] "+format+"\n", a...)
		},
	}); err != nil {
		return err
	}
	fmt.Printf("Pulled %s -> %s\n", fs.Arg(0), fs.Arg(1))
	return nil
}

func runOCIPromote(ctx context.Context, reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia oci promote", flag.ContinueOnError)
	var (
		repoPrefix   = fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix (e.g. ghcr.io/tailscale/ostopia)")
		sourceURL    = fs.String("source-url", "https://github.com/tailscale/ostopia", "org.opencontainers.image.source annotation")
		skipIndex    = fs.Bool("skip-index", false, "promote only immutable and per-arch tags without updating the multi-arch OCI Index")
		username     = fs.String("username", "", "registry username (defaults to $OCI_USERNAME or $GITHUB_ACTOR)")
		password     = fs.String("password", "", "registry password/token (defaults to $OCI_PASSWORD or $GITHUB_TOKEN)")
		insecureHTTP = fs.Bool("insecure-http", false, "use http:// instead of https:// (for local test registries)")
		jsonOut      = fs.Bool("json", false, "emit JSON array of promotion results to stdout")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: ostopia oci promote [--repo-prefix=ghcr.io/tailscale/ostopia] <image-id-or-alias>...")
	}

	var specs []image.Spec
	for _, name := range fs.Args() {
		b := reg.Lookup(name)
		if b == nil {
			return fmt.Errorf("unknown image %q", name)
		}
		specs = append(specs, b.Spec())
	}

	cli := ociWriteClientFromFlags(*username, *password, *insecureHTTP)
	var results []*oci.PromoteResult
	for _, spec := range specs {
		res, err := cli.Promote(ctx, spec, oci.PromoteOptions{
			RepoPrefix: *repoPrefix,
			SourceURL:  *sourceURL,
			SkipIndex:  *skipIndex,
			Logf: func(format string, a ...any) {
				fmt.Fprintf(os.Stderr, "[oci promote %s] "+format+"\n", append([]any{spec.ID()}, a...)...)
			},
		})
		if err != nil {
			return fmt.Errorf("promoting %s: %w", spec.ID(), err)
		}
		results = append(results, res)
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	for _, res := range results {
		fmt.Printf("Promoted %s -> %s (arch: %s, immutable: %s)\n",
			res.SourceRef, res.Refs.Index, res.Refs.Arch, res.Refs.Immutable)
	}
	return nil
}

func resolveImageDir(reg *ostopia.Registry, outputRoot, imageDir, version string, posArgs []string) (string, error) {
	if imageDir != "" {
		return filepath.Abs(imageDir)
	}
	if len(posArgs) != 1 {
		return "", errors.New("specify either --image-dir=DIR or a single <image-id-or-alias>")
	}
	b := reg.Lookup(posArgs[0])
	if b == nil {
		return "", fmt.Errorf("unknown image %q", posArgs[0])
	}
	outRoot := outputRoot
	if outRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		outRoot = filepath.Join(wd, "output")
	}
	img, err := image.ResolveVersion(outRoot, b.Spec(), image.Version(version))
	if err != nil {
		return "", err
	}
	return filepath.Dir(img.Disk), nil
}

// stageCompressedQCOW2 creates a temporary version directory with the same base
// name as srcDir (so manifest.Version matches), hard-linking/copying all small
// files and repacking disk.qcow2 with cluster compression (zstd when supported
// by qemu-img, falling back to zlib).
func stageCompressedQCOW2(ctx context.Context, srcDir string) (string, func(), error) {
	img, err := image.LoadDir(srcDir)
	if err != nil {
		return "", nil, err
	}
	parent, err := os.MkdirTemp("", "ostopia-oci-stage-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(parent) }
	stageDir := filepath.Join(parent, filepath.Base(srcDir))
	if err := os.MkdirAll(stageDir, 0755); err != nil {
		cleanup()
		return "", nil, err
	}

	ents, err := os.ReadDir(srcDir)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	diskBase := filepath.Base(img.Disk)
	for _, ent := range ents {
		if ent.IsDir() || ent.Name() == diskBase {
			continue
		}
		src := filepath.Join(srcDir, ent.Name())
		dst := filepath.Join(stageDir, ent.Name())
		if err := os.Link(src, dst); err != nil {
			if cerr := copyLocalFile(src, dst); cerr != nil {
				cleanup()
				return "", nil, cerr
			}
		}
	}

	dstDisk := filepath.Join(stageDir, diskBase)
	qemuImg := findZstdQEMUImg()
	fmt.Fprintf(os.Stderr, "[oci push] repacking %s with cluster compression (%s)...\n", diskBase, qemuImg)

	// Try zstd cluster compression first; fall back to default zlib if qemu-img
	// was compiled without libzstd.
	cmd := exec.CommandContext(ctx, qemuImg, "convert", "-O", "qcow2", "-c", "-o", "compression_type=zstd", img.Disk, dstDisk)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "compression-type") || strings.Contains(string(out), "zstd") {
			fmt.Fprintf(os.Stderr, "[oci push] qemu-img lacks zstd; falling back to zlib cluster compression\n")
			cmd2 := exec.CommandContext(ctx, qemuImg, "convert", "-O", "qcow2", "-c", img.Disk, dstDisk)
			if out2, err2 := cmd2.CombinedOutput(); err2 != nil {
				cleanup()
				return "", nil, fmt.Errorf("qemu-img convert -c failed: %w (%s)", err2, strings.TrimSpace(string(out2)))
			}
		} else {
			cleanup()
			return "", nil, fmt.Errorf("qemu-img convert failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return stageDir, cleanup, nil
}

// findZstdQEMUImg prefers a system qemu-img if it supports zstd cluster
// compression, otherwise falls back to qemu.ResolveBin("qemu-img").
func findZstdQEMUImg() string {
	if p, err := exec.LookPath("qemu-img"); err == nil {
		return p
	}
	return qemu.ResolveBin("qemu-img")
}

func copyLocalFile(src, dst string) error {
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
