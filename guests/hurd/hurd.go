// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package hurd builds a Debian GNU/Hurd (amd64) QCOW2 image supporting QEMU
// UEFI, thv-kvm (Cloud Hypervisor), and AWS Nitro Sandboxes from Debian's
// official preinstalled Hurd amd64 disk image.
//
// It expands the MBR ext2 root partition offline, appends a 64 MiB FAT32 ESP
// containing a standalone grub-efi-amd64 Multiboot2 loader (BOOTX64.EFI),
// injects an ephemeral build SSH key with debugfs (requiring no root
// privileges), boots once under QEMU BIOS/IDE/e1000 to build patched GNU Mach
// (CPUID/HPET PIT-less LAPIC timer + LAPIC MSI-X vectors), 256-bus
// libpciaccess + pci-arbiter, and VirtIO 1.0 + MSI-X rumpdisk/rumpnet servers,
// then verifies the final image under QEMU Q35 OVMF UEFI with pure modern
// VirtIO 1.0 devices (disable-legacy=on) before converting to QCOW2.
package hurd

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/sparse"
	"golang.org/x/crypto/ssh"
)

//go:embed gnumach-nitro.patch
var gnumachNitroPatch []byte

//go:embed libpciaccess-256bus.patch
var libpciaccess256BusPatch []byte

//go:embed hurd-rumpdisk.patch
var hurdRumpdiskPatch []byte

//go:embed rump-virtio.patch
var rumpVirtioPatch []byte

const (
	hurdRelease = "2025"
	hurdDate    = "20250807"
	imageName   = "debian-hurd-amd64-" + hurdDate + ".img"
	imageURL    = "https://cdimage.debian.org/cdimage/ports/stable/hurd-amd64/" + imageName + ".gz"
	imageSHA256 = "7df64bd90d364029752347dece0799996ef67f257d19d1fe8f325cccadd3255c"

	// Pinned upstream commits for our VirtIO 1.0 + MSI-X + Nitro patches.
	gnumachRepo      = "https://salsa.debian.org/hurd-team/gnumach.git"
	gnumachCommit    = "c5d4c6d8a7ba7fa7cb169477120000963c40ac30"
	pciaccessRepo    = "https://gitlab.freedesktop.org/xorg/lib/libpciaccess.git"
	pciaccessCommit  = "242f9f1c03d41e6537478c47b106c751bb0a2077"
	hurdRepo         = "https://salsa.debian.org/hurd-team/hurd.git"
	hurdCommit       = "1b50c3860efbd203790cb6abe1aa57ccc41e25e1"
	rumpkernelRepo   = "https://salsa.debian.org/hurd-team/rumpkernel.git"
	rumpkernelCommit = "02250e134766cff28dc9bca68d3810d861569a58"

	// guestUser and guestPassword are the CI guest's login credentials.
	guestUser     = "hurd"
	guestPassword = "admin"

	// mbrSectorSize is the 512-byte sector size used in MBR partition entries.
	mbrSectorSize = 512

	// espSizeMB is the FAT32 EFI System Partition size appended as MBR part 2.
	espSizeMB = 64
)

type builder struct{}

// New returns the builder for the Debian GNU/Hurd amd64 guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec {
	return image.Spec{OS: "hurd", Distro: "debian", Version: hurdRelease, Arch: "amd64"}
}

func (builder) Aliases() []string { return []string{"hurd", "hurd-amd64", "debian-hurd"} }
func (builder) Desc() string      { return "Debian GNU/Hurd " + hurdRelease }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	spec := (builder{}).Spec()
	baseImg := filepath.Join(cfg.CacheRoot, "hurd-image", hurdDate, imageName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec: spec,
		RequiredBins: []string{
			"debugfs", "e2fsck", "resize2fs",
			"git", "patch", "autoreconf",
			"docker", "mkfs.vfat", "mmd", "mcopy",
		},
		Downloads: []ostopia.DownloadSpec{{
			Dest:       baseImg,
			URL:        imageURL,
			SHA256:     imageSHA256,
			Decompress: ostopia.CompressGzip,
		}},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildHurd(ctx, tc, cfg, baseImg, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildHurd(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, outQCOW2 string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return errors.New("OVMF amd64 firmware not found (install ovmf)")
	}

	tmpDir, err := os.MkdirTemp("", "hurd-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSizeGB, err := parseDiskSizeGB(cfg.ExtraOr("disk-size-gb", "10"))
	if err != nil {
		return err
	}
	ramMB := cfg.ExtraOr("ram", "2048")
	// Debian Hurd's kernel is uniprocessor by default.
	cpus := cfg.ExtraOr("cpus", "1")

	tc.Logf("preparing patched gnumach, libpciaccess, hurd, and rumpkernel sources...")
	srcTarPath, err := prepareSourcesTarball(ctx, tc, cfg.CacheRoot, tmpDir)
	if err != nil {
		return fmt.Errorf("preparing sources: %w", err)
	}

	workRaw := filepath.Join(tmpDir, "disk.img")
	signer, authorizedKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	tc.Logf("expanding root partition to %d GiB, adding UEFI Multiboot2 ESP, and injecting build SSH key...", diskSizeGB)
	if err := prepareDiskOffline(ctx, tc, tmpDir, baseImg, workRaw, diskSizeGB, authorizedKey); err != nil {
		return err
	}

	startBIOS := func(name, serialLog string) (*qemubuild.VM, int, error) {
		port, err := qemubuild.FreeTCPPort()
		if err != nil {
			return nil, 0, err
		}
		args := []string{
			"-name", name,
			"-machine", qemu.Machine,
			"-cpu", qemu.CPU,
			"-smp", cpus,
			"-m", ramMB,
			"-nodefaults",
			"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,cache=writeback", workRaw),
			"-device", "e1000,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
			"-serial", "file:" + serialLog,
			"-display", "none",
		}
		vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, serialLog, tc.Output(), tc.Logf)
		return vm, port, err
	}

	startUEFIVirtIO := func(name, serialLog string) (*qemubuild.VM, int, error) {
		port, err := qemubuild.FreeTCPPort()
		if err != nil {
			return nil, 0, err
		}
		args := []string{
			"-name", name,
			"-machine", "type=q35,accel=kvm",
			"-cpu", qemu.CPU,
			"-smp", cpus,
			"-m", ramMB,
			"-nodefaults",
			"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
			"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=hd0,cache=writeback", workRaw),
			"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on,bootindex=1",
			"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
			"-serial", "file:" + serialLog,
			"-display", "none",
		}
		vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, serialLog, tc.Output(), tc.Logf)
		return vm, port, err
	}

	tc.Logf("booting Debian GNU/Hurd (BIOS/IDE/e1000) to build VirtIO 1.0 + Nitro stack...")
	serialLog := filepath.Join(tmpDir, "serial.log")
	vm, port, err := startBIOS("hurd-build", serialLog)
	if err != nil {
		return err
	}

	sc, err := qemubuild.WaitForSSH(ctx, port, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}

	tc.Logf("streaming patched source tarball into Hurd VM...")
	if err := uploadTarball(sc, srcTarPath, "/root/src-build", tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("uploading sources: %w", err)
	}

	tc.Logf("building gnumach, libpciaccess, rump VirtIO 1.0/MSI-X, pci-arbiter, rumpdisk, and rumpnet inside Hurd...")
	if err := qemubuild.SSHRunStdin(sc, "sh -eu", guestBuildScript(), tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("guest build script failed: %w", err)
	}

	tc.Logf("shutting down Hurd build VM...")
	_ = qemubuild.SSHRun(sc, "poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("Hurd build QEMU exited with: %v", err)
	}

	tc.Logf("verifying Hurd image under QEMU Q35 OVMF UEFI + pure modern VirtIO 1.0 (disable-legacy=on)...")
	start := time.Now()
	verifyLog := filepath.Join(tmpDir, "verify-serial.log")
	vm, port, err = startUEFIVirtIO("hurd-verify", verifyLog)
	if err != nil {
		return err
	}
	sc, err = qemubuild.WaitForSSH(ctx, port, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("verify UEFI VirtIO 1.0 SSH: %w", err)
	}
	tc.Logf("verify UEFI VirtIO 1.0 SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, c := range []string{
		"uname -a",
		"df -h / | grep -q /dev/ld0s1 && df -h /",
		"git --version",
		"curl --version | head -n 1",
		"sudo true",
		"ifconfig -a | grep -q /dev/vioif0 && ifconfig -a",
	} {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo poweroff", tc.Logf)
	sc.Close()
	// Under UEFI without legacy BIOS acpi.static, gnumach flushes ext2fs and
	// prints "Shutdown completed successfully" before entering a halt loop.
	stopAfterHalt(vm, verifyLog, 30*time.Second, tc.Logf)

	tc.Logf("converting raw image -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "compression_type=zstd", workRaw, outQCOW2); err != nil {
		return err
	}
	fi, err := os.Stat(outQCOW2)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	return nil
}

// stopAfterHalt waits for vm to either exit on its own or print GNU Mach's
// clean shutdown marker to serialLog, then terminates QEMU so the raw disk
// lock is released cleanly.
func stopAfterHalt(vm *qemubuild.VM, serialLog string, timeout time.Duration, logf func(string, ...any)) {
	done := make(chan error, 1)
	go func() {
		done <- vm.Wait(timeout)
	}()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				logf("Hurd verify QEMU exited with: %v", err)
			}
			return
		case <-tick.C:
			b, err := os.ReadFile(serialLog)
			if err == nil && bytes.Contains(b, []byte("Shutdown completed successfully")) {
				vm.Kill()
				<-done
				return
			}
		case <-deadline.C:
			vm.Kill()
			<-done
			return
		}
	}
}

// uploadTarball streams localTar into remoteDir inside the guest over SSH.
func uploadTarball(sc *ssh.Client, localTar, remoteDir string, logf func(string, ...any)) error {
	f, err := os.Open(localTar)
	if err != nil {
		return err
	}
	defer f.Close()

	sess, err := sc.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	sess.Stdin = f
	var out bytes.Buffer
	sess.Stdout = &out
	sess.Stderr = &out
	cmd := fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -xzf - -C %s", remoteDir, remoteDir, remoteDir)
	if err := sess.Run(cmd); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out.String()))
	}
	if s := strings.TrimSpace(out.String()); s != "" {
		logf("%s", s)
	}
	return nil
}

// ensureGitRepo fetches a pinned commit into cacheDir using a shallow git repo.
// When sparsePaths is non-empty, only those paths are checked out.
func ensureGitRepo(ctx context.Context, tc *buildy.TargetContext, cacheDir, repoURL, commit string, sparsePaths []string) error {
	if _, err := os.Stat(filepath.Join(cacheDir, ".git")); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(cacheDir), 0755); err != nil {
			return err
		}
		if err := tc.Command(ctx, "git", "init", cacheDir); err != nil {
			return err
		}
		if err := tc.Command(ctx, "git", "-C", cacheDir, "remote", "add", "origin", repoURL); err != nil {
			return err
		}
	}
	if len(sparsePaths) > 0 {
		if err := tc.Command(ctx, "git", "-C", cacheDir, "config", "core.sparseCheckout", "true"); err != nil {
			return err
		}
		args := append([]string{"-C", cacheDir, "sparse-checkout", "set", "--no-cone"}, sparsePaths...)
		if err := tc.Command(ctx, "git", args...); err != nil {
			return err
		}
	}
	if err := exec.CommandContext(ctx, "git", "-C", cacheDir, "cat-file", "-e", commit+"^{commit}").Run(); err != nil {
		args := []string{"-C", cacheDir, "fetch", "--depth=1"}
		if len(sparsePaths) > 0 {
			args = append(args, "--filter=blob:none")
		}
		args = append(args, "origin", commit)
		if err := tc.Command(ctx, "git", args...); err != nil {
			return err
		}
	}
	return tc.Command(ctx, "git", "-C", cacheDir, "checkout", "--force", commit)
}

// prepareSourcesTarball clones the pinned upstream sources on the host, applies
// Debian's rumpkernel patches and our embedded Nitro/VirtIO patches, runs
// autoreconf on gnumach, and packs only the required files into a compact
// gzipped tarball for fast streaming into the 1-CPU Hurd VM.
func prepareSourcesTarball(ctx context.Context, tc *buildy.TargetContext, cacheRoot, tmpDir string) (string, error) {
	srcCache := filepath.Join(cacheRoot, "hurd-src")
	gnumachCache := filepath.Join(srcCache, "gnumach")
	pciaccessCache := filepath.Join(srcCache, "libpciaccess")
	hurdCache := filepath.Join(srcCache, "hurd")
	rumpCache := filepath.Join(srcCache, "rumpkernel")

	if err := ensureGitRepo(ctx, tc, gnumachCache, gnumachRepo, gnumachCommit, nil); err != nil {
		return "", fmt.Errorf("fetching gnumach: %w", err)
	}
	if err := ensureGitRepo(ctx, tc, pciaccessCache, pciaccessRepo, pciaccessCommit, nil); err != nil {
		return "", fmt.Errorf("fetching libpciaccess: %w", err)
	}
	if err := ensureGitRepo(ctx, tc, hurdCache, hurdRepo, hurdCommit, nil); err != nil {
		return "", fmt.Errorf("fetching hurd: %w", err)
	}
	rumpSparse := []string{
		"/debian/patches/**",
		"/pci-userspace/src-gnu/**",
		"/buildrump.sh/src/common/include/**",
		"/buildrump.sh/src/lib/librumpuser/**",
		"/buildrump.sh/src/sys/sys/**",
		"/buildrump.sh/src/sys/net/**",
		"/buildrump.sh/src/sys/netinet/**",
		"/buildrump.sh/src/sys/netinet6/**",
		"/buildrump.sh/src/sys/altq/**",
		"/buildrump.sh/src/sys/secmodel/**",
		"/buildrump.sh/src/sys/miscfs/**",
		"/buildrump.sh/src/sys/uvm/**",
		"/buildrump.sh/src/sys/lib/libkern/**",
		"/buildrump.sh/src/sys/kern/**",
		"/buildrump.sh/src/sys/dev/**",
		"/buildrump.sh/src/sys/arch/amd64/include/**",
		"/buildrump.sh/src/sys/arch/x86/include/**",
		"/buildrump.sh/src/sys/rump/include/**",
		"/buildrump.sh/src/sys/rump/librump/rumpkern/**",
		"/buildrump.sh/src/sys/rump/dev/lib/component_simple.c",
		"/buildrump.sh/src/sys/rump/dev/lib/libpci/**",
		"/buildrump.sh/src/sys/rump/dev/lib/libvirtio_ld/**",
	}
	if err := ensureGitRepo(ctx, tc, rumpCache, rumpkernelRepo, rumpkernelCommit, rumpSparse); err != nil {
		return "", fmt.Errorf("fetching rumpkernel: %w", err)
	}

	stage := filepath.Join(tmpDir, "src-stage")
	for _, sub := range []string{"gnumach", "libpciaccess", "hurd", "rump-virtio"} {
		if err := os.MkdirAll(filepath.Join(stage, sub), 0755); err != nil {
			return "", err
		}
	}

	archiveTo := func(repo, dest string, paths ...string) error {
		args := []string{"-C", repo, "archive", "HEAD"}
		if len(paths) > 0 {
			args = append(args, "--")
			args = append(args, paths...)
		}
		gitCmd := exec.CommandContext(ctx, "git", args...)
		tarCmd := exec.CommandContext(ctx, "tar", "-xf", "-", "-C", dest)
		pipe, err := gitCmd.StdoutPipe()
		if err != nil {
			return err
		}
		tarCmd.Stdin = pipe
		var gitErr, tarErr bytes.Buffer
		gitCmd.Stderr = &gitErr
		tarCmd.Stderr = &tarErr
		if err := tarCmd.Start(); err != nil {
			return err
		}
		if err := gitCmd.Run(); err != nil {
			return fmt.Errorf("git archive %s: %w (%s)", repo, err, gitErr.String())
		}
		if err := tarCmd.Wait(); err != nil {
			return fmt.Errorf("tar extract %s: %w (%s)", repo, err, tarErr.String())
		}
		return nil
	}

	if err := archiveTo(gnumachCache, filepath.Join(stage, "gnumach")); err != nil {
		return "", err
	}
	if err := archiveTo(pciaccessCache, filepath.Join(stage, "libpciaccess")); err != nil {
		return "", err
	}
	if err := archiveTo(hurdCache, filepath.Join(stage, "hurd"),
		"hurd", "libnetfs", "libports", "libshouldbeinlibc", "libmachdev",
		"libfshelp", "libiohelp", "libtrivfs",
		"pci-arbiter", "rumpdisk", "rumpnet"); err != nil {
		return "", err
	}
	if err := archiveTo(rumpCache, filepath.Join(stage, "rump-virtio"),
		"debian/patches",
		"pci-userspace/src-gnu",
		"buildrump.sh/src/common/include",
		"buildrump.sh/src/lib/librumpuser",
		"buildrump.sh/src/sys/sys",
		"buildrump.sh/src/sys/net",
		"buildrump.sh/src/sys/netinet",
		"buildrump.sh/src/sys/netinet6",
		"buildrump.sh/src/sys/altq",
		"buildrump.sh/src/sys/secmodel",
		"buildrump.sh/src/sys/miscfs",
		"buildrump.sh/src/sys/uvm",
		"buildrump.sh/src/sys/lib/libkern",
		"buildrump.sh/src/sys/dev/dev_verbose.h",
		"buildrump.sh/src/sys/dev/ld.c",
		"buildrump.sh/src/sys/dev/ldvar.h",
		"buildrump.sh/src/sys/dev/dkvar.h",
		"buildrump.sh/src/sys/dev/dksubr.c",
		"buildrump.sh/src/sys/dev/pci/pcireg.h",
		"buildrump.sh/src/sys/dev/pci/pcivar.h",
		"buildrump.sh/src/sys/dev/pci/pcidevs.h",
		"buildrump.sh/src/sys/dev/pci/pciio.h",
		"buildrump.sh/src/sys/dev/pci/pci_calls.h",
		"buildrump.sh/src/sys/dev/pci/pci_verbose.h",
		"buildrump.sh/src/sys/dev/pci/pci_resource.h",
		"buildrump.sh/src/sys/dev/pci/pciconf.h",
		"buildrump.sh/src/sys/dev/pci/pci_stub.c",
		"buildrump.sh/src/sys/dev/pci/virtio.c",
		"buildrump.sh/src/sys/dev/pci/virtioreg.h",
		"buildrump.sh/src/sys/dev/pci/virtiovar.h",
		"buildrump.sh/src/sys/dev/pci/virtio_pci.c",
		"buildrump.sh/src/sys/dev/pci/virtio_pcireg.h",
		"buildrump.sh/src/sys/dev/pci/ld_virtio.c",
		"buildrump.sh/src/sys/dev/pci/if_vioif.c",
		"buildrump.sh/src/sys/arch/amd64/include",
		"buildrump.sh/src/sys/arch/x86/include",
		"buildrump.sh/src/sys/rump/include",
		"buildrump.sh/src/sys/rump/librump/rumpkern",
		"buildrump.sh/src/sys/rump/dev/lib/component_simple.c",
		"buildrump.sh/src/sys/rump/dev/lib/libpci",
		"buildrump.sh/src/sys/rump/dev/lib/libvirtio_ld"); err != nil {
		return "", err
	}

	applyPatch := func(dir string, patchData []byte) error {
		cmd := exec.CommandContext(ctx, "patch", "-p1", "--batch", "--forward")
		cmd.Dir = dir
		cmd.Stdin = bytes.NewReader(patchData)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("patch in %s: %w\n%s", dir, err, out.String())
		}
		return nil
	}

	if err := applyPatch(filepath.Join(stage, "gnumach"), gnumachNitroPatch); err != nil {
		return "", err
	}
	if err := applyPatch(filepath.Join(stage, "libpciaccess"), libpciaccess256BusPatch); err != nil {
		return "", err
	}
	if err := applyPatch(filepath.Join(stage, "hurd"), hurdRumpdiskPatch); err != nil {
		return "", err
	}

	// Apply Debian's rumpkernel patch series to our extracted files (skipping
	// no-virtio-rump.diff which disables VirtIO), then apply our rump-virtio.patch.
	rumpStage := filepath.Join(stage, "rump-virtio")
	if err := applyDebianRumpSeries(ctx, rumpStage); err != nil {
		return "", err
	}
	if err := applyPatch(rumpStage, rumpVirtioPatch); err != nil {
		return "", err
	}
	_ = os.RemoveAll(filepath.Join(rumpStage, "debian"))

	// Run autoreconf on the Linux host so gnumach ./configure is ready immediately inside Hurd.
	reconf := exec.CommandContext(ctx, "autoreconf", "-fi")
	reconf.Dir = filepath.Join(stage, "gnumach")
	if out, err := reconf.CombinedOutput(); err != nil {
		return "", fmt.Errorf("autoreconf gnumach: %w\n%s", err, string(out))
	}

	tarPath := filepath.Join(tmpDir, "hurd-src.tar.gz")
	if err := tc.Command(ctx, "tar", "-czf", tarPath, "-C", stage, "."); err != nil {
		return "", err
	}
	return tarPath, nil
}

// applyDebianRumpSeries applies the hunks from Debian's rumpkernel patch series
// that touch our extracted files, omitting no-virtio-rump.diff.
func applyDebianRumpSeries(ctx context.Context, rumpDir string) error {
	seriesPath := filepath.Join(rumpDir, "debian", "patches", "series")
	raw, err := os.ReadFile(seriesPath)
	if err != nil {
		return err
	}
	targets := []string{"pci_stub.c", "pci_user.h", "pci_user-gnu.c", "pci_at_mainbus.c", "ld_at_virtio.c", "virtio_pci.c", "sys/bus.h"}
	for _, line := range strings.Split(string(raw), "\n") {
		p := strings.TrimSpace(line)
		if p == "" || strings.HasPrefix(p, "#") || p == "no-virtio-rump.diff" {
			continue
		}
		pb, err := os.ReadFile(filepath.Join(rumpDir, "debian", "patches", p))
		if err != nil {
			return err
		}
		filtered := filterPatchByFiles(string(pb), targets)
		if filtered == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, "patch", "-p1", "--batch", "--forward")
		cmd.Dir = rumpDir
		cmd.Stdin = strings.NewReader(filtered)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("applying Debian patch %s: %w\n%s", p, err, out.String())
		}
	}
	return nil
}

// filterPatchByFiles keeps only unified-diff file sections whose header names
// one of targetNames.
func filterPatchByFiles(patchText string, targetNames []string) string {
	lines := strings.SplitAfter(patchText, "\n")
	var sections [][]string
	var cur []string
	for _, ln := range lines {
		isHeader := strings.HasPrefix(ln, "diff ") || strings.HasPrefix(ln, "--- ")
		if isHeader && len(cur) > 0 {
			prev := cur[len(cur)-1]
			if !(strings.HasPrefix(ln, "--- ") && (strings.HasPrefix(prev, "diff ") || strings.HasPrefix(prev, "index "))) {
				sections = append(sections, cur)
				cur = nil
			}
		}
		cur = append(cur, ln)
	}
	if len(cur) > 0 {
		sections = append(sections, cur)
	}
	var b strings.Builder
	for _, sec := range sections {
		head := sec[0]
		if len(sec) > 1 {
			head += sec[1]
		}
		if len(sec) > 2 {
			head += sec[2]
		}
		matched := false
		for _, t := range targetNames {
			if strings.Contains(head, t) {
				matched = true
				break
			}
		}
		if matched {
			for _, ln := range sec {
				b.WriteString(ln)
			}
		}
	}
	return b.String()
}

// guestBuildScript returns the shell script run inside the Hurd VM to compile
// patched GNU Mach, 256-bus libpciaccess, VirtIO 1.0 + MSI-X rump libraries,
// pci-arbiter.static, rumpdisk.static, and rumpnet, and configure the guest.
func guestBuildScript() string {
	return `
set -eu

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
	build-essential mig librump-dev librumpdev-disk-dev librumpdev-if-dev librumpnet-dev \
	libpciaccess-dev hurd-dev zlib1g-dev \
	git curl ca-certificates sudo

SRC=/root/src-build

echo "=== 1. Building patched GNU Mach (LAPIC timer + MSI-X vectors + HPET fallback) ==="
mkdir -p /root/build-gnumach
cd /root/build-gnumach
"$SRC/gnumach/configure" --quiet --host=x86_64-gnu --enable-apic --enable-kdb --disable-linux-groups
make -s -j2 gnumach
gzip -c gnumach > /boot/gnumach-virtio-amd64.gz

echo "=== 2. Building 256-bus libpciaccess ==="
cd "$SRC/libpciaccess"
BP=/root/build-pciaccess
rm -rf "$BP" && mkdir -p "$BP"
cat > "$BP/config.h" << "EOF"
#define HAVE_INTTYPES_H 1
#define HAVE_STDINT_H 1
#define HAVE_STRING_H 1
#define HAVE_ERR_H 1
#define HAVE_MTRR 0
#define PCIIDS_PATH "/usr/share/misc"
EOF
PCI_SRCS="src/common_bridge.c src/common_capability.c src/common_device_name.c src/common_init.c src/common_interface.c src/common_io.c src/common_iterator.c src/common_map.c src/common_vgaarb_stub.c src/hurd_pci.c src/x86_pci.c"
PCI_OBJS=""
for f in $PCI_SRCS; do
	o="$BP/$(basename "$f" .c).o"
	gcc -O2 -fPIC -DHAVE_CONFIG_H -D_GNU_SOURCE -I"$BP" -Iinclude -Isrc -c "$f" -o "$o"
	PCI_OBJS="$PCI_OBJS $o"
done
ar rcs /usr/lib/x86_64-gnu/libpciaccess.a.new $PCI_OBJS
mv /usr/lib/x86_64-gnu/libpciaccess.a.new /usr/lib/x86_64-gnu/libpciaccess.a
gcc -shared -Wl,-soname,libpciaccess.so.0 $PCI_OBJS -o /usr/lib/x86_64-gnu/libpciaccess.so.0.11.1.new -lmachuser -lhurduser
mv /usr/lib/x86_64-gnu/libpciaccess.so.0.11.1.new /usr/lib/x86_64-gnu/libpciaccess.so.0.11.1
ldconfig

echo "=== 3. Building VirtIO 1.0 + MSI-X rump libraries ==="
R="$SRC/rump-virtio"
S="$R/buildrump.sh/src/sys"
B=/root/build-rump
rm -rf "$B" && mkdir -p "$B/inc/opt" "$B/userinc/rump" "$B/pci" "$B/virtio" "$B/ld" "$B/vioif"
ln -s "$S/arch/amd64/include" "$B/inc/machine"
ln -s "$S/arch/amd64/include" "$B/inc/amd64"
ln -s "$S/arch/x86/include" "$B/inc/x86"
cp "$R/buildrump.sh/src/lib/librumpuser/"*.h "$B/userinc/rump/"
for h in opt_pci.h opt_virtio.h opt_net_mpsafe.h opt_rumpkernel.h opt_modular.h opt_multiprocessor.h opt_ddb.h opt_ktrace.h opt_rnd_printf.h; do
	touch "$B/inc/opt/$h"
done
echo "#define NRND 1" > "$B/inc/opt/rnd.h"

cat > "$B/virtio/ioconf.c" << "EOF"
static const struct cfiattrdata virtiocf_iattrdata = {
    "virtio", 0, { { NULL, NULL, 0 } }
};
static const struct cfiattrdata * const virtio_attrs[] = { &virtiocf_iattrdata, NULL };
CFDRIVER_DECL(virtio, DV_DULL, virtio_attrs);
extern struct cfattach virtio_pci_ca;
static struct cfattach * const virtio_cfattachinit[] = { &virtio_pci_ca, NULL };
static const struct cfattachinit cfattach_ioconf_virtio[] = {
    { "virtio", virtio_cfattachinit },
    { NULL, NULL }
};
static struct cfdriver * const cfdriver_ioconf_virtio[] = { &virtio_cd, NULL };
static const struct cfparent pspec0 = { "pci", "pci", DVUNIT_ANY };
static int loc0[] = { -1, -1 };
static struct cfdata cfdata_ioconf_virtio[] = {
    { "virtio", "virtio_pci", 0, FSTATE_STAR, loc0, 0, &pspec0 },
    { NULL, NULL, 0, 0, NULL, 0, NULL }
};
EOF

cat > "$B/ld/ioconf.c" << "EOF"
static const struct cfiattrdata * const ld_attrs[] = { NULL };
CFDRIVER_DECL(ld, DV_DISK, ld_attrs);
extern struct cfattach ld_virtio_ca;
static struct cfattach * const ld_cfattachinit[] = { &ld_virtio_ca, NULL };
static const struct cfattachinit cfattach_ioconf_ld_virtio[] = {
    { "ld", ld_cfattachinit },
    { NULL, NULL }
};
static struct cfdriver * const cfdriver_ioconf_ld_virtio[] = { &ld_cd, NULL };
static const struct cfparent pspec0 = { "virtio", "virtio", DVUNIT_ANY };
static int loc0[] = { -1 };
static struct cfdata cfdata_ioconf_ld_virtio[] = {
    { "ld", "ld_virtio", 0, FSTATE_STAR, loc0, 0, &pspec0 },
    { NULL, NULL, 0, 0, NULL, 0, NULL }
};
EOF
echo 'extern struct cfdriver ld_cd;' > "$B/ld/ioconf.h"

cat > "$B/vioif/ioconf.c" << "EOF"
static const struct cfiattrdata * const vioif_attrs[] = { NULL };
CFDRIVER_DECL(vioif, DV_IFNET, vioif_attrs);
extern struct cfattach vioif_ca;
static struct cfattach * const vioif_cfattachinit[] = { &vioif_ca, NULL };
static const struct cfattachinit cfattach_ioconf_vioif[] = {
    { "vioif", vioif_cfattachinit },
    { NULL, NULL }
};
static struct cfdriver * const cfdriver_ioconf_vioif[] = { &vioif_cd, NULL };
static const struct cfparent pspec0 = { "virtio", "virtio", DVUNIT_ANY };
static int loc0[] = { -1 };
static struct cfdata cfdata_ioconf_vioif[] = {
    { "vioif", "vioif", 0, FSTATE_STAR, loc0, 0, &pspec0 },
    { NULL, NULL, 0, 0, NULL, 0, NULL }
};
EOF
echo 'extern struct cfdriver vioif_cd;' > "$B/vioif/ioconf.h"

# Put sys/rump/include BEFORE arch/amd64/include so machine/cpu.h uses rump curlwp
# instead of bare-metal %gs:0xac0.
RUMP_CFLAGS="-O2 -fPIC -ffreestanding -fno-strict-aliasing -fno-delete-null-pointer-checks -nostdinc \
  -D_KERNEL -D_RUMPKERNEL -D__NetBSD__ -D__amd64__ -D__x86_64__ -D_LP64 \
  -DMAXUSERS=32 -DDIAGNOSTIC -DNO_PCI_MSI_MSIX=yes -Dintr_handle_t=uint64_t \
  -DPRIuBUSSIZE=\"lu\" -DPRIxBUSSIZE=\"lx\" -DPRIxBUSADDR=\"lx\" -DPRIuBUSADDR=\"lu\" \
  -I$S/rump/include -I$S/rump/include/opt -I$S/rump/librump/rumpkern \
  -I$B/inc -I$B/inc/opt -I$R/buildrump.sh/src/common/include \
  -I$S/rump/dev/lib/libpci -I$R/pci-userspace/src-gnu \
  -I$S/arch -I$S -I/usr/lib/gcc/x86_64-gnu/14/include \
  -Wno-implicit-function-declaration -Wno-unused -Wno-pointer-sign"

symren() {
	obj="$1"
	nm -go "$obj" | awk '$NF !~ /^(rump|RUMP|__|_GLOBAL_OFFSET_TABLE)/ { print $NF, "rumpns_" $NF }' | sort -u > "$obj.ren"
	if [ -s "$obj.ren" ]; then objcopy --redefine-syms="$obj.ren" "$obj"; fi
	rm -f "$obj.ren"
}

cat > "$B/pci/ioconf.c" << "EOF"
static const struct cfiattrdata pcicf_iattrdata = {
    "pci", 2, { { "dev", "-1", -1 }, { "function", "-1", -1 } }
};
static const struct cfiattrdata * const pci_attrs[] = { &pcicf_iattrdata, NULL };
CFDRIVER_DECL(pci, DV_DULL, pci_attrs);
extern struct cfattach pci_ca;
static struct cfattach * const pci_cfattachinit[] = { &pci_ca, NULL };
static const struct cfattachinit cfattach_ioconf_pci[] = {
    { "pci", pci_cfattachinit },
    { NULL, NULL }
};
static struct cfdriver * const cfdriver_ioconf_pci[] = { &pci_cd, NULL };
static const struct cfparent pspec0 = { "pcibus", "mainbus", DVUNIT_ANY };
static int loc0[] = { -1 };
static struct cfdata cfdata_ioconf_pci[] = {
    { "pci", "pci", 0, FSTATE_STAR, loc0, 0, &pspec0 },
    { NULL, NULL, 0, 0, NULL, 0, NULL }
};
EOF

echo '#include <mach/gnumach.defs>' | gcc -E -x c - -o - | mig -cc cat - /dev/null -subrprefix __ -user "$B/pci/gnumachUser.c" -server /dev/null -header "$B/pci/gnumach_U.h"
echo '#include <mach_debug/mach_debug.defs>' | gcc -E -x c - -o - | mig -cc cat - /dev/null -subrprefix __ -user "$B/pci/mach_debugUser.c" -server /dev/null -header "$B/pci/mach_debug_U.h"
gcc $RUMP_CFLAGS -I"$B/pci" -c "$S/dev/pci/pci_stub.c" -o "$B/pci/pci_stub.o"
symren "$B/pci/pci_stub.o"
gcc $RUMP_CFLAGS -DRUMP_USE_CTOR -I"$B/pci" -c "$S/rump/dev/lib/libpci/pci_at_mainbus.c" -o "$B/pci/pci_at_mainbus.o"
symren "$B/pci/pci_at_mainbus.o"
gcc -O2 -fPIC -D_GNU_SOURCE -I"$B/pci" -I"$B/userinc" -I"$R/pci-userspace/src-gnu" -I"$S/rump/include" -I"$S/rump/dev/lib/libpci" -I/usr/include -c "$R/pci-userspace/src-gnu/pci_user-gnu.c" -o "$B/pci/pci_user-gnu.o"

ar d /usr/lib/librumpdev_pci_pic.a pci_stub.o pci_stub.pico pci_at_mainbus.o pci_at_mainbus.pico pci_user-gnu.o pci_user-gnu.pico 2>/dev/null || true
ar r /usr/lib/librumpdev_pci_pic.a "$B/pci/pci_stub.o" "$B/pci/pci_at_mainbus.o" "$B/pci/pci_user-gnu.o"
cp /usr/lib/librumpdev_pci_pic.a /usr/lib/librumpdev_pci.a
gcc -shared -Wl,-soname,librumpdev_pci.so.0 -Wl,--whole-archive /usr/lib/librumpdev_pci_pic.a -Wl,--no-whole-archive -o /usr/lib/librumpdev_pci.so.0.0 -lpciaccess -lirqhelp -lpthread
ln -sf librumpdev_pci.so.0.0 /usr/lib/librumpdev_pci.so.0
ln -sf librumpdev_pci.so.0.0 /usr/lib/librumpdev_pci.so

gcc $RUMP_CFLAGS -DRUMP_USE_CTOR -I"$B/virtio" -DIOCONF=virtio -c "$S/rump/dev/lib/component_simple.c" -o "$B/virtio/component_simple.o"
gcc $RUMP_CFLAGS -I"$B/virtio" -c "$S/dev/pci/virtio.c" -o "$B/virtio/virtio.o"
gcc $RUMP_CFLAGS -DVIO_FILTER_BLK -I"$B/virtio" -c "$S/dev/pci/virtio_pci.c" -o "$B/virtio/virtio_pci_blk.o"
gcc $RUMP_CFLAGS -DVIO_FILTER_NET -I"$B/virtio" -c "$S/dev/pci/virtio_pci.c" -o "$B/virtio/virtio_pci_net.o"
for o in "$B/virtio/"*.o; do symren "$o"; done

ar rcs /usr/lib/librumpdev_pci_virtio_blk_pic.a "$B/virtio/component_simple.o" "$B/virtio/virtio.o" "$B/virtio/virtio_pci_blk.o"
cp /usr/lib/librumpdev_pci_virtio_blk_pic.a /usr/lib/librumpdev_pci_virtio_blk.a
gcc -shared -Wl,-soname,librumpdev_pci_virtio_blk.so.0 -Wl,--whole-archive /usr/lib/librumpdev_pci_virtio_blk_pic.a -Wl,--no-whole-archive -o /usr/lib/librumpdev_pci_virtio_blk.so.0.0
ln -sf librumpdev_pci_virtio_blk.so.0.0 /usr/lib/librumpdev_pci_virtio_blk.so.0
ln -sf librumpdev_pci_virtio_blk.so.0.0 /usr/lib/librumpdev_pci_virtio_blk.so

ar rcs /usr/lib/librumpdev_pci_virtio_net_pic.a "$B/virtio/component_simple.o" "$B/virtio/virtio.o" "$B/virtio/virtio_pci_net.o"
cp /usr/lib/librumpdev_pci_virtio_net_pic.a /usr/lib/librumpdev_pci_virtio_net.a
gcc -shared -Wl,-soname,librumpdev_pci_virtio_net.so.0 -Wl,--whole-archive /usr/lib/librumpdev_pci_virtio_net_pic.a -Wl,--no-whole-archive -o /usr/lib/librumpdev_pci_virtio_net.so.0.0
ln -sf librumpdev_pci_virtio_net.so.0.0 /usr/lib/librumpdev_pci_virtio_net.so.0
ln -sf librumpdev_pci_virtio_net.so.0.0 /usr/lib/librumpdev_pci_virtio_net.so

gcc $RUMP_CFLAGS -DRUMP_USE_CTOR -I"$B/ld" -c "$S/rump/dev/lib/libvirtio_ld/ld_at_virtio.c" -o "$B/ld/ld_at_virtio.o"
gcc $RUMP_CFLAGS -I"$B/ld" -c "$S/dev/ld.c" -o "$B/ld/ld.o"
gcc $RUMP_CFLAGS -I"$B/ld" -c "$S/dev/pci/ld_virtio.c" -o "$B/ld/ld_virtio.o"
for o in "$B/ld/"*.o; do symren "$o"; done
ar rcs /usr/lib/librumpdev_virtio_ld_pic.a "$B/ld/ld_at_virtio.o" "$B/ld/ld.o" "$B/ld/ld_virtio.o"
cp /usr/lib/librumpdev_virtio_ld_pic.a /usr/lib/librumpdev_virtio_ld.a
gcc -shared -Wl,-soname,librumpdev_virtio_ld.so.0 -Wl,--whole-archive /usr/lib/librumpdev_virtio_ld_pic.a -Wl,--no-whole-archive -o /usr/lib/librumpdev_virtio_ld.so.0.0
ln -sf librumpdev_virtio_ld.so.0.0 /usr/lib/librumpdev_virtio_ld.so.0
ln -sf librumpdev_virtio_ld.so.0.0 /usr/lib/librumpdev_virtio_ld.so

gcc $RUMP_CFLAGS -DRUMP_USE_CTOR -I"$B/vioif" -DIOCONF=vioif -c "$S/rump/dev/lib/component_simple.c" -o "$B/vioif/component_simple.o"
gcc $RUMP_CFLAGS -I"$B/vioif" -c "$S/dev/pci/if_vioif.c" -o "$B/vioif/if_vioif.o"
for o in "$B/vioif/"*.o; do symren "$o"; done
ar rcs /usr/lib/librumpdev_virtio_if_vioif_pic.a "$B/vioif/component_simple.o" "$B/vioif/if_vioif.o"
cp /usr/lib/librumpdev_virtio_if_vioif_pic.a /usr/lib/librumpdev_virtio_if_vioif.a
gcc -shared -Wl,-soname,librumpdev_virtio_if_vioif.so.0 -Wl,--whole-archive /usr/lib/librumpdev_virtio_if_vioif_pic.a -Wl,--no-whole-archive -o /usr/lib/librumpdev_virtio_if_vioif.so.0.0
ln -sf librumpdev_virtio_if_vioif.so.0.0 /usr/lib/librumpdev_virtio_if_vioif.so.0
ln -sf librumpdev_virtio_if_vioif.so.0.0 /usr/lib/librumpdev_virtio_if_vioif.so
ldconfig

echo "=== 4. Building /hurd/pci-arbiter.static, /hurd/rumpdisk.static, and /hurd/rumpnet ==="
H="$SRC/hurd"
cat > "$H/version.h" << "EOF"
#define HURD_VERSION "0.9"
#define STANDARD_HURD_VERSION(program) #program " (GNU Hurd) " HURD_VERSION
#define STANDARD_HURD_VERSION_GNU(program) STANDARD_HURD_VERSION(program)
EOF

cd "$H/pci-arbiter"
mkdir -p inc/libports inc/libnetfs
gcc -E -x c -imacros "$H/libports/mig-mutate.h" -DSERVERPREFIX=S_ -DHURD_SERVER=1 -I"$H" -I"$H/hurd" -I/usr/include "$H/hurd/interrupt.defs" \
	| mig -cc cat - /dev/null -prefix ports_ -sheader "inc/libports/interrupt_S.h" -server /dev/null -user /dev/null
gcc -E -x c -imacros "$H/libports/mig-mutate.h" -DSERVERPREFIX=S_ -DHURD_SERVER=1 -I"$H" -I"$H/hurd" -I"$SRC/gnumach/include" -I/usr/include "$SRC/gnumach/include/mach/notify.defs" \
	| mig -cc cat - /dev/null -prefix ports_ -sheader "inc/libports/notify_S.h" -server /dev/null -user /dev/null
for d in ifsock io fsys fs; do
	gcc -E -x c -imacros "$H/libnetfs/mutations.h" -DSERVERPREFIX=S_ -DHURD_SERVER=1 -I"$H" -I"$H/hurd" -I/usr/include "$H/hurd/$d.defs" \
		| mig -cc cat - /dev/null -prefix netfs_ -sheader "inc/libnetfs/${d}_S.h" -server /dev/null -user /dev/null
done
gcc -E -x c -imacros mig-mutate.h -DSERVERPREFIX=S_ -DHURD_SERVER=1 -D_GNU_SOURCE -I. -I"$H" -I"$H/hurd" -I/usr/include "$H/hurd/pci.defs" \
	| mig -cc cat - /dev/null -sheader pci_S.h -server pciServer.c -user /dev/null
gcc -E -x c -DSERVERPREFIX=S_ -DHURD_SERVER=1 -D_GNU_SOURCE -I. -I"$H" -I"$H/hurd" -I/usr/include "$H/hurd/startup_notify.defs" \
	| mig -cc cat - /dev/null -sheader startup_notify_S.h -server startup_notifyServer.c -user /dev/null

PA_OBJS=""
for f in main.c pci-ops.c netfs_impl.c pcifs.c ncache.c options.c func_files.c device_map.c pciServer.c startup_notifyServer.c; do
	o="${f%.c}.o"
	gcc -O2 -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -I. -Iinc -I"$H" -I"$H/libnetfs" -I"$H/libports" -I"$H/libshouldbeinlibc" -I/usr/include -c "$f" -o "$o"
	PA_OBJS="$PA_OBJS $o"
done
gcc -O2 -static $PA_OBJS -o /hurd/pci-arbiter.static.new \
	-Wl,--start-group \
	-lnetfs -lports -lshouldbeinlibc -liohelp -lihash -lfshelp -ltrivfs -lmachdev \
	-lpciaccess -lpthread -lmachuser -lhurduser -lrt -ldl -lc \
	-Wl,--end-group
mv /hurd/pci-arbiter.static.new /hurd/pci-arbiter.static
chmod 0755 /hurd/pci-arbiter.static

gcc -O2 $PA_OBJS -o /hurd/pci-arbiter.new \
	-lnetfs -lports -lshouldbeinlibc -liohelp -lihash -lfshelp -ltrivfs -lmachdev \
	-lpciaccess -lpthread -lmachuser -lhurduser
mv /hurd/pci-arbiter.new /hurd/pci-arbiter
chmod 0755 /hurd/pci-arbiter

cd "$H/rumpdisk"
gcc -O2 -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -D_RUMP_SATA -I. -I"$H" -I/usr/include -c main.c -o main.disk.o
gcc -O2 -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -D_RUMP_SATA -I. -I"$H" -I/usr/include -c block-rump.c -o block-rump.disk.o
gcc -O2 -static main.disk.o block-rump.disk.o -o /hurd/rumpdisk.static.new \
	-Wl,--start-group \
	-lmachdev -lports -ltrivfs -lshouldbeinlibc -liohelp -lihash -lfshelp -lirqhelp \
	-lrumpdev_scsipi_pic \
	-Wl,--whole-archive -lrumpvfs_nofifofs_pic -lrumpdev_virtio_ld_pic -lrumpdev_pci_virtio_blk_pic \
	-lrumpdev_ahcisata_pic -lrumpdev_piixide_pic -lrumpdev_ata_pic \
	-lrumpdev_disk_pic -lrumpdev_pci_pic -lrumpdev_pic -lrumpvfs_pic -lrump_pic -lrumpuser_pic -Wl,--no-whole-archive \
	-lpthread -lpciaccess -lmachuser -lhurduser -lrt -ldl -lc \
	-Wl,--end-group
mv /hurd/rumpdisk.static.new /hurd/rumpdisk.static
chmod 0755 /hurd/rumpdisk.static

cd "$H/rumpnet"
gcc -O2 -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -I. -I"$H" -I/usr/include -c main.c -o main.o
gcc -O2 -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -I. -I"$H" -I/usr/include -c net-rump.c -o net-rump.o
gcc -O2 main.o net-rump.o -o /hurd/rumpnet.new \
	-lmachdev -lports -ltrivfs -lshouldbeinlibc -liohelp -lihash -lfshelp -lirqhelp \
	-Wl,--no-as-needed -lrumpdev_virtio_if_vioif -lrumpdev_pci_virtio_net -lrumpdev_pci_if_wm \
	-lrump -lrumpuser -lrumpdev -lrumpdev_miiphy -lrumpdev_pci -lrumpvfs -lrumpvfs_nofifofs \
	-lrumpnet -lrumpnet_net -lrumpnet_netinet -lrumpnet_local -lrumpdev_bpf -Wl,--as-needed \
	-lpthread -lpciaccess -ldl -lmachuser -lhurduser
mv /hurd/rumpnet.new /hurd/rumpnet
chmod 0755 /hurd/rumpnet

echo "=== 5. Configuring Hurd VirtIO 1.0 translators, networking, and CI user ==="
settrans -cp /dev/ld0 /hurd/storeio -T typed device:@/dev/rumpdisk:ld0
settrans -cp /dev/ld0s1 /hurd/storeio -T typed part:1:device:@/dev/rumpdisk:ld0
settrans -cp /dev/rumpnet /hurd/rumpnet
settrans -cp /dev/vioif0 /hurd/devnode -M /dev/rumpnet vioif0

sed -i -E 's#^/dev/(hd0s1|wd0s1)#/dev/ld0s1#' /etc/fstab
sed -i 's|/dev/eth0|/dev/vioif0|g' /etc/network/interfaces
rm -f /etc/network/if-up.d/ntpdate
if [ -f /etc/default/hurd-console ]; then
	sed -i 's/^ENABLE=.*/ENABLE=false/' /etc/default/hurd-console
fi

# Create the CI user with passwordless sudo. Avoid useradd -m copying xattrs
# from /etc/skel, which Hurd's ext2fs rejects with EOPNOTSUPP.
if ! id -u ` + guestUser + ` >/dev/null 2>&1; then
	useradd -M -d /home/` + guestUser + ` -s /bin/bash -G sudo ` + guestUser + `
	mkdir -p /home/` + guestUser + `
	cp -r /etc/skel/. /home/` + guestUser + `/ 2>/dev/null || true
	chown -R ` + guestUser + `:` + guestUser + ` /home/` + guestUser + `
fi
printf '%s:%s\n' '` + guestUser + `' '` + guestPassword + `' | chpasswd

mkdir -p /etc/sudoers.d
printf '%s ALL=(ALL) NOPASSWD: ALL\n' '` + guestUser + `' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

passwd -l demo 2>/dev/null || true
passwd -l root 2>/dev/null || true

# Persist serial console and zero GRUB countdown for BIOS fallback too.
sed -i -E \
	-e 's/^#?GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' \
	-e 's/^#?GRUB_CMDLINE_GNUMACH=.*/GRUB_CMDLINE_GNUMACH="console=com0"/' \
	/etc/default/grub
grep -q '^GRUB_TIMEOUT=' /etc/default/grub || echo 'GRUB_TIMEOUT=0' >> /etc/default/grub
grep -q '^GRUB_CMDLINE_GNUMACH=' /etc/default/grub || echo 'GRUB_CMDLINE_GNUMACH="console=com0"' >> /etc/default/grub
update-grub || true

mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /etc/ssh/sshd_config.d/00-build.conf /root/.ssh/authorized_keys

# Clean build scratch trees and apt caches so the final image stays compact.
rm -rf /root/src-build /root/build-gnumach /root/build-pciaccess /root/build-rump
apt-get clean
rm -rf /var/lib/apt/lists/*
sync
`
}

// prepareDiskOffline creates a sparse rawDisk of diskSizeGB + espSizeMB from
// baseImg, expands MBR partition 1, extracts its ext2 UUID, builds a standalone
// UEFI Multiboot2 grub-efi-amd64 BOOTX64.EFI into a 64 MiB FAT32 ESP appended
// as MBR partition 2 (type 0xef), patches BIOS /boot/grub/grub.cfg, and injects
// the temporary root SSH key using debugfs without requiring root privileges.
func prepareDiskOffline(ctx context.Context, tc *buildy.TargetContext, tmpDir, baseImg, rawDisk string, diskSizeGB int64, authorizedKey string) error {
	src, err := os.Open(baseImg)
	if err != nil {
		return err
	}
	defer src.Close()

	var mbr [mbrSectorSize]byte
	if _, err := io.ReadFull(src, mbr[:]); err != nil {
		return fmt.Errorf("reading MBR: %w", err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xaa {
		return errors.New("invalid MBR boot signature")
	}
	p1Start := uint64(binary.LittleEndian.Uint32(mbr[446+8 : 446+12]))
	p1Sectors := uint64(binary.LittleEndian.Uint32(mbr[446+12 : 446+16]))
	if p1Start == 0 || p1Sectors == 0 {
		return fmt.Errorf("unexpected MBR partition 1: start=%d sectors=%d", p1Start, p1Sectors)
	}

	rootEndBytes := diskSizeGB << 30
	espBytes := int64(espSizeMB) << 20
	totalBytes := rootEndBytes + espBytes

	p1Offset := int64(p1Start) * mbrSectorSize
	p1OldBytes := int64(p1Sectors) * mbrSectorSize
	newP1Bytes := rootEndBytes - p1Offset
	newP1Sectors := uint64(newP1Bytes / mbrSectorSize)
	if newP1Sectors < p1Sectors {
		return fmt.Errorf("target disk size %d GiB is smaller than base partition", diskSizeGB)
	}
	espStartSec := uint32(rootEndBytes / mbrSectorSize)
	espSectors := uint32(espBytes / mbrSectorSize)

	// Copy the pre-partition region (MBR + GRUB core.img) into rawDisk.
	dst, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		dst.Close()
		return err
	}
	if _, err := io.CopyN(dst, src, p1Offset); err != nil {
		dst.Close()
		return fmt.Errorf("copying MBR/bootloader: %w", err)
	}
	binary.LittleEndian.PutUint32(mbr[446+12:446+16], uint32(newP1Sectors))
	// Append MBR partition 2 (type 0xef, FAT32 EFI System Partition).
	p2 := mbr[446+16 : 446+32]
	p2[0] = 0x00
	p2[1], p2[2], p2[3] = 0xfe, 0xff, 0xff
	p2[4] = 0xef
	p2[5], p2[6], p2[7] = 0xfe, 0xff, 0xff
	binary.LittleEndian.PutUint32(p2[8:12], espStartSec)
	binary.LittleEndian.PutUint32(p2[12:16], espSectors)

	if _, err := dst.WriteAt(mbr[:], 0); err != nil {
		dst.Close()
		return fmt.Errorf("updating MBR: %w", err)
	}
	if err := dst.Truncate(totalBytes); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}

	// Extract partition 1 sparsely to p1.ext2 so e2fsck/resize2fs/debugfs run
	// without loop mounts or root.
	p1Path := filepath.Join(tmpDir, "p1.ext2")
	p1File, err := os.Create(p1Path)
	if err != nil {
		return err
	}
	if err := p1File.Truncate(newP1Bytes); err != nil {
		p1File.Close()
		return err
	}
	if err := copySparseRange(src, p1Offset, p1OldBytes, p1File, 0); err != nil {
		p1File.Close()
		return fmt.Errorf("extracting partition 1: %w", err)
	}
	if err := p1File.Close(); err != nil {
		return err
	}

	e2fsckBin := resolveSbinTool("e2fsck")
	resize2fsBin := resolveSbinTool("resize2fs")
	debugfsBin := resolveSbinTool("debugfs")

	// e2fsck returns exit code 0 (clean) or 1 (errors corrected).
	fsckCmd := exec.CommandContext(ctx, e2fsckBin, "-f", "-y", p1Path)
	fsckCmd.Stdout = tc.Output()
	fsckCmd.Stderr = tc.Output()
	if err := fsckCmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck: %w", err)
		}
	}
	if err := tc.Command(ctx, resize2fsBin, p1Path); err != nil {
		return fmt.Errorf("resize2fs: %w", err)
	}

	// Extract the ext2 root filesystem UUID so BOOTX64.EFI finds partition 1 reliably.
	statsOut, err := exec.CommandContext(ctx, debugfsBin, "-R", "stats", p1Path).Output()
	if err != nil {
		return fmt.Errorf("reading ext2 stats via debugfs: %w", err)
	}
	rootUUID := extractExt2UUID(string(statsOut))
	if rootUUID == "" {
		return errors.New("could not determine ext2 root filesystem UUID")
	}

	// Build standalone UEFI Multiboot2 BOOTX64.EFI and write the FAT32 ESP.
	espPath := filepath.Join(tmpDir, "esp.img")
	if err := buildUEFIESP(ctx, tc, tmpDir, espPath, rootUUID); err != nil {
		return fmt.Errorf("building UEFI ESP: %w", err)
	}

	// Read and patch BIOS /boot/grub/grub.cfg for the initial IDE build boot.
	grubOut, err := exec.CommandContext(ctx, debugfsBin, "-R", "cat /boot/grub/grub.cfg", p1Path).Output()
	if err != nil {
		return fmt.Errorf("reading /boot/grub/grub.cfg via debugfs: %w", err)
	}
	patchedGrub := patchGrubCfg(string(grubOut))
	grubFile := filepath.Join(tmpDir, "grub.cfg")
	if err := os.WriteFile(grubFile, []byte(patchedGrub), 0644); err != nil {
		return err
	}

	pubKeyFile := filepath.Join(tmpDir, "authorized_keys")
	if err := os.WriteFile(pubKeyFile, []byte(authorizedKey+"\n"), 0600); err != nil {
		return err
	}
	buildConfFile := filepath.Join(tmpDir, "00-build.conf")
	if err := os.WriteFile(buildConfFile, []byte("PermitRootLogin prohibit-password\nUseDNS no\n"), 0644); err != nil {
		return err
	}

	cmds := strings.Join([]string{
		"rm /boot/grub/grub.cfg",
		"write " + grubFile + " /boot/grub/grub.cfg",
		"set_inode_field /boot/grub/grub.cfg uid 0",
		"set_inode_field /boot/grub/grub.cfg gid 0",
		"set_inode_field /boot/grub/grub.cfg mode 0100644",
		"mkdir /root/.ssh",
		"set_inode_field /root/.ssh uid 0",
		"set_inode_field /root/.ssh gid 0",
		"set_inode_field /root/.ssh mode 040700",
		"rm /root/.ssh/authorized_keys",
		"write " + pubKeyFile + " /root/.ssh/authorized_keys",
		"set_inode_field /root/.ssh/authorized_keys uid 0",
		"set_inode_field /root/.ssh/authorized_keys gid 0",
		"set_inode_field /root/.ssh/authorized_keys mode 0100600",
		"rm /etc/ssh/sshd_config.d/00-build.conf",
		"write " + buildConfFile + " /etc/ssh/sshd_config.d/00-build.conf",
		"set_inode_field /etc/ssh/sshd_config.d/00-build.conf uid 0",
		"set_inode_field /etc/ssh/sshd_config.d/00-build.conf gid 0",
		"set_inode_field /etc/ssh/sshd_config.d/00-build.conf mode 0100644",
	}, "\n") + "\n"

	dbgCmd := exec.CommandContext(ctx, debugfsBin, "-w", p1Path)
	dbgCmd.Stdin = strings.NewReader(cmds)
	var dbgOut bytes.Buffer
	dbgCmd.Stdout = &dbgOut
	dbgCmd.Stderr = &dbgOut
	if err := dbgCmd.Run(); err != nil {
		return fmt.Errorf("debugfs injection failed: %w\n%s", err, dbgOut.String())
	}

	// Copy only non-hole extents of p1.ext2 back into rawDisk at p1Offset,
	// then write esp.img at rootEndBytes.
	in, err := os.Open(p1Path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(rawDisk, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := copySparseRange(in, 0, newP1Bytes, out, p1Offset); err != nil {
		return fmt.Errorf("writing partition 1 back: %w", err)
	}
	espIn, err := os.Open(espPath)
	if err != nil {
		return err
	}
	defer espIn.Close()
	if err := copySparseRange(espIn, 0, espBytes, out, rootEndBytes); err != nil {
		return fmt.Errorf("writing UEFI ESP: %w", err)
	}
	return nil
}

// buildUEFIESP formats a 64 MiB FAT32 filesystem image containing a standalone
// grub-efi-amd64 Multiboot2 loader at /EFI/BOOT/BOOTX64.EFI.
func buildUEFIESP(ctx context.Context, tc *buildy.TargetContext, tmpDir, espPath, rootUUID string) error {
	grubCfg := fmt.Sprintf(`serial --unit=0 --speed=115200
terminal_input serial
terminal_output serial
set timeout=0
set default=0
menuentry 'GNU/Hurd VirtIO 1.0' {
	insmod part_msdos
	insmod part_gpt
	insmod ext2
	insmod multiboot2
	insmod gzio
	search --no-floppy --fs-uuid --set=root %s
	echo 'Loading GNU Mach (Multiboot2)...'
	multiboot2 /boot/gnumach-virtio-amd64.gz root=part:1:device:ld0 console=com0
	echo 'Loading Hurd servers...'
	module2 /hurd/pci-arbiter.static pci-arbiter --host-priv-port='${host-port}' --device-master-port='${device-port}' --next-task='${disk-task}' '$(pci-task=task-create)' '$(task-resume)'
	module2 /hurd/rumpdisk.static rumpdisk --next-task='${fs-task}' '$(disk-task=task-create)'
	module2 /hurd/ext2fs.static ext2fs --readonly --multiboot-command-line='${kernel-command-line}' --exec-server-task='${exec-task}' -T typed '${root}' '$(fs-task=task-create)'
	module2 /lib/ld-x86-64.so.1 exec /hurd/exec '$(exec-task=task-create)'
}
`, rootUUID)
	cfgPath := filepath.Join(tmpDir, "grub-efi.cfg")
	if err := os.WriteFile(cfgPath, []byte(grubCfg), 0644); err != nil {
		return err
	}
	efiPath := filepath.Join(tmpDir, "BOOTX64.EFI")
	if err := buildHurdGRUB212EFI(ctx, tc, cfgPath, efiPath); err != nil {
		return err
	}
	f, err := os.Create(espPath)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(espSizeMB) << 20); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Use 1 sector per cluster so 64 MiB FAT32 has >= 65525 clusters for EDK2 FatDxe.
	if err := tc.Command(ctx, resolveSbinTool("mkfs.vfat"), "-F", "32", "-s", "1", "-n", "EFI", espPath); err != nil {
		return err
	}
	if err := tc.Command(ctx, "mmd", "-i", espPath, "::/EFI", "::/EFI/BOOT"); err != nil {
		return err
	}
	return tc.Command(ctx, "mcopy", "-i", espPath, efiPath, "::/EFI/BOOT/BOOTX64.EFI")
}

// buildHurdGRUB212EFI builds a standalone UEFI Multiboot2 BOOTX64.EFI inside a
// pinned Ubuntu 24.04 (GRUB 2.12) Docker container. Ubuntu 26.04's GRUB 2.14
// sets IMAGE_DLLCHARACTERISTICS_NX_COMPAT with write-protected PE sections that
// page-fault inside GRUB's own memdisk loader under EDK2 2025.11 (CLOUDHV.fd
// and Homebrew edk2-x86_64-code.fd).
func buildHurdGRUB212EFI(ctx context.Context, tc *buildy.TargetContext, cfgPath, efiPath string) error {
	const dockerTag = "ostopia-hurd-grub:1"
	const dockerfile = `FROM ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    grub-efi-amd64-bin grub-common \
    && rm -rf /var/lib/apt/lists/*
`
	dfDir, err := os.MkdirTemp("", "ostopia-hurd-grub-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dfDir)
	if err := os.WriteFile(filepath.Join(dfDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	if err := tc.Command(ctx, "docker", "build", "-q", "-t", dockerTag, dfDir); err != nil {
		return fmt.Errorf("building Hurd GRUB 2.12 Docker image: %w", err)
	}
	absCfg, err := filepath.Abs(cfgPath)
	if err != nil {
		return err
	}
	absOutDir, err := filepath.Abs(filepath.Dir(efiPath))
	if err != nil {
		return err
	}
	outName := filepath.Base(efiPath)
	cmd := fmt.Sprintf("grub-mkstandalone -O x86_64-efi -o /out/%s --modules='part_msdos part_gpt fat ext2 multiboot2 gzio search search_fs_uuid serial terminal normal boot' boot/grub/grub.cfg=/in/grub.cfg && chmod 644 /out/%s", outName, outName)
	return tc.Command(ctx, "docker", "run", "--rm",
		"-v", absCfg+":/in/grub.cfg:ro",
		"-v", absOutDir+":/out",
		dockerTag, "bash", "-c", cmd)
}

var ext2UUIDRE = regexp.MustCompile(`(?m)^Filesystem UUID:\s+([0-9a-fA-F-]+)\s*$`)

func extractExt2UUID(statsOutput string) string {
	m := ext2UUIDRE.FindStringSubmatch(statsOutput)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}

// copySparseRange copies non-zero data from src [srcOff, srcOff+length) into
// dst starting at dstOff, skipping both filesystem holes and all-zero blocks
// so dst stays sparse and avoids writing gigabytes of zeros.
func copySparseRange(src *os.File, srcOff, length int64, dst *os.File, dstOff int64) error {
	const chunkSize = 64 << 10
	buf := make([]byte, chunkSize)
	for res := range sparse.ExtentsInRange(src, srcOff, length) {
		ext, err := res.Value()
		if err != nil {
			return err
		}
		rem := ext.Length
		off := ext.Offset
		for rem > 0 {
			n := int64(len(buf))
			if rem < n {
				n = rem
			}
			got, err := io.ReadFull(src, buf[:n])
			if err != nil {
				return err
			}
			if !isAllZero(buf[:got]) {
				if _, err := dst.WriteAt(buf[:got], dstOff+(off-srcOff)); err != nil {
					return err
				}
			}
			off += int64(got)
			rem -= int64(got)
		}
	}
	return nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

var (
	grubTimeoutRE   = regexp.MustCompile(`(?m)^([ \t]*set timeout=)[0-9]+`)
	grubMultibootRE = regexp.MustCompile(`(?m)^([ \t]*multiboot[ \t]+/boot/gnumach[^\n]*)`)
)

// patchGrubCfg sets GRUB's timeout to 0 and appends console=com0 to gnumach
// multiboot lines if not already present.
func patchGrubCfg(cfg string) string {
	cfg = grubTimeoutRE.ReplaceAllString(cfg, "${1}0")
	cfg = grubMultibootRE.ReplaceAllStringFunc(cfg, func(line string) string {
		if strings.Contains(line, "console=com0") {
			return line
		}
		return strings.TrimRight(line, " \t") + " console=com0"
	})
	return cfg
}

func parseDiskSizeGB(s string) (int64, error) {
	s = strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(s)), "G"), "GB")
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 5 {
		return 0, fmt.Errorf("invalid disk-size-gb %q (must be integer >= 5)", s)
	}
	return n, nil
}

func resolveSbinTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/usr/sbin", "/sbin"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}
