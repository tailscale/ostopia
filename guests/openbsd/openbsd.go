// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package openbsd builds an OpenBSD QCOW2 image for QEMU-based CI VMs.
//
// OpenBSD has no cloud image, so the builder runs the installer unattended: it
// PXE-boots bsd.rd from QEMU's built-in TFTP server, answers the installer's
// first prompts over the serial console, and serves it an autoinstall(8)
// response file and the install sets over HTTP. It then boots the installed
// system and configures it over SSH.
package openbsd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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

const (
	openbsdVersion = "8.0"
	openbsdV       = "80"

	// sha256SigSHA256* pin the OpenBSD release: SHA256.sig is signed and lists
	// the SHA-256 of every other file we download. The installer also verifies
	// its signature.
	sha256SigSHA256AMD64 = "363a61a4ce9f55bf73db6acd4e42533b49210bf033b24da759190d4e8ba8dfa2"
	sha256SigSHA256ARM64 = "5f7c2a7ab10004d546445711ff107522ecd71f1bae3de3b329a7ef7eb223b799"

	// user and password are the CI guest's login credentials.
	user     = "openbsd"
	password = "admin"

	// slirpHost is the host's address as seen from QEMU user networking.
	slirpHost = "10.0.2.2"
)

func openbsdSetsURL(arch string) string {
	return "https://cdn.openbsd.org/pub/OpenBSD/" + openbsdVersion + "/" + arch
}

func openbsdSigSHA256(arch string) string {
	if arch == "arm64" {
		return sha256SigSHA256ARM64
	}
	return sha256SigSHA256AMD64
}

func openbsdSetsFiles(arch string) []string {
	if arch == "arm64" {
		return []string{
			"miniroot" + openbsdV + ".img",
			"bsd.rd",
			"bsd",
			"bsd.mp",
			"base" + openbsdV + ".tgz",
			"comp" + openbsdV + ".tgz",
			"man" + openbsdV + ".tgz",
			"BUILDINFO",
			"INSTALL.arm64",
		}
	}
	return []string{
		"pxeboot",
		"bsd.rd",
		"bsd",
		"bsd.mp",
		"base" + openbsdV + ".tgz",
		"comp" + openbsdV + ".tgz",
		"man" + openbsdV + ".tgz",
		"BUILDINFO",
		"INSTALL.amd64",
	}
}

type builder struct {
	arch string
}

// New returns the builder for the OpenBSD amd64 QEMU CI guest image.
func New() ostopia.Builder { return builder{arch: "amd64"} }

// NewARM64 returns the builder for the OpenBSD arm64 QEMU CI guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64"} }

func (b builder) Spec() image.Spec {
	return image.Spec{OS: "openbsd", Version: openbsdVersion, Arch: b.arch}
}

func (b builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"openbsd-arm64", "openbsd-" + openbsdVersion + "-arm64"}
	}
	return []string{"openbsd", "openbsd-" + openbsdVersion}
}

func (b builder) Desc() string {
	return "OpenBSD " + openbsdVersion
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	setsDir := filepath.Join(cfg.CacheRoot, "openbsd-sets", openbsdVersion+"-"+b.arch)
	manifest := ostopia.ManifestSpec{
		Spec:       spec,
		Hypervisor: image.HypervisorQEMU,
		DiskFile:   "disk.qcow2",
	}
	uploadFiles := []string{"disk.qcow2"}

	var minted *ostopia.VersionDir

	bd.Target("deps", &buildy.Target{
		Desc:      "Ensure QEMU is installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return ostopia.EnsureQEMU(ctx, cfg, tc.Logf)
		},
	})

	bd.Target("download", &buildy.Target{
		Desc:      "Download and verify OpenBSD install sets against pinned SHA256.sig",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return downloadSets(ctx, cfg, b.arch, setsDir, tc.Logf)
		},
	})

	bd.Target("build", &buildy.Target{
		Desc:      fmt.Sprintf("Build %s QCOW2 image into a fresh version dir", spec.ID()),
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, spec)
			if err != nil {
				return err
			}
			minted = vd
			tc.Logf("building %s image into %s", spec.ID(), vd.Dir)
			if err := buildImage(ctx, tc, cfg, b.arch, setsDir, vd); err != nil {
				return err
			}
			_, err = ostopia.WriteManifest(vd, manifest)
			return err
		},
	})

	bd.Target("push", &buildy.Target{
		Desc:      fmt.Sprintf("Build, record boot extents, and upload %s image to S3", spec.ID()),
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built version dir available to push")
			}
			return ostopia.Publish(ctx, cfg, minted, manifest, uploadFiles, tc.Logf)
		},
	})

	return nil
}

// downloadSets fetches SHA256.sig, verifies it against the pinned digest, and
// downloads and verifies every file in openbsdSetsFiles(arch).
func downloadSets(ctx context.Context, cfg ostopia.Config, arch, setsDir string, logf func(string, ...any)) error {
	if err := os.MkdirAll(setsDir, 0755); err != nil {
		return err
	}

	files := openbsdSetsFiles(arch)
	sigSHA := openbsdSigSHA256(arch)
	baseURL := openbsdSetsURL(arch)

	verifiedPath := filepath.Join(setsDir, ".verified")
	if setsAlreadyVerified(setsDir, verifiedPath, sigSHA, files) {
		return nil
	}

	sigPath := filepath.Join(setsDir, "SHA256.sig")
	if err := verifyFileSHA256(sigPath, sigSHA); err != nil {
		_ = os.Remove(sigPath)
		err = ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
			Dest:   sigPath,
			URL:    baseURL + "/SHA256.sig",
			SHA256: sigSHA,
		}, logf)
		if err != nil {
			return fmt.Errorf("downloading SHA256.sig: %w", err)
		}
	}

	hashes, err := parseSHA256Sig(sigPath)
	if err != nil {
		return fmt.Errorf("parsing %s: %w", sigPath, err)
	}

	for _, name := range files {
		want, ok := hashes[name]
		if !ok {
			return fmt.Errorf("%s not found in SHA256.sig", name)
		}
		dst := filepath.Join(setsDir, name)
		if err := verifyFileSHA256(dst, want); err == nil {
			continue
		}
		_ = os.Remove(dst)
		err = ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
			Dest:   dst,
			URL:    baseURL + "/" + name,
			SHA256: want,
		}, logf)
		if err != nil {
			return fmt.Errorf("downloading %s: %w", name, err)
		}
	}

	return os.WriteFile(verifiedPath, []byte(sigSHA+"\n"), 0644)
}

func setsAlreadyVerified(setsDir, verifiedPath, wantSigSHA string, files []string) bool {
	b, err := os.ReadFile(verifiedPath)
	if err != nil || strings.TrimSpace(string(b)) != wantSigSHA {
		return false
	}
	if _, err := os.Stat(filepath.Join(setsDir, "SHA256.sig")); err != nil {
		return false
	}
	for _, name := range files {
		if _, err := os.Stat(filepath.Join(setsDir, name)); err != nil {
			return false
		}
	}
	return true
}

func parseSHA256Sig(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	hashes := make(map[string]string)
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "SHA256 (")
		if !ok {
			continue
		}
		name, sum, ok := strings.Cut(rest, ") = ")
		if !ok || name == "" || sum == "" {
			continue
		}
		hashes[name] = strings.TrimSpace(sum)
	}
	return hashes, nil
}

func verifyFileSHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", path, got, want)
	}
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, arch, setsDir string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "openbsd-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	// Cross-compile cigocacher (the GOCACHEPROG client) for the guest before
	// touching QEMU so any compile error fails fast.
	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (openbsd/%s)", arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "openbsd", arch, ""); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	tc.Logf("creating %s disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "qcow2", outDisk, diskSize); err != nil {
		return fmt.Errorf("creating disk image: %w", err)
	}

	if err := install(ctx, tc, arch, setsDir, tmpDir, outDisk, ramMB, cpus); err != nil {
		return err
	}
	if err := configure(ctx, tc, arch, tmpDir, outDisk, cacherOut, ramMB, cpus); err != nil {
		return err
	}

	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	return nil
}

// install runs the OpenBSD installer to install onto outDisk, then waits for it
// to reboot, which stops QEMU.
func install(ctx context.Context, tc *buildy.TargetContext, arch, setsDir, tmpDir, outDisk, ramMB, cpus string) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srvURL := fmt.Sprintf("http://%s:%d", slirpHost, port)
	mux := http.NewServeMux()
	mux.Handle("/sets/", http.StripPrefix("/sets/", http.FileServer(http.Dir(setsDir))))
	mux.HandleFunc("/install.conf", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, installConf(arch, fmt.Sprintf("%s:%d", slirpHost, port), srvURL+"/disklabel"))
	})
	mux.HandleFunc("/disklabel", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, disklabelTemplate)
	})
	httpSrv := &http.Server{Handler: logRequests(mux, tc.Logf)}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	serialSock := filepath.Join(tmpDir, "serial.sock")
	tc.Logf("booting the OpenBSD (%s) installer...", arch)

	bin, machine, cpu := qemu.BootDefaultsForArch(arch)
	args := []string{
		"-name", "openbsd-install",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", outDisk),
		"-device", "virtio-blk-pci,drive=hd0",
	}
	if arch == "arm64" {
		fw := qemu.FindARM64Firmware()
		if fw == "" {
			return errors.New("arm64 UEFI firmware not found (install qemu-efi-aarch64)")
		}
		miniroot := filepath.Join(setsDir, "miniroot"+openbsdV+".img")
		args = append(args,
			"-bios", fw,
			"-drive", fmt.Sprintf("file=%s,format=raw,readonly=on,if=none,id=hd1", miniroot),
			"-device", "virtio-blk-pci,drive=hd1",
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", "user,id=net0",
		)
	} else {
		// The TFTP root has pxeboot, which loads etc/boot.conf and then bsd.rd.
		tftpDir := filepath.Join(tmpDir, "tftp")
		if err := os.MkdirAll(filepath.Join(tftpDir, "etc"), 0755); err != nil {
			return err
		}
		for _, f := range []string{"pxeboot", "bsd.rd"} {
			if err := qemubuild.CopyFile(filepath.Join(setsDir, f), filepath.Join(tftpDir, f)); err != nil {
				return fmt.Errorf("copying %s to TFTP root: %w", f, err)
			}
		}
		if err := os.WriteFile(filepath.Join(tftpDir, "etc", "boot.conf"), []byte("set tty com0\nboot bsd.rd\n"), 0644); err != nil {
			return fmt.Errorf("writing boot.conf: %w", err)
		}
		args = append(args,
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,tftp=%s,bootfile=pxeboot", tftpDir),
			"-boot", "order=n",
		)
	}
	args = append(args,
		// The installer reboots when it is done, so stop there.
		"-no-reboot",
		"-chardev", fmt.Sprintf("socket,id=ser0,path=%s,server=on,wait=on", serialSock),
		"-serial", "chardev:ser0",
		"-display", "none",
	)
	vm, err := qemubuild.StartRawVM(ctx, bin, args, "", tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	exited := false
	defer func() {
		if !exited {
			vm.Kill()
			<-vm.Done
		}
	}()

	con, err := dialSerial(ctx, serialSock, vm.Done, tc.Logf)
	if err != nil {
		return err
	}
	defer con.Close()

	if arch == "amd64" {
		// Pre-partition sd0 with an MBR containing both a 16 MiB FAT EFI System
		// Partition (0xEF, mapped as sd0i) and an active OpenBSD partition (0xA6).
		// This produces a dual BIOS+UEFI disk that boots under SeaBIOS (QEMU and
		// thv-kvm) as well as UEFI (thv-nitro with NitroBoot.efi and thv-kvm UEFI).
		if err := con.respond(ctx, "(A)utoinstall or (S)hell? ", "s"); err != nil {
			return err
		}
		if err := con.respond(ctx, "# ", "(cd /dev && sh MAKEDEV sd0) && fdisk -iy -b 32768 sd0 && exit"); err != nil {
			return err
		}
	}
	if err := con.respond(ctx, "(A)utoinstall or (S)hell? ", "a"); err != nil {
		return err
	}
	if err := con.respond(ctx, "Response file location? ", srvURL+"/install.conf"); err != nil {
		return err
	}

	// On failure, autoinstall drops to a shell instead of rebooting.
	failed := make(chan struct{})
	go func() {
		if con.waitFor("failed; check /tmp/ai/ai.log") {
			close(failed)
		}
	}()

	select {
	case err := <-vm.Done:
		exited = true
		if err != nil {
			return fmt.Errorf("installer QEMU: %w", err)
		}
	case <-failed:
		return errors.New("autoinstall failed; see the console log above")
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Minute):
		return errors.New("installer timed out after 30m")
	}

	if !con.saw("CONGRATULATIONS!") {
		return errors.New("installer exited without finishing; see the console log above")
	}
	tc.Logf("install done")
	return nil
}

// installConf returns the autoinstall(8) response file, installing the sets
// from the HTTP server at hostPort and partitioning with the disklabel(8)
// template at disklabelURL. Questions it does not answer take the default.
func installConf(arch, hostPort, disklabelURL string) string {
	consoleLines := `Change the default console to com0 = yes
Which speed should com0 use = 115200
`
	// On amd64, install() pre-partitions sd0 with an MBR containing a 0xEF EFI
	// System Partition and an active 0xA6 OpenBSD partition, so select the
	// existing OpenBSD area instead of wiping the MBR.
	partLine := "Use (W)hole disk MBR, whole disk (G)PT, (O)penBSD area or (E)dit = O"
	if arch == "arm64" {
		consoleLines = ""
		partLine = "Use (W)hole disk or (E)dit the GPT = whole"
	}
	return `System hostname = openbsd-ci
Network interface to configure = vio0
IPv4 address for vio0 = autoconf
IPv6 address for vio0 = none
Password for root account = ` + password + `
Start sshd(8) by default = yes
Do you expect to run the X Window System = no
` + consoleLines + `Setup a user = ` + user + `
Full name for user ` + user + ` = ` + user + `
Password for user ` + user + ` = ` + password + `
Allow root ssh login = yes
What timezone are you in = UTC
Which disk is the root disk = sd0
` + partLine + `
URL to autopartitioning template for disklabel = ` + disklabelURL + `
Location of sets = http
HTTP proxy URL = none
HTTP Server = http://` + hostPort + `
Server directory = sets
Set name(s) = -game* -x*
Location of sets = done
`
}

// disklabelTemplate lays out the root disk as one big root filesystem so CI
// jobs do not run out of space on a small /usr or /home.
const disklabelTemplate = `/	2G-*	100%
swap	1G
`

// configure boots the installed system and configures it over SSH, then shuts
// it down.
func configure(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, outDisk, cacherOut, ramMB, cpus string) error {
	port, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "serial.log")
	tc.Logf("booting the installed system (%s)...", arch)
	bin, machine, cpu := qemu.BootDefaultsForArch(arch)
	args := []string{
		"-name", "openbsd-build",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", outDisk),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
		"-serial", fmt.Sprintf("file:%s", serialLog),
		"-display", "none",
	}
	if arch == "arm64" {
		fw := qemu.FindARM64Firmware()
		if fw == "" {
			return errors.New("arm64 UEFI firmware not found (install qemu-efi-aarch64)")
		}
		args = append(args, "-bios", fw)
	}
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	exited := false
	defer func() {
		if !exited {
			vm.Kill()
			<-vm.Done
		}
	}()

	// Log in as root during the build. The last setup step disallows root SSH.
	sc, err := qemubuild.WaitForSSH(ctx, port, "root", []ssh.AuthMethod{ssh.Password(password)}, 10*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available: %w", err)
	}
	defer sc.Close()

	if err := qemubuild.SSHCopy(sc, cacherOut, "/usr/local/bin/cigocacher"); err != nil {
		return fmt.Errorf("copying cigocacher: %w", err)
	}
	if err := qemubuild.SSHWrite(sc, []byte(rcConfLocal), "/etc/rc.conf.local"); err != nil {
		return fmt.Errorf("writing rc.conf.local: %w", err)
	}

	// waitRelink waits for /etc/rc's background kernel relink (KARL). The
	// brackets keep pgrep from matching the shell running it.
	const waitRelink = "while pgrep -qf '[r]eorder_kernel'; do sleep 1; done"
	setupCmds := []string{
		// The installer pointed installurl(5) at the build's HTTP server.
		"echo https://cdn.openbsd.org/pub/OpenBSD > /etc/installurl",
		// sshd starts before /etc/rc runs rc.firsttime (fw_update and a
		// syspatch check) and relinks the kernel. Let them finish.
		"while pgrep -qf '[/]etc/rc( |$)'; do sleep 1; done",
		waitRelink,
		// Apply binary security patches. syspatch exits 2 after it updates
		// itself, asking to be run again.
		"syspatch || { [ $? = 2 ] && syspatch; }",
		waitRelink,
		"pkg_add -I bash git go sudo--",
		"echo '" + user + " ALL=(ALL) NOPASSWD: ALL' >> /etc/sudoers && visudo -c",
		"echo 'permit nopass " + user + "' > /etc/doas.conf",
		"chmod 0755 /usr/local/bin/cigocacher",
		// Bake GOCACHEPROG so guest Go builds use the in-guest IMDS gocached
		// proxy served by ciguestlet, which injects the cigocached auth token.
		`echo 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"' >> /etc/profile`,
		// Relinking the kernel at every boot would cost CI VMs a CPU for a
		// minute, and they are thrown away before it matters.
		"printf '#!/bin/sh\\n# Disabled for CI VMs.\\nexit 0\\n' > /usr/libexec/reorder_kernel",
	}
	if arch == "amd64" {
		// Populate the 0xEF MBR EFI System Partition (sd0i) with OpenBSD's
		// UEFI bootloader so the image boots under both legacy BIOS and UEFI.
		setupCmds = append(setupCmds,
			"newfs_msdos -F 16 /dev/rsd0i && mount /dev/sd0i /mnt && mkdir -p /mnt/efi/boot && cp /usr/mdec/BOOTX64.EFI /mnt/efi/boot/bootx64.efi && umount /mnt",
			// Do not probe the i440fx's empty IDE channels (~12s), the floppy
			// controller, or the PS/2 keyboard and mouse. Disks are virtio and the
			// console is serial. This must follow the last kernel relink.
			"printf 'disable pciide\\ndisable fdc\\ndisable pckbc\\nquit\\n' | config -ef /bsd",
		)
	}
	setupCmds = append(setupCmds,
		// Boot right away instead of waiting 5s at the boot> prompt.
		"echo boot >> /etc/boot.conf",
		// Do not wait on a resolver for each SSH client.
		"echo 'UseDNS no' >> /etc/ssh/sshd_config",
		"sed -i 's/^PermitRootLogin .*/PermitRootLogin no/' /etc/ssh/sshd_config",
	)
	for _, c := range setupCmds {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			return fmt.Errorf("setup command %q failed: %w", c, err)
		}
	}

	tc.Logf("shutting down VM...")
	_ = qemubuild.SSHRun(sc, "shutdown -p now", tc.Logf)
	sc.Close()

	select {
	case err := <-vm.Done:
		exited = true
		if err != nil {
			tc.Logf("QEMU exited with error: %v", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Minute):
		return errors.New("shutdown timed out after 5m")
	}
}

// rcConfLocal is the image's /etc/rc.conf.local.
const rcConfLocal = `# Settings for CI VMs.

# Don't relink libc, libcrypto, ld.so, and sshd at random offsets on every
# boot; it takes seconds of CPU.
library_aslr=NO

# Daemons CI VMs don't need.
sndiod_flags=NO
smtpd_flags=NO
`

// serialConsole is the installer's serial console.
type serialConsole struct {
	c    net.Conn
	logf func(string, ...any)

	mu   sync.Mutex
	buf  bytes.Buffer // output since the last matched prompt
	all  bytes.Buffer // all output
	cond *sync.Cond
	err  error // read error, once set
}

// dialSerial connects to QEMU's serial socket at path, which QEMU creates soon
// after starting. It fails if QEMU exits first or ctx is canceled.
func dialSerial(ctx context.Context, path string, qemuDone <-chan error, logf func(string, ...any)) (*serialConsole, error) {
	for {
		c, err := net.Dial("unix", path)
		if err == nil {
			s := &serialConsole{c: c, logf: logf}
			s.cond = sync.NewCond(&s.mu)
			go s.read()
			return s, nil
		}
		select {
		case err := <-qemuDone:
			return nil, fmt.Errorf("QEMU exited before serial connect: %v", err)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *serialConsole) read() {
	br := bufio.NewReader(s.c)
	var line []byte
	for {
		b, err := br.ReadByte()
		s.mu.Lock()
		if err != nil {
			s.err = err
			s.cond.Broadcast()
			s.mu.Unlock()
			return
		}
		s.buf.WriteByte(b)
		s.all.WriteByte(b)
		s.cond.Broadcast()
		s.mu.Unlock()
		switch b {
		case '\n':
			s.logf("console: %s", strings.TrimRight(string(line), "\r"))
			line = line[:0]
		default:
			line = append(line, b)
		}
	}
}

// respond waits for prompt and then types answer and Enter.
func (s *serialConsole) respond(ctx context.Context, prompt, answer string) error {
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()

	s.mu.Lock()
	for !bytes.Contains(s.buf.Bytes(), []byte(prompt)) {
		if s.err != nil {
			err := s.err
			s.mu.Unlock()
			return fmt.Errorf("console closed waiting for %q: %w", prompt, err)
		}
		if ctx.Err() != nil {
			s.mu.Unlock()
			return ctx.Err()
		}
		s.cond.Wait()
	}
	s.buf.Reset()
	s.mu.Unlock()

	s.logf("console: answering %q with %q", prompt, answer)
	if _, err := io.WriteString(s.c, answer+"\r"); err != nil {
		return fmt.Errorf("writing to console: %w", err)
	}
	return nil
}

// waitFor waits for the console to print substr since the last matched prompt.
// It reports false if the console closes first.
func (s *serialConsole) waitFor(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !bytes.Contains(s.buf.Bytes(), []byte(substr)) {
		if s.err != nil {
			return false
		}
		s.cond.Wait()
	}
	return true
}

// saw reports whether the console has printed substr.
func (s *serialConsole) saw(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Contains(s.all.Bytes(), []byte(substr))
}

func (s *serialConsole) Close() error { return s.c.Close() }

func logRequests(h http.Handler, logf func(string, ...any)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logf("http: %s %s", r.Method, r.URL)
		h.ServeHTTP(w, r)
	})
}
