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
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/imgtest"
	"github.com/tailscale/ostopia/oci"
)

func runBoot(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia boot", flag.ContinueOnError)
	var (
		backendFlag = fs.String("backend", "", "VMM backend to use (qemu, thv-kvm, thv-nitro); empty auto-detects")
		outputRoot  = fs.String("output-root", "", "output root directory for local built images (default ./output)")
		imageDir    = fs.String("image-dir", "", "boot a specific local image version directory directly")
		version     = fs.String("version", string(image.VersionStable), "local image version: stable, unstable, or exact version dir")
		sshPort     = fs.Int("ssh-port", 0, "localhost port forwarded to guest :22 (0 = auto)")
		timeout     = fs.Duration("timeout", 3*time.Minute, "boot-to-SSH timeout")
		qemuBin     = fs.String("qemu-bin", "", "override qemu-system-* binary path")
		thvBin      = fs.String("thv-bin", "", "override thv binary path")
		firmwareDir = fs.String("firmware-dir", "", "directory containing VMM firmware blobs")
		ociCacheDir = fs.String("oci-cache", "", "local cache directory for lazy OCI disk blocks (default ~/.cache/ostopia-oci)")
		arch        = fs.String("arch", "", "target architecture when booting a multi-arch OCI index ref")
		username    = fs.String("username", "", "optional OCI registry username (for private repos)")
		password    = fs.String("password", "", "optional OCI registry password/token (for private repos)")
		cmdStr      = fs.String("cmd", "", "run a single command over SSH, print output, then shut down and exit")
		verbose     = fs.Bool("verbose", false, "stream detailed VMM and SSH output")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	var backends []imgtest.Backend
	if *backendFlag != "" {
		be, err := imgtest.ParseBackend(*backendFlag)
		if err != nil {
			return err
		}
		backends = []imgtest.Backend{be}
	}

	var target imgtest.BootTarget
	target.SSHPort = *sshPort
	switch {
	case *imageDir != "":
		abs, err := filepath.Abs(*imageDir)
		if err != nil {
			return err
		}
		target.ImageDir = abs
	default:
		if fs.NArg() != 1 {
			return errors.New("usage: ostopia boot [--backend=qemu|thv-kvm|thv-nitro] [--cmd=CMD] <image-or-oci-ref>")
		}
		arg := fs.Arg(0)
		if oci.IsRef(arg) {
			target.OCIRef = arg
		} else {
			b := reg.Lookup(arg)
			if b == nil {
				return fmt.Errorf("unknown image %q", arg)
			}
			outRoot := *outputRoot
			if outRoot == "" {
				wd, err := os.Getwd()
				if err != nil {
					return err
				}
				outRoot = filepath.Join(wd, "output")
			}
			img, err := image.ResolveVersion(outRoot, b.Spec(), image.Version(*version))
			if err != nil {
				return fmt.Errorf("%s: %w", b.Spec().ID(), err)
			}
			target.ImageDir = filepath.Dir(img.Disk)
		}
	}

	opts := imgtest.Options{
		Backends:    backends,
		Timeout:     *timeout,
		QEMUBin:     *qemuBin,
		THVBin:      *thvBin,
		FirmwareDir: *firmwareDir,
		OCICacheDir: *ociCacheDir,
		OCIArch:     *arch,
		OCIClient:   ociClientFromFlags(*username, *password, false),
		Verbose:     *verbose,
		LogWriter:   os.Stderr,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	vm, err := imgtest.Boot(ctx, target, opts)
	if err != nil {
		return err
	}
	defer func() {
		if vm.LazyDisk != nil {
			fmt.Fprintf(os.Stderr, "==> OCI lazy disk stats: %d range fetches, %d cache hits\n",
				vm.LazyDisk.PhysicalReader().RangeFetches.Load(),
				vm.LazyDisk.PhysicalReader().CacheHits.Load())
		}
		_ = vm.Close()
	}()

	fmt.Fprintf(os.Stderr, "==> %s ready on %s in %v\n", vm.Spec.ID(), vm.Backend, vm.BootToSSH.Round(10*time.Millisecond))
	fmt.Fprintf(os.Stderr, "    SSH: ssh -p %d -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null %s@127.0.0.1 (password: %s)\n",
		vm.SSHPort, vm.Profile.SSHUser, vm.Profile.SSHPassword)

	if *cmdStr != "" {
		out, err := vm.RunSSH(*cmdStr)
		if out != "" {
			fmt.Print(out)
		}
		return err
	}

	fmt.Fprintf(os.Stderr, "==> VM is running; press Ctrl-C to power off and clean up.\n")
	<-ctx.Done()
	fmt.Fprintf(os.Stderr, "\n==> Shutting down %s...\n", vm.Spec.ID())
	return nil
}
