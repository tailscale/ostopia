// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package ninefront builds 9front (Plan 9 amd64 and arm64) QCOW2 images for
// QEMU-based CI VMs from 9front's release qcow2 images.
//
// It drives the guest over its serial console: it installs cisshd and starts
// it, along with DHCP, at boot, makes the boot loader stop prompting, and then
// boots the result and runs cicheck over SSH to check that it works.
//
// Because upstream Go does not yet support plan9/arm64, the arm64 builder uses
// prebuilt cisshd and cicheck binaries cross-compiled with portago
// (https://github.com/go4org/portago) and mirrored to ghcr.io, or compiled
// locally when --extra=portago-bin=/path/to/go is provided.
package ninefront

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	_ "embed"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

//go:embed msix.patch
var msixPatch []byte

//go:embed arm64-acpi.patch
var arm64AcpiPatch []byte

const (
	// ninefrontRelease pins 9front's release qcow2 images. Because 9front
	// publishes no checksums, the SHA-256 constants pin the gzipped images.
	ninefrontRelease   = "11952"
	amd64ImageName     = "9front-" + ninefrontRelease + ".amd64.qcow2"
	amd64ImageURL      = "https://9front.org/iso/" + amd64ImageName + ".gz"
	amd64ImageGzSHA256 = "3c1b57c4b609525e76cb0abac48bc657f71187fd3506674dba4e49b42141729c"
	arm64ImageName     = "9front-" + ninefrontRelease + ".arm64.qcow2"
	arm64ImageURL      = "https://9front.org/iso/" + arm64ImageName + ".gz"
	arm64ImageGzSHA256 = "1199debe5e9cadadb9d143c9f64ef02c8a8010e173ebbff69aeaa23dff1a7457"

	// Prebuilt plan9/arm64 helpers cross-compiled with portago
	// (https://github.com/go4org/portago) and mirrored to ghcr.io.
	arm64CISSHDRef     = "ghcr.io/tailscale/ostopia/upstream-mirrors:plan9-arm64-cisshd-v1"
	arm64CISSHDSHA256  = "bc343233de2b660369a8d7310e919cb8644390663978313c62f07967073f7a13"
	arm64CICheckRef    = "ghcr.io/tailscale/ostopia/upstream-mirrors:plan9-arm64-cicheck-v1"
	arm64CICheckSHA256 = "ebd35d6665d326dc8387de76dcb660eacd52af5393a105d8ae4786627598e666"

	// arm64Plan9IniAddr is CONFADDR (VDRAM + 0x10000) in 9front's
	// /sys/src/9/arm64/mem.h, where 9qemu reads plan9.ini.
	arm64Plan9IniAddr = "0x40010000"

	// arm64FatStartSector and arm64FatSectors locate the 9fat FAT32 partition
	// in 9front-11952.arm64.qcow2 so 9qemu.u can be extracted for the initial
	// QEMU direct-kernel boot without U-Boot.
	arm64FatStartSector = 8064
	arm64FatSectors     = 193536

	// sshUser and sshPass are the CI guest's login credentials.
	sshUser = "glenda"
	sshPass = "glenda123"

	// slirpHost is the host's address as seen from QEMU user networking.
	slirpHost = "10.0.2.2"

	// plan9iniFile is written next to disk.qcow2 for QEMU to boot directly.
	plan9iniFile = "plan9.ini"
)

type variant struct {
	arch          string
	spec          image.Spec
	aliases       []string
	imageName     string
	imageURL      string
	imageGzSHA256 string
	kernelFile    string
	binDir        string // "/amd64/bin" or "/arm64/bin"
	prompt        string // console shell prompt
}

var (
	amd64Variant = variant{
		arch:          "amd64",
		spec:          image.Spec{OS: "plan9", Distro: "9front", Arch: "amd64"},
		aliases:       []string{"9front", "plan9-9front"},
		imageName:     amd64ImageName,
		imageURL:      amd64ImageURL,
		imageGzSHA256: amd64ImageGzSHA256,
		kernelFile:    "9pc64",
		binDir:        "/amd64/bin",
		prompt:        "term% ",
	}
	arm64Variant = variant{
		arch:          "arm64",
		spec:          image.Spec{OS: "plan9", Distro: "9front", Arch: "arm64"},
		aliases:       []string{"9front-arm64", "plan9-9front-arm64"},
		imageName:     arm64ImageName,
		imageURL:      arm64ImageURL,
		imageGzSHA256: arm64ImageGzSHA256,
		kernelFile:    "9qemu.u",
		binDir:        "/arm64/bin",
		// 9qemu has no #m mouse device, so /usr/glenda/lib/profile exits before
		// overriding prompt and init restarts /bin/rc with the default "% ".
		prompt: "% ",
	}
)

type builder struct{ v variant }

// New returns the builder for the 9front (Plan 9 amd64) CI guest image.
func New() ostopia.Builder { return builder{amd64Variant} }

// NewARM64 returns the builder for the 9front (Plan 9 arm64) CI guest image.
func NewARM64() ostopia.Builder { return builder{arm64Variant} }

func (b builder) Spec() image.Spec  { return b.v.spec }
func (b builder) Aliases() []string { return b.v.aliases }
func (b builder) Desc() string      { return "Plan 9 (9front)" }

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "9front-image")
	baseImage := filepath.Join(cacheDir, b.v.imageName)
	downloads := []ostopia.DownloadSpec{
		{
			Dest:       baseImage,
			URL:        b.v.imageURL,
			SHA256:     b.v.imageGzSHA256,
			Decompress: ostopia.CompressGzip,
		},
	}
	reqBins := []string{"patch"}
	prebuiltCISSHD := ""
	prebuiltCICheck := ""
	if b.v.arch == "arm64" {
		reqBins = []string{"patch", "mcopy"}
		if cfg.ExtraOr("portago-bin", "") == "" {
			prebuiltCISSHD = filepath.Join(cacheDir, "plan9-arm64-cisshd")
			prebuiltCICheck = filepath.Join(cacheDir, "plan9-arm64-cicheck")
			downloads = append(downloads,
				ostopia.DownloadSpec{
					Dest:   prebuiltCISSHD,
					OCIRef: arm64CISSHDRef,
					SHA256: arm64CISSHDSHA256,
				},
				ostopia.DownloadSpec{
					Dest:   prebuiltCICheck,
					OCIRef: arm64CICheckRef,
					SHA256: arm64CICheckSHA256,
				},
			)
		}
	}

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         b.v.spec,
		RequiredBins: reqBins,
		Downloads:    downloads,
		Manifest: ostopia.ManifestSpec{
			Spec:       b.v.spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: b.v.kernelFile,
			InitrdFile: plan9iniFile,
		},
		UploadFiles: []string{"disk.qcow2", b.v.kernelFile, plan9iniFile},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return b.v.buildImage(ctx, tc, cfg, baseImage, prebuiltCISSHD, prebuiltCICheck, vd)
		},
	})
	return nil
}

func (v variant) cisshdCmd() string {
	return v.binDir + "/cisshd '--password=" + sshPass + "'"
}

func (v variant) buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImage, prebuiltCISSHD, prebuiltCICheck string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "9front-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	cisshdPath := prebuiltCISSHD
	cicheckPath := prebuiltCICheck
	if v.arch == "amd64" {
		cisshdPath = filepath.Join(tmpDir, "cisshd")
		cicheckPath = filepath.Join(tmpDir, "cicheck")
		tc.Logf("building plan9/amd64 cisshd")
		if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "plan9", "amd64", "-s -w"); err != nil {
			return fmt.Errorf("building cisshd: %w", err)
		}
		tc.Logf("building plan9/amd64 cicheck")
		if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cicheck", cicheckPath, "plan9", "amd64", "-s -w"); err != nil {
			return fmt.Errorf("building cicheck: %w", err)
		}
	} else if portagoBin := cfg.ExtraOr("portago-bin", ""); portagoBin != "" {
		cisshdPath = filepath.Join(tmpDir, "cisshd")
		cicheckPath = filepath.Join(tmpDir, "cicheck")
		if err := buildWithPortago(ctx, tc, portagoBin, "./guests/plan9/cisshd", cisshdPath); err != nil {
			return fmt.Errorf("building plan9/arm64 cisshd with portago: %w", err)
		}
		if err := buildWithPortago(ctx, tc, portagoBin, "./guests/plan9/cicheck", cicheckPath); err != nil {
			return fmt.Errorf("building plan9/arm64 cicheck with portago: %w", err)
		}
	}

	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")
	outDisk := filepath.Join(vd.Dir, "disk.qcow2")

	if err := qemubuild.CopyFile(baseImage, outDisk); err != nil {
		return fmt.Errorf("copying base image: %w", err)
	}

	if err := v.configure(ctx, tc, tmpDir, outDisk, cisshdPath, cicheckPath, ramMB, cpus); err != nil {
		return fmt.Errorf("configuring 9front: %w", err)
	}
	if err := v.verify(ctx, tc, tmpDir, outDisk, ramMB, cpus); err != nil {
		return fmt.Errorf("verifying 9front: %w", err)
	}

	if fi, err := os.Stat(outDisk); err == nil {
		tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func buildWithPortago(ctx context.Context, tc *buildy.TargetContext, goBin, pkg, outPath string) error {
	tc.Logf("building plan9/arm64 %s with %s", pkg, goBin)
	cmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-ldflags=-s -w", "-o", outPath, pkg)
	// Strip any inherited GOROOT (for example when invoked via "go run") so
	// portago resolves its own toolchain binaries and stdlib.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOROOT=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GOOS=plan9", "GOARCH=arm64", "CGO_ENABLED=0", "GOTOOLCHAIN=local")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

// extractARM64Kernel extracts 9qemu.u from outDisk's 9fat FAT32 partition so
// QEMU can direct-boot the arm64 image during configure() without U-Boot.
func extractARM64Kernel(ctx context.Context, tc *buildy.TargetContext, diskPath, tmpDir, dstPath string) error {
	fatImg := filepath.Join(tmpDir, "9fat.img")
	defer os.Remove(fatImg)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"),
		"dd", "if="+diskPath, "of="+fatImg, "bs=512",
		fmt.Sprintf("skip=%d", arm64FatStartSector),
		fmt.Sprintf("count=%d", arm64FatSectors),
	); err != nil {
		return fmt.Errorf("extracting 9fat partition: %w", err)
	}
	if err := tc.Command(ctx, "mcopy", "-o", "-i", fatImg, "::/9qemu.u", dstPath); err != nil {
		return fmt.Errorf("extracting 9qemu.u from 9fat: %w", err)
	}
	return nil
}

// configure boots the image, installs and sets up cisshd, copies out the
// kernel and plan9.ini next to outDisk, and halts the VM.
func (v variant) configure(ctx context.Context, tc *buildy.TargetContext, tmpDir, outDisk, cisshdPath, cicheckPath, ramMB, cpus string) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	mux := http.NewServeMux()
	bins := map[string]string{"cisshd": cisshdPath, "cicheck": cicheckPath}
	for name, p := range bins {
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, p)
		})
	}
	patchSrcDir := filepath.Join(tmpDir, "ksrc")
	mux.Handle("/ksrc/", http.StripPrefix("/ksrc/", http.FileServer(http.Dir(patchSrcDir))))
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	var bootExtra []string
	if v.arch == "arm64" {
		bootKernel := filepath.Join(tmpDir, "boot-9qemu.u")
		if err := extractARM64Kernel(ctx, tc, outDisk, tmpDir, bootKernel); err != nil {
			return err
		}
		// Give 9qemu 2 GiB RAM (*maxmem=0xc0000000 above 0x40000000) during
		// configure() so Go binaries (cisshd) do not hit 9qemu's 128 MiB default.
		bootIni := filepath.Join(tmpDir, "boot-plan9.ini")
		if err := os.WriteFile(bootIni, []byte("console=0\nvgasize=text\n*maxmem=0xc0000000\n*ncpu="+cpus+"\n"), 0o644); err != nil {
			return err
		}
		bootExtra = []string{
			"-kernel", bootKernel,
			"-device", fmt.Sprintf("loader,file=%s,addr=%s", bootIni, arm64Plan9IniAddr),
		}
	}

	vm, sshPort, err := v.startVM(ctx, tc, tmpDir, "9front-build", outDisk, ramMB, cpus, bootExtra)
	if err != nil {
		return err
	}
	defer vm.kill()
	con := vm.con
	if err := con.bootToShell(); err != nil {
		return err
	}

	// The image does not configure networking unless /lib/ndb names it.
	if _, err := con.run("ip/ipconfig"); err != nil {
		return err
	}
	for name, p := range bins {
		dst := v.binDir + "/" + name
		if _, err := con.run(fmt.Sprintf("hget http://%s:%d/%s >%s", slirpHost, port, name, dst)); err != nil {
			return err
		}
		if _, err := con.run("chmod 775 " + dst); err != nil {
			return err
		}
		out, err := con.run("sha1sum " + dst)
		if err != nil {
			return err
		}
		want, err := sha1File(p)
		if err != nil {
			return err
		}
		if !strings.Contains(out, want) {
			return fmt.Errorf("%s in the guest does not match: got %q, want sha1 %s", dst, out, want)
		}
	}

	// termrc runs termrc.local early in boot, before naming the machine.
	termrcLocal := []string{
		"ip/ipconfig",
		"ndb/dns -r",
		// Boot leaves an empty fn#sigexit in the environment, which causes
		// every rc started by cisshd to print a syntax error.
		"rm -f '/env/fn#sigexit'",
		v.cisshdCmd() + " >>/sys/log/cisshd >[2=1] &",
	}
	if _, err := con.run("rm -f /rc/bin/termrc.local"); err != nil {
		return err
	}
	for _, line := range termrcLocal {
		if _, err := con.run("echo " + rcQuote(line) + " >>/rc/bin/termrc.local"); err != nil {
			return err
		}
	}
	if _, err := con.run("touch /sys/log/cisshd"); err != nil {
		return err
	}

	if v.arch == "amd64" {
		// Configure riostart so on-demand --gui boots open a classic Plan 9 desktop
		// (stats, clock, faces with pjw/glenda/rob/ken/dmr, rc shell, acme, and the
		// serial console). Headless boots omit vgasize/monitor and never start rio.
		riostartLines := []string{
			"#!/bin/rc",
			"window 0,0,220,117 stats -lmisce",
			"window 224,0,340,117 clock",
			"window 344,0,636,117 faces -i",
			"@{sleep 2; vwhois glenda pjw@plan9.bell-labs.com rob@plan9.bell-labs.com ken@plan9.bell-labs.com dmr@plan9.bell-labs.com} &",
			"window 0,121,636,596 rc",
			"window 640,0,1276,796 acme /usr/glenda/lib/profile /usr/glenda/bin/rc/riostart",
			"~ $#console 0 || window 0,600,636,796 -scroll console",
		}
		if _, err := con.run("rm -f /usr/glenda/bin/rc/riostart"); err != nil {
			return err
		}
		for _, line := range riostartLines {
			if _, err := con.run("echo " + rcQuote(line) + " >>/usr/glenda/bin/rc/riostart"); err != nil {
				return err
			}
		}
		if _, err := con.run("chmod 775 /usr/glenda/bin/rc/riostart"); err != nil {
			return err
		}
	}

	// Configure the bootloader to boot without prompting for root and user.
	// On arm64 the FAT boot partition is /dev/sdF0/dos rather than 9fat.
	mountFatCmd := "9fs 9fat"
	if v.arch == "arm64" {
		mountFatCmd = "dossrv && mount -c /srv/dos /n/9fat /dev/sdF0/dos"
	}
	if _, err := con.run(mountFatCmd); err != nil {
		return err
	}
	iniLines := []string{"nobootprompt=local!/dev/sdF0/fs", "user=" + sshUser}
	if v.arch == "arm64" {
		// bootfile=/9qemu tells bootaa64.efi which kernel to load on UEFI boots
		// (QEMU AAVMF, thv-kvm, thv-nitro). *maxmem and *ncpu remain used when
		// direct-booting 9qemu.u without UEFI *e820=/ACPI.
		iniLines = append([]string{"bootfile=/9qemu", "*maxmem=0xc0000000", "*ncpu=2"}, iniLines...)
	}
	for _, line := range iniLines {
		if _, err := con.run("echo " + rcQuote(line) + " >>/n/9fat/plan9.ini"); err != nil {
			return err
		}
	}

	// Copy out the kernel and plan9.ini through a cisshd started here.
	if _, err := con.run("rm -f '/env/fn#sigexit'"); err != nil {
		return err
	}
	if _, err := con.run(v.cisshdCmd() + " >/dev/null >[2=1] &"); err != nil {
		return err
	}
	sc, err := dialSSH(ctx, sshPort, vm.done)
	if err != nil {
		return err
	}
	if v.arch == "amd64" {
		if err := patchAndRebuildKernel(ctx, tc, sc, con, patchSrcDir, port); err != nil {
			sc.Close()
			return fmt.Errorf("patching and rebuilding 9pc64: %w", err)
		}
	} else {
		if err := patchAndRebuildARM64(ctx, tc, sc, con, patchSrcDir, port); err != nil {
			sc.Close()
			return fmt.Errorf("patching and rebuilding arm64 kernel and bootaa64.efi: %w", err)
		}
	}
	dir := filepath.Dir(outDisk)
	if err := qemubuild.SSHFetch(sc, "/n/9fat/"+v.kernelFile, filepath.Join(dir, v.kernelFile)); err != nil {
		sc.Close()
		return fmt.Errorf("fetching %s: %w", v.kernelFile, err)
	}
	if err := qemubuild.SSHFetch(sc, "/n/9fat/plan9.ini", filepath.Join(dir, plan9iniFile)); err != nil {
		sc.Close()
		return fmt.Errorf("fetching plan9.ini: %w", err)
	}
	sc.Close()

	b, err := os.ReadFile(filepath.Join(dir, plan9iniFile))
	if err != nil {
		return err
	}
	tc.Logf("plan9.ini:\n%s", b)

	return vm.halt(tc.Logf)
}

// patchAndRebuildKernel applies the embedded MSI-X patch on the host to the
// guest's kernel sources under /sys/src/9 and rebuilds /amd64/9pc64 and
// /n/9fat/9pc64 so the built image supports MSI-X-only VirtIO PCIe functions
// (such as AWS Nitro Sandboxes) in addition to QEMU's INTx and classic MSI
// paths.
func patchAndRebuildKernel(ctx context.Context, tc *buildy.TargetContext, sc *ssh.Client, con *console, patchSrcDir string, httpPort int) error {
	relFiles := []string{
		"pc/mp.c",
		"pc/virtio10pc.c",
		"pc64/main.c",
		"port/ethervirtio10.c",
		"port/sdvirtio10.c",
	}
	for _, rel := range relFiles {
		dst := filepath.Join(patchSrcDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := qemubuild.SSHFetch(sc, "/sys/src/9/"+rel, dst); err != nil {
			return fmt.Errorf("fetching /sys/src/9/%s: %w", rel, err)
		}
	}
	cmd := exec.CommandContext(ctx, "patch", "-d", patchSrcDir, "-p1", "--batch", "--forward")
	cmd.Stdin = bytes.NewReader(msixPatch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("applying msix.patch: %w\n%s", err, out)
	}
	tc.Logf("applied msix.patch; rebuilding 9pc64 in guest...")
	for _, rel := range relFiles {
		if _, err := con.run(fmt.Sprintf("hget http://%s:%d/ksrc/%s >/sys/src/9/%s", slirpHost, httpPort, rel, rel)); err != nil {
			return fmt.Errorf("uploading patched %s: %w", rel, err)
		}
	}
	out, err := con.run("@{cd /sys/src/9/pc64 && mk && cp 9pc64 /amd64/9pc64 && cp 9pc64 /n/9fat/9pc64} >/tmp/mk.log >[2=1] && echo KERNEL^OK || {echo KERNEL^ERR; tail -25 /tmp/mk.log}")
	if err != nil {
		return fmt.Errorf("rebuilding 9pc64: %w", err)
	}
	if !strings.Contains(out, "KERNELOK") {
		return fmt.Errorf("rebuilding 9pc64 failed:\n%s", out)
	}
	return nil
}

// patchAndRebuildARM64 applies the embedded UEFI/ACPI/GICv3-ITS patch on the
// host to the guest's /sys/src/{boot/efi,9/arm64,9/port} sources, rebuilds
// bootaa64.efi and 9qemu/9qemu.u inside the guest, and installs them onto the
// FAT boot partition (/n/9fat) so the image boots via UEFI on QEMU AAVMF,
// thv-kvm, and AWS Nitro Sandboxes as well as direct-kernel QEMU.
func patchAndRebuildARM64(ctx context.Context, tc *buildy.TargetContext, sc *ssh.Client, con *console, patchSrcDir string, httpPort int) error {
	existingFiles := []string{
		"sys/src/boot/efi/aa64.s",
		"sys/src/boot/efi/efi.c",
		"sys/src/boot/efi/sub.c",
		"sys/src/9/port/ethervirtio10.c",
		"sys/src/9/port/sdvirtio10.c",
		"sys/src/9/port/virtio10mem.c",
		"sys/src/9/arm64/clock.c",
		"sys/src/9/arm64/dat.h",
		"sys/src/9/arm64/fns.h",
		"sys/src/9/arm64/gic.c",
		"sys/src/9/arm64/l.s",
		"sys/src/9/arm64/main.c",
		"sys/src/9/arm64/mem.c",
		"sys/src/9/arm64/mkfile",
		"sys/src/9/arm64/pciqemu.c",
		"sys/src/9/arm64/trap.c",
		"sys/src/9/arm64/uartqemu.c",
	}
	for _, rel := range existingFiles {
		dst := filepath.Join(patchSrcDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := qemubuild.SSHFetch(sc, "/"+rel, dst); err != nil {
			return fmt.Errorf("fetching /%s: %w", rel, err)
		}
	}
	cmd := exec.CommandContext(ctx, "patch", "-d", patchSrcDir, "-p1", "--batch", "--forward")
	cmd.Stdin = bytes.NewReader(arm64AcpiPatch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("applying arm64-acpi.patch: %w\n%s", err, out)
	}
	tc.Logf("applied arm64-acpi.patch; rebuilding bootaa64.efi and 9qemu in guest...")
	uploadFiles := append([]string{"sys/src/9/arm64/acpi.c"}, existingFiles...)
	for _, rel := range uploadFiles {
		if _, err := con.run(fmt.Sprintf("hget http://%s:%d/ksrc/%s >/%s", slirpHost, httpPort, rel, rel)); err != nil {
			return fmt.Errorf("uploading patched %s: %w", rel, err)
		}
	}
	// Run the builds over SSH (TCP) rather than the serial console so long
	// command lines cannot overrun the PL011 RX FIFO.
	for _, cmdStr := range []string{
		"cd /sys/src/boot/efi && mk clean && mk bootaa64.efi",
		"cp /sys/src/boot/efi/bootaa64.efi /arm64/bootaa64.efi",
		"cd /sys/src/9/arm64 && mk clean && mk",
		"cp /sys/src/9/arm64/9qemu /sys/src/9/arm64/9qemu.u /arm64/",
	} {
		if err := qemubuild.SSHRun(sc, cmdStr, tc.Logf); err != nil {
			return fmt.Errorf("%q failed: %w", cmdStr, err)
		}
	}
	// Copy built artifacts into /n/9fat on the console session, where /n/9fat
	// is mounted in that namespace.
	for _, cmdStr := range []string{
		"mkdir -p /n/9fat/efi/boot",
		"cp /arm64/bootaa64.efi /n/9fat/efi/boot/bootaa64.efi",
		"cp /arm64/9qemu /n/9fat/9qemu",
		"cp /arm64/9qemu.u /n/9fat/9qemu.u",
	} {
		if _, err := con.run(cmdStr); err != nil {
			return fmt.Errorf("%q failed: %w", cmdStr, err)
		}
	}
	return nil
}

// verify boots the image the way CI does, with its kernel and plan9.ini loaded
// directly by QEMU, and runs cicheck over SSH.
func (v variant) verify(ctx context.Context, tc *buildy.TargetContext, tmpDir, outDisk, ramMB, cpus string) error {
	dir := filepath.Dir(outDisk)
	var extra []string
	if v.arch == "arm64" {
		extra = []string{
			"-kernel", filepath.Join(dir, v.kernelFile),
			"-device", fmt.Sprintf("loader,file=%s,addr=%s", filepath.Join(dir, plan9iniFile), arm64Plan9IniAddr),
		}
	} else {
		extra = []string{
			"-kernel", filepath.Join(dir, v.kernelFile),
			"-initrd", filepath.Join(dir, plan9iniFile),
		}
	}
	vm, sshPort, err := v.startVM(ctx, tc, tmpDir, "9front-verify", outDisk, ramMB, cpus, extra)
	if err != nil {
		return err
	}
	defer vm.kill()

	sc, err := dialSSH(ctx, sshPort, vm.done)
	if err != nil {
		return err
	}
	sess, err := sc.NewSession()
	if err != nil {
		sc.Close()
		return err
	}
	out, err := sess.CombinedOutput(v.binDir + "/cicheck")
	sess.Close()
	sc.Close()
	tc.Logf("cicheck:\n%s", out)
	if err != nil || !bytes.Contains(out, []byte("cicheck: ok")) {
		return fmt.Errorf("cicheck failed: %w", err)
	}

	// Wait for the console shell before typing at it.
	if err := vm.con.send(""); err != nil {
		return err
	}
	if _, err := vm.con.waitFor(v.prompt, time.Minute); err != nil {
		return err
	}
	return vm.halt(tc.Logf)
}

// dialSSH connects to the build VM's cisshd, retrying up to 5 minutes.
func dialSSH(ctx context.Context, port int, vmDone <-chan error) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{
		User:            sshUser,
		Auth:            []ssh.AuthMethod{ssh.Password(sshPass)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Minute)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case err := <-vmDone:
			return nil, fmt.Errorf("QEMU exited before SSH connected: %v", err)
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		sc, err := ssh.Dial("tcp", addr, cfg)
		if err == nil {
			return sc, nil
		}
		lastErr = err
		select {
		case err := <-vmDone:
			return nil, fmt.Errorf("QEMU exited before SSH connected: %v", err)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil, fmt.Errorf("SSH to the build VM (%s): %w", addr, lastErr)
}

// ninefrontVM represents a running 9front build VM and its serial console.
type ninefrontVM struct {
	vm   *qemubuild.VM
	con  *console
	done chan error
}

// startVM boots outDisk in QEMU with SSH forwarded to an ephemeral port and
// connects to its serial console.
func (v variant) startVM(ctx context.Context, tc *buildy.TargetContext, tmpDir, name, outDisk, ramMB, cpus string, extra []string) (*ninefrontVM, int, error) {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return nil, 0, err
	}
	sock := filepath.Join(tmpDir, name+".sock")
	tc.Logf("booting %s (SSH port %d)...", name, sshPort)

	bin, machine, cpu := qemu.BootDefaultsForArch(v.arch)
	blkDev := "virtio-blk-pci,drive=hd0"
	netDev := "virtio-net-pci,netdev=net0"
	if v.arch == "arm64" {
		// 9front's 9qemu kernel expects GICv3, a low-memory PCIe ECAM window
		// (0x3f000000), and modern non-transitional VirtIO PCI devices.
		if !strings.Contains(machine, "gic-version=") {
			machine += ",gic-version=3"
		}
		machine += ",highmem-ecam=off"
		blkDev = "virtio-blk-pci-non-transitional,drive=hd0"
		netDev = "virtio-net-pci-non-transitional,netdev=net0"
	}
	args := []string{
		"-name", name,
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		// Lay out devices like runtime boots do so the disk is /dev/sdF0 in both.
		"-nodefaults",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", outDisk),
		"-device", blkDev,
		"-device", netDev,
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-chardev", fmt.Sprintf("socket,id=ser0,path=%s,server=on,wait=on", sock),
		"-serial", "chardev:ser0",
		"-display", "none",
	}
	args = append(args, extra...)

	qvm, err := qemubuild.StartRawVM(ctx, bin, args, "", tc.Output(), tc.Logf)
	if err != nil {
		return nil, 0, err
	}
	nvm := &ninefrontVM{vm: qvm, done: qvm.Done}
	for {
		c, err := net.Dial("unix", sock)
		if err == nil {
			nvm.con = newConsole(c, v.prompt, tc.Logf)
			return nvm, sshPort, nil
		}
		select {
		case err := <-nvm.done:
			return nil, 0, fmt.Errorf("QEMU exited before its console connected: %v", err)
		case <-ctx.Done():
			nvm.kill()
			return nil, 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// halt syncs the file system and stops the VM.
func (v *ninefrontVM) halt(logf func(string, ...any)) error {
	logf("halting...")
	if err := v.con.send("fshalt"); err != nil {
		return err
	}
	if _, err := v.con.waitFor("done halting", 2*time.Minute); err != nil {
		return err
	}
	v.kill()
	return nil
}

// kill stops QEMU and waits for it to exit.
func (v *ninefrontVM) kill() {
	if v == nil || v.vm == nil {
		return
	}
	if v.con != nil {
		_ = v.con.c.Close()
	}
	select {
	case <-v.done:
		v.done <- nil
	default:
		v.vm.Kill()
		<-v.done
		v.done <- nil
	}
}

// console is a guest's serial console.
type console struct {
	c      net.Conn
	prompt string
	logf   func(string, ...any)

	mu   sync.Mutex
	cond *sync.Cond
	buf  bytes.Buffer // output since the last send
	err  error        // read error, once set
}

func newConsole(c net.Conn, prompt string, logf func(string, ...any)) *console {
	con := &console{c: c, prompt: prompt, logf: logf}
	con.cond = sync.NewCond(&con.mu)
	go con.read()
	return con
}

func (con *console) read() {
	br := bufio.NewReader(con.c)
	var line []byte
	for {
		b, err := br.ReadByte()
		con.mu.Lock()
		if err != nil {
			con.err = err
			con.cond.Broadcast()
			con.mu.Unlock()
			return
		}
		con.buf.WriteByte(b)
		con.cond.Broadcast()
		con.mu.Unlock()
		switch b {
		case '\n':
			if con.logf != nil {
				con.logf("console: %s", strings.TrimRight(string(line), "\r"))
			}
			line = line[:0]
		default:
			line = append(line, b)
		}
	}
}

// send types s and carriage return, discarding buffered output so far.
func (con *console) send(s string) error {
	con.mu.Lock()
	con.buf.Reset()
	con.mu.Unlock()
	if _, err := io.WriteString(con.c, s+"\r"); err != nil {
		return fmt.Errorf("writing to console: %w", err)
	}
	return nil
}

// waitFor waits up to timeout for the console to print substr since the last
// send, and returns that output.
func (con *console) waitFor(substr string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() {
		con.mu.Lock()
		con.cond.Broadcast()
		con.mu.Unlock()
	})
	defer timer.Stop()

	con.mu.Lock()
	defer con.mu.Unlock()
	for !bytes.Contains(con.buf.Bytes(), []byte(substr)) {
		if con.err != nil {
			return "", fmt.Errorf("waiting for %q on the console: %w", substr, con.err)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("waiting for %q on the console: timed out after %v", substr, timeout)
		}
		con.cond.Wait()
	}
	return con.buf.String(), nil
}

// bootToShell answers the boot prompts and waits for the shell.
func (con *console) bootToShell() error {
	if _, err := con.waitFor("bootargs is", 2*time.Minute); err != nil {
		return err
	}
	if err := con.send(""); err != nil {
		return err
	}
	if _, err := con.waitFor("user[", time.Minute); err != nil {
		return err
	}
	if err := con.send(""); err != nil {
		return err
	}
	_, err := con.waitFor(con.prompt, 2*time.Minute)
	return err
}

// run executes the rc command line cmd at the console shell and returns its
// output. It returns an error if the command exits with a non-empty status.
func (con *console) run(cmd string) (string, error) {
	const marker = "CIDONE"
	if err := con.send(cmd + "; echo " + marker + " $status"); err != nil {
		return "", err
	}
	out, err := con.waitFor(con.prompt, 5*time.Minute)
	if err != nil {
		return "", err
	}
	// The console's echo of cmd contains the marker too, so use the last one.
	i := strings.LastIndex(out, marker+" ")
	if i < 0 {
		return "", fmt.Errorf("console command %q did not print marker %q", cmd, marker)
	}
	status := strings.TrimSpace(strings.SplitN(out[i+len(marker)+1:], "\n", 2)[0])
	if status != "" {
		return "", fmt.Errorf("console command %q failed: status %q", cmd, status)
	}
	return out[:i], nil
}

// rcQuote quotes s as a single rc word.
func rcQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func sha1File(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha1.Sum(b)), nil
}
