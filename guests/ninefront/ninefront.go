// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package ninefront builds a 9front (Plan 9 amd64) QCOW2 image for QEMU-based
// CI VMs from 9front's release qcow2.
//
// It drives the guest over its serial console: it installs cisshd and starts
// it, along with DHCP, at boot, makes the boot loader stop prompting, and then
// boots the result and runs cicheck over SSH to check that it works.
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

const (
	// ninefrontRelease pins 9front's release qcow2. Because 9front publishes
	// no checksums, imageGzSHA256 pins the SHA-256 of the gzipped image.
	ninefrontRelease = "11952"
	imageName        = "9front-" + ninefrontRelease + ".amd64.qcow2"
	imageURL         = "https://9front.org/iso/" + imageName + ".gz"
	imageGzSHA256    = "3c1b57c4b609525e76cb0abac48bc657f71187fd3506674dba4e49b42141729c"

	// sshUser and sshPass are the CI guest's login credentials.
	sshUser = "glenda"
	sshPass = "glenda123"

	// slirpHost is the host's address as seen from QEMU user networking.
	slirpHost = "10.0.2.2"

	// prompt is the shell prompt on the console.
	prompt = "term% "

	// kernelFile and plan9iniFile are written next to disk.qcow2 for QEMU to
	// boot directly.
	kernelFile   = "9pc64"
	plan9iniFile = "plan9.ini"

	// cisshdCmd is the rc command that runs cisshd.
	cisshdCmd = "/amd64/bin/cisshd '--password=" + sshPass + "'"
)

var spec = image.Spec{OS: "plan9", Distro: "9front", Arch: "amd64"}

type builder struct{}

// New returns the builder for the 9front (Plan 9 amd64) CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"9front", "plan9-9front"} }
func (builder) Desc() string      { return "9front (Plan 9 amd64) QEMU guest image" }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "9front-image")
	baseImage := filepath.Join(cacheDir, imageName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"patch"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:       baseImage,
				URL:        imageURL,
				SHA256:     imageGzSHA256,
				Decompress: ostopia.CompressGzip,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: kernelFile,
			InitrdFile: plan9iniFile,
		},
		UploadFiles: []string{"disk.qcow2", kernelFile, plan9iniFile},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, baseImage, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImage string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "9front-build.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	cisshdPath := filepath.Join(tmpDir, "cisshd")
	cicheckPath := filepath.Join(tmpDir, "cicheck")
	tc.Logf("building plan9/amd64 cisshd")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cisshd", cisshdPath, "plan9", "amd64", "-s -w"); err != nil {
		return fmt.Errorf("building cisshd: %w", err)
	}
	tc.Logf("building plan9/amd64 cicheck")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "github.com/tailscale/ostopia/guests/plan9/cicheck", cicheckPath, "plan9", "amd64", "-s -w"); err != nil {
		return fmt.Errorf("building cicheck: %w", err)
	}

	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")
	outDisk := filepath.Join(vd.Dir, "disk.qcow2")

	if err := qemubuild.CopyFile(baseImage, outDisk); err != nil {
		return fmt.Errorf("copying base image: %w", err)
	}

	if err := configure(ctx, tc, tmpDir, outDisk, cisshdPath, cicheckPath, ramMB, cpus); err != nil {
		return fmt.Errorf("configuring 9front: %w", err)
	}
	if err := verify(ctx, tc, tmpDir, outDisk, ramMB, cpus); err != nil {
		return fmt.Errorf("verifying 9front: %w", err)
	}

	if fi, err := os.Stat(outDisk); err == nil {
		tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

// configure boots the image, installs and sets up cisshd, copies out the
// kernel and plan9.ini next to outDisk, and halts the VM.
func configure(ctx context.Context, tc *buildy.TargetContext, tmpDir, outDisk, cisshdPath, cicheckPath, ramMB, cpus string) error {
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

	vm, sshPort, err := startVM(ctx, tc, tmpDir, "9front-build", outDisk, ramMB, cpus, nil)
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
		dst := "/amd64/bin/" + name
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
		cisshdCmd + " >>/sys/log/cisshd >[2=1] &",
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

	// Configure the bootloader to boot without prompting for root and user.
	if _, err := con.run("9fs 9fat"); err != nil {
		return err
	}
	for _, line := range []string{"nobootprompt=local!/dev/sdF0/fs", "user=" + sshUser} {
		if _, err := con.run("echo " + rcQuote(line) + " >>/n/9fat/plan9.ini"); err != nil {
			return err
		}
	}

	// Copy out the kernel and plan9.ini through a cisshd started here.
	if _, err := con.run("rm -f '/env/fn#sigexit'"); err != nil {
		return err
	}
	if _, err := con.run(cisshdCmd + " >/dev/null >[2=1] &"); err != nil {
		return err
	}
	sc, err := dialSSH(ctx, sshPort, vm.done)
	if err != nil {
		return err
	}
	if err := patchAndRebuildKernel(ctx, tc, sc, con, patchSrcDir, port); err != nil {
		sc.Close()
		return fmt.Errorf("patching and rebuilding 9pc64: %w", err)
	}
	dir := filepath.Dir(outDisk)
	if err := qemubuild.SSHFetch(sc, "/n/9fat/9pc64", filepath.Join(dir, kernelFile)); err != nil {
		sc.Close()
		return fmt.Errorf("fetching 9pc64: %w", err)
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

// verify boots the image the way CI does, with its kernel and plan9.ini loaded
// directly by QEMU, and runs cicheck over SSH.
func verify(ctx context.Context, tc *buildy.TargetContext, tmpDir, outDisk, ramMB, cpus string) error {
	dir := filepath.Dir(outDisk)
	vm, sshPort, err := startVM(ctx, tc, tmpDir, "9front-verify", outDisk, ramMB, cpus, []string{
		"-kernel", filepath.Join(dir, kernelFile),
		"-initrd", filepath.Join(dir, plan9iniFile),
	})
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
	out, err := sess.CombinedOutput("/amd64/bin/cicheck")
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
	if _, err := vm.con.waitFor(prompt, time.Minute); err != nil {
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
func startVM(ctx context.Context, tc *buildy.TargetContext, tmpDir, name, outDisk, ramMB, cpus string, extra []string) (*ninefrontVM, int, error) {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return nil, 0, err
	}
	sock := filepath.Join(tmpDir, name+".sock")
	tc.Logf("booting %s (SSH port %d)...", name, sshPort)
	args := []string{
		"-name", name,
		"-machine", qemu.Machine,
		"-cpu", qemu.CPU,
		"-smp", cpus,
		"-m", ramMB,
		// Lay out devices like ciguestlet does so the disk is /dev/sdF0 in both.
		"-nodefaults",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", outDisk),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-chardev", fmt.Sprintf("socket,id=ser0,path=%s,server=on,wait=on", sock),
		"-serial", "chardev:ser0",
		"-display", "none",
	}
	args = append(args, extra...)

	qvm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, "", tc.Output(), tc.Logf)
	if err != nil {
		return nil, 0, err
	}
	v := &ninefrontVM{vm: qvm, done: qvm.Done}
	for {
		c, err := net.Dial("unix", sock)
		if err == nil {
			v.con = newConsole(c, tc.Logf)
			return v, sshPort, nil
		}
		select {
		case err := <-v.done:
			return nil, 0, fmt.Errorf("QEMU exited before its console connected: %v", err)
		case <-ctx.Done():
			v.kill()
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
	c    net.Conn
	logf func(string, ...any)

	mu   sync.Mutex
	cond *sync.Cond
	buf  bytes.Buffer // output since the last send
	err  error        // read error, once set
}

func newConsole(c net.Conn, logf func(string, ...any)) *console {
	con := &console{c: c, logf: logf}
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
	_, err := con.waitFor(prompt, 2*time.Minute)
	return err
}

// run executes the rc command line cmd at the console shell and returns its
// output. It returns an error if the command exits with a non-empty status.
func (con *console) run(cmd string) (string, error) {
	const marker = "CIDONE"
	if err := con.send(cmd + "; echo " + marker + " $status"); err != nil {
		return "", err
	}
	out, err := con.waitFor(prompt, 5*time.Minute)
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
