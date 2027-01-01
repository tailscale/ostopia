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
	"syscall"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/tailcatimg"
)

func runServe(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia serve", flag.ContinueOnError)
	var (
		imageDir   = fs.String("image-dir", "", "local image version directory containing manifest.json")
		outputRoot = fs.String("output-root", "", "output root directory containing built images (default ./output)")
		version    = fs.String("version", string(image.VersionStable), "image version to resolve: stable, unstable, or exact version dir")
		blockSize  = fs.Int64("block-size", tailcatimg.DefaultBlockSize, "preferred logical block size in bytes")
		verbose    = fs.Bool("verbose", false, "log tailcat transport diagnostics to stderr")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	var dir string
	if *imageDir != "" {
		abs, err := filepath.Abs(*imageDir)
		if err != nil {
			return err
		}
		dir = abs
	} else {
		if fs.NArg() != 1 {
			return errors.New("usage: ostopia serve [--image-dir=DIR | <image-id-or-alias>]")
		}
		outRoot := *outputRoot
		if outRoot == "" {
			wd, err := os.Getwd()
			if err != nil {
				return err
			}
			outRoot = filepath.Join(wd, "output")
		}
		b := reg.Lookup(fs.Arg(0))
		if b == nil {
			return fmt.Errorf("unknown image %q", fs.Arg(0))
		}
		img, err := image.ResolveVersion(outRoot, b.Spec(), image.Version(*version))
		if err != nil {
			return fmt.Errorf("%s: %w", b.Spec().ID(), err)
		}
		dir = filepath.Dir(img.Disk)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var logf func(string, ...any)
	if *verbose {
		logf = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "[tailcat] "+format+"\n", args...)
		}
	}
	srv, err := tailcatimg.Serve(ctx, dir, tailcatimg.ServeOptions{
		BlockSize: *blockSize,
		Logf:      logf,
	})
	if err != nil {
		return err
	}
	defer func() {
		st := srv.Handler().Stats()
		fmt.Fprintf(os.Stderr, "tailcat serve stopped: %d blocks (%d zero), %.1f MiB raw / %.1f MiB wire, %d boot-extents streams\n",
			st.BlocksServed, st.ZeroBlocksServed,
			float64(st.RawBytesServed)/(1<<20), float64(st.WireBytesServed)/(1<<20),
			st.BootExtentsServed)
		_ = srv.Close()
	}()

	info := srv.Handler().Info()
	fmt.Fprintf(os.Stderr, "serving %s (%s, logical=%.1f GiB, boot_extents=%v)\n",
		info.Manifest.ID, dir, float64(info.LogicalSize)/(1<<30), info.HasBootExtents)
	// Print only the tailcat capability address on stdout so callers and scripts
	// can capture line 1 directly.
	fmt.Println(srv.Addr())

	<-ctx.Done()
	return nil
}
