// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package redox builds Redox OS 0.9.0 amd64 QCOW2 images (server and desktop)
// from the upstream nightly disk images.
//
// Upstream ships no SSH server and Redox's own package tooling is unreachable
// from CI (static.redox-os.org sits behind a Cloudflare bot challenge that
// blocks datacenter IPs), so the builder mirrors the base images and two small
// GOOS=redox helpers to ghcr.io and injects them into the image's RedoxFS
// partition offline:
//
//	cisshd    a pure-Go SSH server (guests/redox/cisshd), started by an
//	          injected /usr/lib/init.d/20_sshd so it comes up on every boot
//	poweroff  asks the kernel for an ACPI S5 shutdown via /scheme/sys/kstop
//
// The binaries are cross-compiled with the GOOS=redox Go toolchain
// (https://github.com/bradfitz/go/tree/bradfitz/redox) and pushed as prebuilt
// artifacts so image builds do not need to compile a Go tree; see the cisshd
// package for the build recipe.
//
// File injection goes through redoxfs-inject (guests/redox/inject.rs), a small
// Rust tool built in Docker against the pinned redoxfs commit, which opens the
// RedoxFS filesystem directly on the disk image with no mounting.
package redox

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

// The upstream nightlies these images are pinned to: Redox's build server
// images from 2026-12-25 (build 631). The 0.9.0-era netstack could not serve
// inbound TCP connections (accepted sockets never delivered data to
// userspace), which was fixed upstream during 2026; anything older than this
// cannot host SSH.
const (
	nightlyDate  = "2026-12-25"
	nightlyBuild = "631"
	redoxVersion = "0.9.0"

	serverZSTName    = "redox_server_x86_64_" + nightlyDate + "_" + nightlyBuild + "_harddrive.img.zst"
	serverZSTSHA256  = "4677560127d5fae49d815485e36bc24afbe0ae49f17ec3281853a4ef3c6c2193"
	serverImageRef   = "ghcr.io/tailscale/ostopia/upstream-mirrors:redox-server-nightly-" + nightlyDate + "-" + nightlyBuild
	desktopZSTName   = "redox_desktop_x86_64_" + nightlyDate + "_" + nightlyBuild + "_harddrive.img.zst"
	desktopZSTSHA256 = "81fc1c5a02189acb0e7e66710e1d5ad5ec40414495f497c3547e017ef6e00c59"
	desktopImageRef  = "ghcr.io/tailscale/ostopia/upstream-mirrors:redox-desktop-nightly-" + nightlyDate + "-" + nightlyBuild

	cisshdRef      = "ghcr.io/tailscale/ostopia/upstream-mirrors:redox-cisshd-v3"
	cisshdSHA256   = "f5d389b014a5adaa6ec347bd85651174e722f6ff7f10157c57ba2f11693329ac"
	poweroffRef    = "ghcr.io/tailscale/ostopia/upstream-mirrors:redox-poweroff-v1"
	poweroffSHA256 = "19aae73fa60276529a219acfdb28bfa434b17d845a020f2e261896b553468cdc"

	// Prebuilt Redox kernel, initfs, pcid, virtio-netd, and virtio-netd.toml
	// built from the 11-patch quilt in guests/redox/patches/{kernel,base}/
	// (against kernel@6875d39e and base@9df92262) for modern VirtIO 1.0,
	// MSI-X, MCFG multi-bus PCI, COM1 LSR probe, x2APIC MADT, and LAPIC timer.
	nitroTarName   = "redox-nitro-v1.tar.zst"
	nitroTarRef    = "ghcr.io/tailscale/ostopia/upstream-mirrors:redox-nitro-v1"
	nitroTarSHA256 = "e109b22cdd21b1493c788310d32bff914931bfda5667917de4aa313cbafe1338"
)

//go:embed Dockerfile.inject
var dockerfileInject []byte

//go:embed Cargo.inject.toml
var cargoInjectToml []byte

//go:embed Cargo.lock
var cargoLock []byte

//go:embed inject.rs
var injectRS []byte

// initdSSHD is the init.d entry Redox's init runs after the network stack
// (10_net) and before the consoles (30_console). Redox's init splits lines on
// spaces with no quoting, so the flags must stay space-free. cisshd re-execs
// itself with --worker so this line returns immediately.
const initdSSHD = "/usr/bin/cisshd --listen=0.0.0.0:22 --user=root --password=admin --shell=/usr/bin/bash --host-key=/tmp/cisshd_host_ed25519"

// shadowContent replaces /etc/shadow so root's password is "admin" (the
// upstream nightly sets "password"), matching the SSH credentials. The
// upstream file is exactly this with a different argon2id hash:
//
//	nobody;
//	root;$argon2id$v=19$m=19456,t=2,p=1$<20-char salt>$<43-char hash>
//	user;
//
// The hash must stay the same length so redoxfs-inject's --write can swap the
// file in place. Regenerate it with argon2id v19, m=19456, t=2, p=1, a
// 15-byte salt, and a 32-byte hash.
const shadowContent = "nobody;\n" +
	"root;$argon2id$v=19$m=19456,t=2,p=1$b3N0b3BpYS1zYWx0LTEh$Q//TwrWqoXeN5d0KiYn3Ffn27nkc9XHRchoYS+q3+EE\n" +
	"user;\n"

// variant describes one Redox image flavor (server or desktop).
type variant struct {
	name       string // "server" or "desktop", as upstream names the images
	spec       image.Spec
	baseZST    string
	baseSHA256 string
	baseRef    string
}

var (
	serverVariant = variant{
		name:       "server",
		spec:       image.Spec{OS: "redox", Version: redoxVersion, Arch: "amd64"},
		baseZST:    serverZSTName,
		baseSHA256: serverZSTSHA256,
		baseRef:    serverImageRef,
	}
	desktopVariant = variant{
		name:       "desktop",
		spec:       image.Spec{OS: "redox", Distro: "desktop", Version: redoxVersion, Arch: "amd64"},
		baseZST:    desktopZSTName,
		baseSHA256: desktopZSTSHA256,
		baseRef:    desktopImageRef,
	}
)

type builder struct{ v variant }

// New returns the builder for the Redox OS 0.9.0 server (amd64) image.
func New() ostopia.Builder { return builder{serverVariant} }

// NewDesktop returns the builder for the Redox OS 0.9.0 desktop (amd64) image,
// which boots into the orbital graphical login.
func NewDesktop() ostopia.Builder { return builder{desktopVariant} }

func (b builder) Spec() image.Spec { return b.v.spec }

func (b builder) Aliases() []string {
	if b.v.name == "desktop" {
		return []string{"redox-desktop"}
	}
	return []string{"redox"}
}

func (b builder) Desc() string {
	return "Redox OS " + redoxVersion + " " + b.v.name + " (nightly " + nightlyDate + ", build " + nightlyBuild + ")"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "redox-image", nightlyDate+"-"+nightlyBuild)
	baseZST := filepath.Join(cacheDir, b.v.baseZST)
	cisshdPath := filepath.Join(cacheDir, "cisshd")
	poweroffPath := filepath.Join(cacheDir, "poweroff")
	nitroTarPath := filepath.Join(cacheDir, nitroTarName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         b.v.spec,
		RequiredBins: []string{"zstd", "tar", "docker"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:   baseZST,
				OCIRef: b.v.baseRef,
				SHA256: b.v.baseSHA256,
			},
			{
				Dest:   cisshdPath,
				OCIRef: cisshdRef,
				SHA256: cisshdSHA256,
			},
			{
				Dest:   poweroffPath,
				OCIRef: poweroffRef,
				SHA256: poweroffSHA256,
			},
			{
				Dest:   nitroTarPath,
				OCIRef: nitroTarRef,
				SHA256: nitroTarSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       b.v.spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, baseZST, cisshdPath, poweroffPath, nitroTarPath, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, baseZST, cisshdPath, poweroffPath, nitroTarPath, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "redox-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	rawDisk := filepath.Join(tmpDir, "harddrive.img")
	tc.Logf("decompressing %s...", filepath.Base(baseZST))
	if err := tc.Command(ctx, "zstd", "-d", "-o", rawDisk, baseZST); err != nil {
		return fmt.Errorf("decompressing base image: %w", err)
	}

	// Assemble the host trees that redoxfs-inject copies into the image.
	// archive_at preserves host file modes, so set them here.
	usrBinDir := filepath.Join(tmpDir, "inject-usrbin")
	if err := os.MkdirAll(usrBinDir, 0o755); err != nil {
		return err
	}
	for _, src := range []string{cisshdPath, poweroffPath} {
		dst := filepath.Join(usrBinDir, filepath.Base(src))
		if err := copyFile(src, dst, 0o755); err != nil {
			return err
		}
	}
	initdDir := filepath.Join(tmpDir, "inject-initd")
	if err := os.MkdirAll(initdDir, 0o755); err != nil {
		return err
	}
	initdPath := filepath.Join(initdDir, "20_sshd")
	if err := os.WriteFile(initdPath, []byte(initdSSHD+"\n"), 0o644); err != nil {
		return err
	}

	// Build the redoxfs-inject tool in Docker (its redoxfs dependency is only
	// fetchable as a git dependency, and this keeps builds independent of the
	// host's Rust toolchain), then run it against the disk image.
	injectDir := filepath.Join(tmpDir, "inject-tool")
	srcDir := filepath.Join(injectDir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return err
	}
	files := map[string][]byte{
		filepath.Join(injectDir, "Dockerfile"): dockerfileInject,
		filepath.Join(injectDir, "Cargo.toml"): cargoInjectToml,
		filepath.Join(injectDir, "Cargo.lock"): cargoLock,
		filepath.Join(srcDir, "main.rs"):       injectRS,
	}
	for path, content := range files {
		if err := os.WriteFile(path, content, 0o644); err != nil {
			return err
		}
	}
	tag := "ostopia-redoxfs-inject:1"
	tc.Logf("building redoxfs-inject tool in Docker image %s...", tag)
	buildCmd := exec.CommandContext(ctx, "docker", "build", "-q", "-t", tag, injectDir)
	if err := tc.RunCmd(ctx, buildCmd); err != nil {
		return fmt.Errorf("docker build redoxfs-inject: %w", err)
	}

	for _, inj := range []struct{ guestDir, hostDir string }{
		{"/usr/bin", usrBinDir},
		{"/usr/lib/init.d", initdDir},
	} {
		tc.Logf("injecting %s into %s...", filepath.Base(inj.hostDir), inj.guestDir)
		args := []string{"run", "--rm", "-v", tmpDir + ":/work", tag,
			"/work/" + filepath.Base(rawDisk), inj.guestDir, "/work/" + filepath.Base(inj.hostDir)}
		if err := tc.Command(ctx, "docker", args...); err != nil {
			return fmt.Errorf("injecting %s: %w", inj.guestDir, err)
		}
	}

	// Give root the standard OStopia CI password so the serial getty and the
	// desktop greeter accept the same credentials as SSH. The shadow file is
	// replaced same-length (see shadowContent).
	shadowPath := filepath.Join(tmpDir, "shadow")
	if err := os.WriteFile(shadowPath, []byte(shadowContent), 0o644); err != nil {
		return err
	}
	tc.Logf("setting root password...")
	args := []string{"run", "--rm", "-v", tmpDir + ":/work", tag,
		"--write", "/work/" + filepath.Base(rawDisk), "/etc/shadow", "/work/" + filepath.Base(shadowPath)}
	if err := tc.Command(ctx, "docker", args...); err != nil {
		return fmt.Errorf("setting root password: %w", err)
	}

	// Extract and inject the Nitro/VirtIO 1.0/MSI-X kernel, initfs, pcid,
	// virtio-netd, and virtio-netd.toml built from guests/redox/patches/.
	nitroDir := filepath.Join(tmpDir, "nitro-artifacts")
	if err := os.MkdirAll(nitroDir, 0o755); err != nil {
		return err
	}
	tc.Logf("extracting %s...", filepath.Base(nitroTarPath))
	if err := tc.Command(ctx, "tar", "--zstd", "-xf", nitroTarPath, "-C", nitroDir); err != nil {
		return fmt.Errorf("extracting %s: %w", nitroTarPath, err)
	}
	for _, repl := range []struct{ guestPath, name string }{
		{"/usr/lib/boot/kernel", "kernel"},
		{"/usr/lib/boot/initfs", "initfs"},
		{"/usr/bin/pcid", "pcid"},
		{"/usr/lib/drivers/virtio-netd", "virtio-netd"},
		{"/usr/lib/pcid.d/virtio-netd.toml", "virtio-netd.toml"},
	} {
		tc.Logf("replacing %s with patched Nitro artifact...", repl.guestPath)
		wargs := []string{"run", "--rm", "-v", tmpDir + ":/work", tag,
			"--write", "/work/" + filepath.Base(rawDisk), repl.guestPath, "/work/nitro-artifacts/" + repl.name}
		if err := tc.Command(ctx, "docker", wargs...); err != nil {
			return fmt.Errorf("replacing %s: %w", repl.guestPath, err)
		}
	}

	tc.Logf("patching BIOS bootloader to auto-select the best video mode...")
	if err := patchBootloaderAutoBoot(rawDisk); err != nil {
		return fmt.Errorf("patching BIOS bootloader: %w", err)
	}

	tc.Logf("compacting zstd qcow2 -> %s", outQCOW2)
	if err := qemubuild.CompactQCOW2(ctx, tc, rawDisk, outQCOW2); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	fi, err := os.Stat(outQCOW2)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, mode)
}

// patchBootloaderAutoBoot patches the BIOS bootloader partition (GPT partition
// 1, sectors 34..2048) so it automatically confirms the default best video
// mode instead of blocking forever on a keyboard press when a VGA display is
// attached.
//
// In redox-os/bootloader's asm/x86-unknown-none/thunk.asm, the four real-mode
// BIOS interrupt stubs sit back-to-back as:
//
//	cd 10 c3  ; int 0x10; ret
//	cd 13 c3  ; int 0x13; ret
//	cd 15 c3  ; int 0x15; ret
//	cd 16 c3  ; int 0x16; ret  (keyboard read used by select_mode)
//
// Replacing `int 0x16` (cd 16) with `mov ah, 0x1c` (b4 1c) makes get_key
// immediately return the Enter scan code (0x1C), so GUI boots skip the mode
// prompt and come up hands-free.
func patchBootloaderAutoBoot(rawDisk string) error {
	const (
		biosPartOffset = 34 * 512
		biosPartSize   = 2014 * 512
	)
	orig := []byte{0xcd, 0x10, 0xc3, 0xcd, 0x13, 0xc3, 0xcd, 0x15, 0xc3, 0xcd, 0x16, 0xc3}
	patched := []byte{0xcd, 0x10, 0xc3, 0xcd, 0x13, 0xc3, 0xcd, 0x15, 0xc3, 0xb4, 0x1c, 0xc3}

	f, err := os.OpenFile(rawDisk, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, biosPartSize)
	if _, err := f.ReadAt(buf, biosPartOffset); err != nil {
		return fmt.Errorf("reading BIOS partition: %w", err)
	}
	idx := bytes.Index(buf, orig)
	if idx < 0 {
		return fmt.Errorf("BIOS thunk16 signature not found in sectors 34..2048")
	}
	if bytes.Index(buf[idx+1:], orig) >= 0 {
		return fmt.Errorf("BIOS thunk16 signature matched more than once")
	}
	if _, err := f.WriteAt(patched, biosPartOffset+int64(idx)); err != nil {
		return fmt.Errorf("writing patched thunk16: %w", err)
	}
	return nil
}
