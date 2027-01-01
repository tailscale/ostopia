// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Command ostopia builds, tests, packages, and publishes multi-OS,
// multi-version, multi-architecture VM images.
//
// Usage:
//
//	ostopia list [--os=...] [--distro=...] [--version=...] [--arch=...]
//	ostopia <image-id-or-alias> [flags] [target...]
//
// Examples:
//
//	ostopia list --os=linux
//	ostopia linux-ubuntu-24.04-amd64 --graph --json push
//	ostopia ubuntu --use-cache --web=:8080 build
//	ostopia alpine build
//	ostopia windows-server-2025-amd64 --channel=unstable --s3-bucket=my-bucket push
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/guests/all"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"tailscale.com/util/set"
)

type multiString []string

func (m *multiString) String() string { return strings.Join(*m, ",") }
func (m *multiString) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ostopia: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	reg := all.NewRegistry(nil)

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(reg)
		return nil
	}
	if args[0] == "list" {
		return runList(reg, args[1:])
	}
	if args[0] == "test" {
		return runTest(reg, args[1:])
	}
	if args[0] == "boot" {
		return runBoot(reg, args[1:])
	}
	if args[0] == "web" {
		return runWeb(reg, args[1:])
	}
	if args[0] == "oci" {
		return runOCI(reg, args[1:])
	}
	if args[0] == "gh" {
		return runGH(reg, args[1:])
	}
	if args[0] == "stats" {
		return runStats(reg, args[1:])
	}
	if args[0] == "bootcheck" {
		return runBootcheck(reg, args[1:])
	}
	if args[0] == "serve" {
		return runServe(reg, args[1:])
	}

	name := args[0]
	builder := reg.Lookup(name)
	if builder == nil {
		fmt.Fprintf(os.Stderr, "unknown image %q\n\nAvailable images:\n", name)
		reg.List(os.Stderr, image.Filter{})
		return fmt.Errorf("unknown image %q", name)
	}

	fs := flag.NewFlagSet("ostopia "+name, flag.ContinueOnError)
	var (
		outputRoot  = fs.String("output-root", "", "output root directory for built version dirs (default ./output)")
		cacheRoot   = fs.String("cache-root", "", "host cache directory for downloaded base images and caches (default ~/.cache)")
		repoRoot    = fs.String("repo-root", "", "git repository root for revision stamping (default git toplevel)")
		goBin       = fs.String("go-bin", "go", "path to the Go toolchain binary")
		s3Bucket    = fs.String("s3-bucket", "", "S3 bucket for image uploads, ISO mirrors, and component caches")
		s3Region    = fs.String("s3-region", "us-east-1", "AWS region for S3 and ECR")
		s3KMSKey    = fs.String("s3-kms-key", "", "optional KMS key ARN for SSE-KMS on S3 uploads")
		ecrRepo     = fs.String("ecr-repo", "", "optional ECR repository URL for component Docker caches")
		channel     = fs.String("channel", string(image.ChannelStable), "release channel: stable or unstable")
		useCache    = fs.Bool("use-cache", false, "pull from remote caches (S3/ECR)")
		pushCache   = fs.String("push-cache", "auto", "push to remote caches: true, false, or auto")
		jobs        = fs.Int("j", runtime.NumCPU(), "parallel target execution limit (1 streams output directly)")
		dryRun      = fs.Bool("dry-run", false, "resolve hashes and print build plan without executing")
		graph       = fs.Bool("graph", false, "print target dependency graph and exit")
		jsonOut     = fs.Bool("json", false, "with --graph, print JSON graph")
		listTargets = fs.Bool("list-targets", false, "list targets for this image and exit")
		clean       = fs.Bool("clean", false, "remove local build outputs and hash state and exit")
		force       = fs.Bool("force", false, "ignore local and remote caches and rebuild all targets")
		verbose     = fs.Bool("verbose", false, "enable verbose progress output")
		webAddr     = fs.String("web", "", "optional address for HTTP status UI (e.g. :8080 or 127.0.0.1:0)")
	)
	var forceTargets multiString
	var extras multiString
	fs.Var(&forceTargets, "force-target", "force rebuild of a specific target (repeatable)")
	fs.Var(&extras, "extra", "image-specific key=value override, e.g. --extra=disk-size=30G (repeatable)")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	extraMap := make(map[string]string, len(extras))
	for _, kv := range extras {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return fmt.Errorf("invalid --extra=%q (want key=value)", kv)
		}
		extraMap[k] = v
	}

	cfg, err := (ostopia.Config{
		OutputRoot: *outputRoot,
		CacheRoot:  *cacheRoot,
		RepoRoot:   *repoRoot,
		GoBin:      *goBin,
		S3Bucket:   *s3Bucket,
		S3Region:   *s3Region,
		S3KMSKey:   *s3KMSKey,
		ECRRepo:    *ecrRepo,
		Channel:    image.Channel(*channel),
		Extra:      extraMap,
		Buildy: buildy.RunOptions{
			UseCache:     *useCache,
			PushCache:    *pushCache,
			Jobs:         *jobs,
			DryRun:       *dryRun,
			Force:        *force,
			ForceTargets: set.Of(forceTargets...),
			Verbose:      *verbose,
			WebAddr:      *webAddr,
		},
	}).Normalize()
	if err != nil {
		return err
	}

	b := buildy.New()
	if err := builder.Register(b, cfg); err != nil {
		return err
	}

	if *listTargets {
		fmt.Printf("Targets for %s:\n", builder.Spec().ID())
		b.List(os.Stdout)
		return nil
	}

	targets := fs.Args()
	if len(targets) == 0 && !*graph && !*clean {
		targets = []string{"build"}
	}

	if *graph {
		return b.PrintGraph(os.Stdout, targets, *jsonOut)
	}
	if *clean {
		return b.Clean(cfg.Buildy)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return b.Execute(ctx, cfg.Buildy, targets...)
}

func runList(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia list", flag.ContinueOnError)
	var (
		osFilter      = fs.String("os", "", "filter by OS family (e.g. linux, windows, freebsd)")
		distroFilter  = fs.String("distro", "", "filter by distro or variant (e.g. ubuntu, alpine, server)")
		versionFilter = fs.String("version", "", "filter by OS version (e.g. 24.04, 26.04, 2025)")
		archFilter    = fs.String("arch", "", "filter by CPU architecture (e.g. amd64, arm64, s390x)")
		showOCI       = fs.Bool("oci", false, "show ghcr.io OCI references for each image")
		channel       = fs.String("channel", string(image.ChannelStable), "with --oci, channel tag to display: stable or unstable")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	f := image.Filter{
		OS:      *osFilter,
		Distro:  *distroFilter,
		Version: *versionFilter,
		Arch:    *archFilter,
	}
	if !*showOCI {
		reg.List(os.Stdout, f)
		return nil
	}
	for _, b := range reg.Matching(f) {
		spec := b.Spec()
		refStr := "(local only)"
		if isPublicGHCRImage(spec) {
			if refs, err := oci.RefsForSpec(oci.DefaultRepoPrefix, spec, "", image.Channel(*channel)); err == nil {
				refStr = refs.Arch.String()
			}
		}
		fmt.Printf("  %-30s %s\n", spec.ID(), refStr)
	}
	return nil
}

func printUsage(reg *ostopia.Registry) {
	fmt.Println("OStopia: Go-native multi-OS VM image builder")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  ostopia list [--os=...] [--distro=...] [--version=...] [--arch=...]")
	fmt.Println("  ostopia boot [--backend=qemu|thv-kvm|thv-nitro] [--gui] [--cmd=CMD] <image-or-oci-or-tailcat-ref>")
	fmt.Println("  ostopia serve [--image-dir=DIR | <image-id-or-alias>]")
	fmt.Println("  ostopia web [--listen=127.0.0.1:8080]")
	fmt.Println("  ostopia test [--all | --image-dir=DIR | <image-or-oci-or-tailcat-ref>...] [--backends=qemu,firecracker,thv-kvm,thv-nitro] [--record-boot-extents]")
	fmt.Println("  ostopia oci <push|pull|inspect> [flags] ...")
	fmt.Println("  ostopia gh build [--new] [--channel=unstable] [--dry-run] [image...]")
	fmt.Println("  ostopia bootcheck <status|import|run|serve> [flags]")
	fmt.Println("  ostopia <image-id-or-alias> [flags] [target...]")
	fmt.Println()
	fmt.Println("Standard targets: download, build, push (default: build)")
	fmt.Println("Run 'ostopia <image> --list-targets' or 'ostopia <image> --help' for details.")
	fmt.Println()
	fmt.Println("Available images:")
	reg.List(os.Stdout, image.Filter{})
}
