// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"golang.org/x/sync/errgroup"
)

func runGH(reg *ostopia.Registry, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printGHUsage()
		return nil
	}
	switch args[0] {
	case "build":
		return runGHBuild(reg, args[1:])
	default:
		printGHUsage()
		return fmt.Errorf("unknown gh subcommand %q (want build)", args[0])
	}
}

func printGHUsage() {
	fmt.Fprintln(os.Stderr, "Usage:")
	fmt.Fprintln(os.Stderr, "  ostopia gh build --new [--channel=unstable] [--dry-run] [--os=...] [--distro=...] [--arch=...]")
	fmt.Fprintln(os.Stderr, "  ostopia gh build [--channel=unstable] [--dry-run] <image-id-or-alias>...")
}

func runGHBuild(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia gh build", flag.ContinueOnError)
	var (
		onlyNew    = fs.Bool("new", false, "kick off builds for all open-source images that have neither a stable nor unstable build on GHCR")
		channel    = fs.String("channel", string(image.ChannelUnstable), "release channel to build: unstable or stable")
		repo       = fs.String("repo", "tailscale/ostopia", "GitHub repository (owner/name) for gh workflow run")
		workflow   = fs.String("workflow", "build-image.yml", "GitHub Actions workflow filename")
		ref        = fs.String("ref", "main", "git branch or ref to run the workflow on")
		repoPrefix = fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix to probe when --new is set")
		osFilter   = fs.String("os", "", "with --new, filter by OS family (e.g. linux, freebsd)")
		distroFilt = fs.String("distro", "", "with --new, filter by distro (e.g. debian, ubuntu-desktop)")
		archFilter = fs.String("arch", "", "with --new, filter by arch (e.g. amd64, arm64)")
		limit      = fs.Int("limit", 0, "maximum number of workflow runs to dispatch (0 = unlimited)")
		dryRun     = fs.Bool("dry-run", false, "print gh workflow run commands without executing them")
		username   = fs.String("username", "", "optional OCI registry username for --new checks")
		password   = fs.String("password", "", "optional OCI registry password/token for --new checks")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	ch := image.Channel(*channel)
	if ch != image.ChannelStable && ch != image.ChannelUnstable {
		return fmt.Errorf("invalid --channel=%q (want unstable or stable)", *channel)
	}
	if !*onlyNew && fs.NArg() == 0 {
		printGHUsage()
		return errors.New("pass --new or one or more image IDs/aliases")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var toBuild []image.Spec
	if *onlyNew {
		cli := ociClientFromFlags(*username, *password, false)
		candidates := selectPublicGHCRSpecs(reg, image.Filter{
			OS:     *osFilter,
			Distro: *distroFilt,
			Arch:   *archFilter,
		})
		fmt.Fprintf(os.Stderr, "==> Checking %d open-source images against %s...\n", len(candidates), *repoPrefix)
		missing, present, err := findMissingGHCRBuilds(ctx, candidates, *repoPrefix, cli.Exists)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "==> Found %d already published, %d missing.\n", len(present), len(missing))
		toBuild = missing
	} else {
		seen := make(map[string]bool)
		for _, arg := range fs.Args() {
			b := reg.Lookup(arg)
			if b == nil {
				return fmt.Errorf("unknown image %q", arg)
			}
			spec := b.Spec()
			if !isPublicGHCRImage(spec) {
				return fmt.Errorf("%s requires proprietary or caller-supplied OS media and cannot be built via GitHub Actions", spec.ID())
			}
			if seen[spec.ID()] {
				continue
			}
			seen[spec.ID()] = true
			toBuild = append(toBuild, spec)
		}
	}

	if len(toBuild) == 0 {
		fmt.Fprintln(os.Stderr, "==> Nothing to build; all matching open-source images already have a GHCR build.")
		return nil
	}
	if *limit > 0 && len(toBuild) > *limit {
		fmt.Fprintf(os.Stderr, "==> Limiting dispatch to first %d of %d images (--limit=%d).\n", *limit, len(toBuild), *limit)
		toBuild = toBuild[:*limit]
	}

	if !*dryRun {
		if _, err := exec.LookPath("gh"); err != nil {
			return errors.New("gh CLI not found in $PATH (install from https://cli.github.com/ or pass --dry-run)")
		}
	}

	for i, spec := range toBuild {
		ghArgs := []string{
			"workflow", "run", *workflow,
			"-R", *repo,
			"--ref=" + *ref,
			"-f", "image=" + spec.ID(),
			"-f", "channel=" + string(ch),
		}
		if *dryRun {
			fmt.Printf("gh %s\n", strings.Join(ghArgs, " "))
			continue
		}
		fmt.Fprintf(os.Stderr, "[%d/%d] dispatching %s (%s)...\n", i+1, len(toBuild), spec.ID(), ch)
		cmd := exec.CommandContext(ctx, "gh", ghArgs...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("dispatching %s: %w", spec.ID(), err)
		}
	}

	if *dryRun {
		fmt.Fprintf(os.Stderr, "==> Dry run: would kick off %d %s build(s) on %s.\n", len(toBuild), ch, *repo)
	} else {
		fmt.Fprintf(os.Stderr, "==> Kicked off %d %s build(s) on %s.\n", len(toBuild), ch, *repo)
	}
	return nil
}

// selectPublicGHCRSpecs returns all registered images matching f that do not
// require proprietary or caller-supplied OS media (excluding Windows and AIX).
func selectPublicGHCRSpecs(reg *ostopia.Registry, f image.Filter) []image.Spec {
	var specs []image.Spec
	for _, b := range reg.Matching(f) {
		spec := b.Spec()
		if !isPublicGHCRImage(spec) {
			continue
		}
		specs = append(specs, spec)
	}
	sort.Slice(specs, func(i, j int) bool {
		return specs[i].ID() < specs[j].ID()
	})
	return specs
}

// findMissingGHCRBuilds probes both stable and unstable per-arch tags for each
// spec concurrently and partitions specs into those with no existing GHCR build
// and those that already have at least one build.
func findMissingGHCRBuilds(
	ctx context.Context,
	specs []image.Spec,
	repoPrefix string,
	existsFn func(ctx context.Context, refStr string) (bool, error),
) (missing, present []image.Spec, err error) {
	var (
		mu  sync.Mutex
		eg  errgroup.Group
		sem = make(chan struct{}, 8)
	)
	for _, spec := range specs {
		eg.Go(func() error {
			sem <- struct{}{}
			defer func() { <-sem }()

			hasAny := false
			for _, ch := range []image.Channel{image.ChannelStable, image.ChannelUnstable} {
				refs, rerr := oci.RefsForSpec(repoPrefix, spec, "", ch)
				if rerr != nil {
					return rerr
				}
				ok, err := existsFn(ctx, refs.Arch.String())
				if err != nil {
					return fmt.Errorf("checking %s: %w", refs.Arch.String(), err)
				}
				if ok {
					hasAny = true
					break
				}
			}

			mu.Lock()
			if hasAny {
				present = append(present, spec)
			} else {
				missing = append(missing, spec)
			}
			mu.Unlock()
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, nil, err
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].ID() < missing[j].ID() })
	sort.Slice(present, func(i, j int) bool { return present[i].ID() < present[j].ID() })
	return missing, present, nil
}
