// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/bootcheck"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/imgtest"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/tailcatimg"
	"github.com/tailscale/ostopia/vmboot"
)

func runTest(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia test", flag.ContinueOnError)
	var (
		outputRoot        = fs.String("output-root", "", "output root directory containing built images (default ./output)")
		imageDir          = fs.String("image-dir", "", "test a specific image version directory directly (containing manifest.json)")
		version           = fs.String("version", string(image.VersionStable), "image version to resolve: stable, unstable, or exact version dir")
		backendsFlag      = fs.String("backends", "", "comma-separated backends to test (qemu,firecracker,thv-kvm,thv-nitro,mantsana); empty auto-detects")
		allBuilt          = fs.Bool("all", false, "test all built images found under --output-root")
		timeout           = fs.Duration("timeout", 3*time.Minute, "per-backend boot and smoke test timeout")
		qemuBin           = fs.String("qemu-bin", "", "override qemu-system-* binary path")
		firecrackerBin    = fs.String("firecracker-bin", "", "override firecracker binary path")
		thvBin            = fs.String("thv-bin", "", "override thv binary path")
		thvRepo           = fs.String("thv-repo", "", "optional local thv git repo for resolving VMM commit timestamps")
		firmwareDir       = fs.String("firmware-dir", "", "directory containing VMM firmware blobs (CLOUDHV.fd, bios-256k.bin, NitroBoot.efi)")
		recordBootExtents = fs.Bool("record-boot-extents", false, "record guest disk reads during boot into boot-extents.tar.zst and update manifest.json")
		recordBootcheck   = fs.Bool("record-bootcheck", false, "record each test result into the bootcheck/ validation forest")
		bootcheckDir      = fs.String("bootcheck-dir", bootcheck.DefaultDir, "directory for --record-bootcheck JSON files")
		ociCacheDir       = fs.String("oci-cache", "", "local cache directory for lazy OCI disk blocks (default ~/.cache/ostopia-oci)")
		arch              = fs.String("arch", "", "target architecture when testing a multi-arch OCI index ref")
		specFlag          = fs.String("spec", "", "override image spec/profile when testing a shared-image variant (e.g. linux-debian-softfloat-12-386)")
		gui               = fs.Bool("gui", false, "attach virtio-gpu and pass SMBIOS credential so desktop guests start graphical.target")
		jsonOut           = fs.Bool("json", false, "emit JSON results to stdout")
		verbose           = fs.Bool("verbose", false, "stream detailed VMM and SSH check output")
	)
	var extraCmds multiString
	fs.Var(&extraCmds, "cmd", "additional SSH command to run after default smoke checks (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var backends []vmboot.Backend
	if *backendsFlag != "" {
		for s := range strings.SplitSeq(*backendsFlag, ",") {
			if strings.TrimSpace(s) == "" {
				continue
			}
			b, err := vmboot.ParseBackend(s)
			if err != nil {
				return err
			}
			backends = append(backends, b)
		}
	}

	opts := imgtest.Options{
		Options: vmboot.Options{
			Backends:       backends,
			Timeout:        *timeout,
			QEMUBin:        *qemuBin,
			FirecrackerBin: *firecrackerBin,
			THVBin:         *thvBin,
			FirmwareDir:    *firmwareDir,
			OCICacheDir:    *ociCacheDir,
			OCIArch:        *arch,
			GUI:            *gui,
			Verbose:        *verbose,
			LogWriter:      os.Stderr,
		},
		ExtraCmds:         extraCmds,
		RecordBootExtents: *recordBootExtents,
		THVRepo:           *thvRepo,
	}
	if *recordBootcheck {
		opts.OnResult = func(res imgtest.Result) {
			if err := bootcheck.UpsertResult(*bootcheckDir, res); err != nil {
				fmt.Fprintf(os.Stderr, "warning: recording bootcheck for %s: %v\n", res.ImageID, err)
			}
		}
	}

	outRoot := *outputRoot
	if outRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		outRoot = filepath.Join(wd, "output")
	}

	var overrideSpec image.Spec
	if *specFlag != "" {
		if b := reg.Lookup(*specFlag); b != nil {
			overrideSpec = b.Spec()
		} else {
			parsed, err := image.ParseSpec(*specFlag)
			if err != nil {
				return fmt.Errorf("invalid --spec %q: %w", *specFlag, err)
			}
			overrideSpec = parsed
		}
	}

	type testTarget struct {
		dir        string
		ociRef     string
		tailcatRef string
		spec       image.Spec
	}
	var targets []testTarget
	switch {
	case *imageDir != "":
		abs, err := filepath.Abs(*imageDir)
		if err != nil {
			return err
		}
		targets = append(targets, testTarget{dir: abs, spec: overrideSpec})
	case *allBuilt:
		for _, id := range reg.IDs() {
			b := reg.Lookup(id)
			spec := b.Spec()
			diskSpec := vmboot.DiskImageSpec(spec)
			img, err := image.ResolveVersion(outRoot, diskSpec, image.Version(*version))
			if err == nil {
				targets = append(targets, testTarget{dir: filepath.Dir(img.Disk), spec: spec})
			}
		}
		if len(targets) == 0 {
			return fmt.Errorf("no built images found under %s for version %q", outRoot, *version)
		}
	default:
		if fs.NArg() == 0 {
			return errors.New("usage: ostopia test [--all | --image-dir=DIR | <image-or-oci-ref>...]")
		}
		for _, name := range fs.Args() {
			if tailcatimg.IsRef(name) {
				targets = append(targets, testTarget{tailcatRef: name, spec: overrideSpec})
				continue
			}
			if oci.IsRef(name) {
				targets = append(targets, testTarget{ociRef: name, spec: overrideSpec})
				continue
			}
			wantArch := *arch
			if wantArch == "" {
				wantArch = runtime.GOARCH
			}
			b := reg.LookupForArch(name, wantArch)
			if b == nil {
				return fmt.Errorf("unknown image %q", name)
			}
			spec := b.Spec()
			diskSpec := vmboot.DiskImageSpec(spec)
			img, err := image.ResolveVersion(outRoot, diskSpec, image.Version(*version))
			if err != nil {
				return fmt.Errorf("%s: %w", spec.ID(), err)
			}
			targets = append(targets, testTarget{dir: filepath.Dir(img.Disk), spec: spec})
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var allResults []imgtest.Result
	for _, tgt := range targets {
		runOpts := opts
		if tgt.spec.Valid() {
			runOpts.Spec = tgt.spec
		}
		var (
			res []imgtest.Result
			err error
		)
		if tgt.tailcatRef != "" {
			res, err = imgtest.RunTailcat(ctx, tgt.tailcatRef, runOpts)
		} else if tgt.ociRef != "" {
			res, err = imgtest.RunOCI(ctx, tgt.ociRef, runOpts)
		} else {
			res, err = imgtest.RunImage(ctx, tgt.dir, runOpts)
		}
		if err != nil {
			return err
		}
		allResults = append(allResults, res...)
	}

	if *jsonOut {
		if err := imgtest.WriteJSON(os.Stdout, allResults); err != nil {
			return err
		}
	} else {
		fmt.Println()
		imgtest.FormatTable(os.Stdout, allResults)
	}

	if imgtest.HasFailure(allResults) {
		return errors.New("one or more image backend tests failed")
	}
	return nil
}
