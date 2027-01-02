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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/tailcatimg"
	"github.com/tailscale/ostopia/vmboot"
)

func runBoot(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia boot", flag.ContinueOnError)
	var (
		backendFlag   = fs.String("backend", "", "VMM backend to use (qemu, thv-kvm, thv-nitro, mantsana); empty auto-detects")
		outputRoot    = fs.String("output-root", "", "output root directory for local built images (default ./output)")
		imageDir      = fs.String("image-dir", "", "boot a specific local image version directory directly")
		version       = fs.String("version", string(image.VersionStable), "image channel/version: stable, unstable, or exact local version dir")
		repoPrefix    = fs.String("repo-prefix", oci.DefaultRepoPrefix, "OCI repository prefix used when falling back to remote images")
		remoteOnly    = fs.Bool("remote", false, "boot directly from GHCR even if a local build exists under --output-root")
		sshPort       = fs.Int("ssh-port", 0, "localhost port forwarded to guest :22 (0 = auto)")
		timeout       = fs.Duration("timeout", 3*time.Minute, "boot-to-SSH timeout")
		qemuBin       = fs.String("qemu-bin", "", "override qemu-system-* binary path")
		thvBin        = fs.String("thv-bin", "", "override thv binary path")
		firmwareDir   = fs.String("firmware-dir", "", "directory containing VMM firmware blobs")
		ociCacheDir   = fs.String("oci-cache", "", "local cache directory for lazy OCI disk blocks (default ~/.cache/ostopia-oci)")
		arch          = fs.String("arch", "", "target architecture when booting a multi-arch OCI index ref")
		username      = fs.String("username", "", "optional OCI registry username (for private repos)")
		password      = fs.String("password", "", "optional OCI registry password/token (for private repos)")
		cmdStr        = fs.String("cmd", "", "run a single command over SSH, print output, then shut down and exit")
		gui           = fs.Bool("gui", false, "attach display/GPU and pass SMBIOS credential so desktop guests start graphical.target")
		vnc           = fs.String("vnc", "", "expose QEMU VNC display (e.g. 127.0.0.1:0); implies --gui")
		displaySocket = fs.String("display-socket", "", "Unix socket path for thv yardparty deskipc display/input server; implies --gui")
		displayWidth  = fs.Int("display-width", 1280, "display width in pixels for thv --display")
		displayHeight = fs.Int("display-height", 800, "display height in pixels for thv --display")
		cpus          = fs.Int("cpus", 0, "override guest vCPU count (0 = image profile default)")
		ram           = fs.String("ram", "", "override guest RAM size, e.g. 16G, 16384M, or MiB integer (empty = image profile default)")
		nested        = fs.Bool("nested", false, "enable nested virtualization on thv (--cpus ...,nested=on)")
		progress      = fs.Bool("progress", true, "show live inline download/boot status and guest console tail until SSH is ready")
		verbose       = fs.Bool("verbose", false, "stream detailed VMM and SSH output")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	outRoot := *outputRoot
	if outRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			outRoot = filepath.Join(wd, "output")
		}
	}

	if *imageDir == "" && (fs.NArg() == 0 || (fs.NArg() == 1 && fs.Arg(0) == "list")) {
		printBootTargets(reg, outRoot, *repoPrefix, image.Version(*version))
		return nil
	}

	var backends []vmboot.Backend
	if *backendFlag != "" {
		be, err := vmboot.ParseBackend(*backendFlag)
		if err != nil {
			return err
		}
		backends = []vmboot.Backend{be}
	}

	var target vmboot.BootTarget
	var fallbackOCIRef string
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
			return errors.New("usage: ostopia boot [flags] <image-or-oci-ref> | ostopia boot list")
		}
		arg := fs.Arg(0)
		if tailcatimg.IsRef(arg) {
			target.TailcatRef = arg
		} else if oci.IsRef(arg) {
			target.OCIRef = arg
		} else {
			wantArch := *arch
			if wantArch == "" {
				wantArch = runtime.GOARCH
			}
			b := reg.LookupForArch(arg, wantArch)
			if b == nil {
				return fmt.Errorf("unknown image %q (run 'ostopia boot list' to see available images and ghcr.io refs)", arg)
			}
			spec := b.Spec()
			diskSpec := vmboot.DiskImageSpec(spec)
			if diskSpec != spec {
				target.Spec = spec
			}
			if !*remoteOnly {
				if img, err := image.ResolveVersion(outRoot, diskSpec, image.Version(*version)); err == nil {
					target.ImageDir = filepath.Dir(img.Disk)
				}
			}
			if target.ImageDir == "" {
				if !isPublicGHCRImage(diskSpec) {
					return fmt.Errorf("%s is not published on public GHCR and no local build was found under %s", spec.ID(), outRoot)
				}
				ch := image.ChannelStable
				if image.Version(*version) == image.VersionUnstable {
					ch = image.ChannelUnstable
				}
				refs, err := oci.RefsForSpec(*repoPrefix, diskSpec, "", ch)
				if err != nil {
					return err
				}
				target.OCIRef = refs.Arch.String()
				if ch == image.ChannelStable {
					if urefs, err := oci.RefsForSpec(*repoPrefix, diskSpec, "", image.ChannelUnstable); err == nil {
						fallbackOCIRef = urefs.Arch.String()
					}
				}
			}
		}
	}

	var ramMB int
	if *ram != "" {
		var err error
		ramMB, err = parseRAMMB(*ram)
		if err != nil {
			return err
		}
	}

	opts := vmboot.Options{
		Backends:      backends,
		Timeout:       *timeout,
		QEMUBin:       *qemuBin,
		THVBin:        *thvBin,
		FirmwareDir:   *firmwareDir,
		OCICacheDir:   *ociCacheDir,
		OCIArch:       *arch,
		OCIClient:     ociClientFromFlags(*username, *password, false),
		GUI:           *gui || *vnc != "" || *displaySocket != "",
		VNC:           *vnc,
		DisplaySocket: *displaySocket,
		DisplayWidth:  *displayWidth,
		DisplayHeight: *displayHeight,
		CPUs:          *cpus,
		RAMMB:         ramMB,
		Nested:        *nested,
		Verbose:       *verbose,
		LogWriter:     os.Stderr,
	}

	label := target.OCIRef
	if label == "" {
		if target.TailcatRef != "" {
			label = "tailcat"
		} else {
			label = filepath.Base(filepath.Dir(target.ImageDir))
		}
	}
	var bp *bootProgress
	if *progress && !*verbose {
		bp = newBootProgress(os.Stderr, label, true)
		target.Hooks = bp.Hooks()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	vm, err := vmboot.Boot(ctx, target, opts)
	if err != nil && fallbackOCIRef != "" && strings.Contains(err.Error(), "not found") {
		if target.Hooks != nil && target.Hooks.OnPhase != nil {
			target.Hooks.OnPhase("stable not published; falling back to unstable...")
		} else {
			fmt.Fprintf(os.Stderr, "==> %s not published yet; falling back to %s\n", target.OCIRef, fallbackOCIRef)
		}
		target.OCIRef = fallbackOCIRef
		vm, err = vmboot.Boot(ctx, target, opts)
	}
	if err != nil {
		if bp != nil {
			bp.Finish(false)
		}
		return err
	}
	if bp != nil {
		bp.Finish(true)
	}
	defer func() {
		if vm.LazyDisk != nil {
			fmt.Fprintf(os.Stderr, "==> %s\n", formatOCISummary(vm.LazyDisk.Stats()))
		} else if vm.RemoteImage != nil {
			fmt.Fprintf(os.Stderr, "==> %s\n", formatTailcatSummary(vm.RemoteImage.Stats()))
		}
		_ = vm.Close()
	}()

	readySuffix := ""
	if vm.LazyDisk != nil {
		readySuffix = " (" + formatOCISummary(vm.LazyDisk.Stats()) + ")"
	} else if vm.RemoteImage != nil {
		readySuffix = " (" + formatTailcatSummary(vm.RemoteImage.Stats()) + ")"
	}
	passHint := fmt.Sprintf("password: %s", vm.Profile.SSHPassword)
	if vm.Profile.SSHPassword == "" {
		passHint = "empty password"
	}
	fmt.Fprintf(os.Stderr, "==> %s ready on %s in %v%s\n", vm.Spec.ID(), vm.Backend, vm.BootToSSH.Round(10*time.Millisecond), readySuffix)
	if !vm.Profile.NoSSH {
		fmt.Fprintf(os.Stderr, "    SSH: ssh -p %d -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null %s@127.0.0.1 (%s)\n",
			vm.SSHPort, vm.Profile.SSHUser, passHint)
	}
	if vm.DisplaySocket != "" {
		fmt.Fprintf(os.Stderr, "    Display: unix://%s (yardparty deskipc)\n", vm.DisplaySocket)
	}
	if *vnc != "" {
		fmt.Fprintf(os.Stderr, "    VNC: %s\n", *vnc)
	}

	fp := newFaultProgress(os.Stderr, vm.LazyDisk, vm.RemoteImage, *progress && !*verbose)
	defer fp.Stop()

	if *cmdStr != "" {
		out, err := vm.RunSSH(*cmdStr)
		fp.Stop()
		if out != "" {
			fmt.Print(out)
		}
		return err
	}

	fmt.Fprintf(os.Stderr, "==> VM is running; press Ctrl-C to power off and clean up.\n")
	<-ctx.Done()
	fp.Stop()
	fmt.Fprintf(os.Stderr, "\n==> Shutting down %s...\n", vm.Spec.ID())
	return nil
}

// parseRAMMB parses a guest RAM size such as "16G", "16GiB", "16384M",
// "16384MiB", or a bare MiB integer into MiB.
func parseRAMMB(s string) (int, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, nil
	}
	upper := strings.ToUpper(raw)
	mult := 1
	numStr := upper
	switch {
	case strings.HasSuffix(upper, "GIB"):
		mult = 1024
		numStr = strings.TrimSuffix(upper, "GIB")
	case strings.HasSuffix(upper, "GB"):
		mult = 1024
		numStr = strings.TrimSuffix(upper, "GB")
	case strings.HasSuffix(upper, "G"):
		mult = 1024
		numStr = strings.TrimSuffix(upper, "G")
	case strings.HasSuffix(upper, "MIB"):
		numStr = strings.TrimSuffix(upper, "MIB")
	case strings.HasSuffix(upper, "MB"):
		numStr = strings.TrimSuffix(upper, "MB")
	case strings.HasSuffix(upper, "M"):
		numStr = strings.TrimSuffix(upper, "M")
	}
	n, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid --ram value %q (want e.g. 16G, 16384M, or MiB integer)", s)
	}
	return n * mult, nil
}

// isPublicGHCRImage reports whether spec has its own OCI image published by
// the public GitHub Actions workflow to ghcr.io/tailscale/ostopia.
// Shared-image boot variants (where vmboot.DiskImageSpec(spec) != spec) reuse
// their base image's OCI artifact and do not publish a duplicate.
func isPublicGHCRImage(spec image.Spec) bool {
	if vmboot.DiskImageSpec(spec) != spec {
		return false
	}
	return spec.OS != "windows" && spec.OS != "aix" && spec.OS != "macos"
}

func hasExplicitArch(name string) bool {
	for _, suf := range []string{"-amd64", "-arm64", "-s390x", "-ppc64", "-386", "-riscv64"} {
		if strings.HasSuffix(name, suf) {
			return true
		}
	}
	return false
}

func printBootTargets(reg *ostopia.Registry, outRoot, repoPrefix string, ver image.Version) {
	ch := image.ChannelStable
	if ver == image.VersionUnstable {
		ch = image.ChannelUnstable
	}
	fmt.Println("Usage:")
	fmt.Println("  ostopia boot [flags] <image-or-alias-or-ghcr-ref>")
	fmt.Println("  ostopia boot list [--version=stable|unstable]")
	fmt.Println()
	fmt.Println("Passing an image ID or short alias (e.g. 'ostopia boot freebsd') boots a local")
	fmt.Println("build under --output-root if present, or lazy-boots directly from GHCR.")
	fmt.Println()
	fmt.Printf("%-30s %-52s %s\n", "IMAGE", "GHCR REF", "ALIASES / LOCAL")
	for _, id := range reg.IDs() {
		b := reg.Lookup(id)
		spec := b.Spec()
		refStr := "(local only)"
		diskSpec := vmboot.DiskImageSpec(spec)
		if isPublicGHCRImage(diskSpec) {
			if refs, err := oci.RefsForSpec(repoPrefix, diskSpec, "", ch); err == nil {
				refStr = refs.Arch.String()
			}
		}
		var notes []string
		if aliases := b.Aliases(); len(aliases) > 0 {
			notes = append(notes, strings.Join(aliases, ", "))
		}
		if outRoot != "" {
			if _, err := image.ResolveVersion(outRoot, spec, ver); err == nil {
				notes = append(notes, "[local]")
			}
		}
		fmt.Printf("%-30s %-52s %s\n", id, refStr, strings.Join(notes, " "))
	}
}
