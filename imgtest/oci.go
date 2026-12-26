// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/ostopia/guests/aix"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
	"golang.org/x/crypto/ssh"
)

// RunOCI opens an OCI VM image reference (for example,
// "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable"), fetches only the small
// boot files and verified blockhashes index (plus streaming boot-extents.tar.zst
// in the background), and runs smoke tests across every backend in
// opts.Backends (or auto-detected backends) via in-process guestbd NBD.
func RunOCI(ctx context.Context, refStr string, opts Options) ([]Result, error) {
	opts = opts.normalized()
	spec, img, lazy, oimg, err := openOCIImage(ctx, refStr, opts)
	if err != nil {
		return nil, err
	}
	defer lazy.Close()

	prof, ok := ProfileFor(spec)
	if !ok {
		return nil, fmt.Errorf("no test profile for image spec %q", spec.ID())
	}

	backends := opts.Backends
	if len(backends) == 0 {
		backends = DetectBackends(opts)
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("no VMM backends detected on this host; pass --backends explicitly")
	}

	diskSrc := lazyDiskSource(lazy)
	results := make([]Result, 0, len(backends))
	for _, be := range backends {
		beforeFetches := lazy.PhysicalReader().RangeFetches.Load()
		beforeHits := lazy.PhysicalReader().CacheHits.Load()

		res := runOneBackend(ctx, spec, img, oimg.Ref.String(), diskSrc, prof, be, opts)

		fetches := lazy.PhysicalReader().RangeFetches.Load() - beforeFetches
		hits := lazy.PhysicalReader().CacheHits.Load() - beforeHits
		if res.Status == StatusPass {
			fmt.Fprintf(opts.LogWriter, "    oci lazy disk: %d range fetches, %d cache hits (block=%d KiB, boot_extents=%v)\n",
				fetches, hits, oimg.BlockSize>>10, oimg.BootExtents != nil)
		}
		results = append(results, res)
	}
	return results, nil
}

func openOCIImage(ctx context.Context, refStr string, opts Options) (image.Spec, *image.Image, *oci.LazyDisk, *oci.Image, error) {
	cli := opts.OCIClient
	if cli == nil {
		cli = &oci.Client{}
	}
	fmt.Fprintf(opts.LogWriter, "==> Opening OCI image %s...\n", refStr)
	oimg, err := cli.Open(ctx, refStr, oci.OpenOptions{Arch: opts.OCIArch})
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("opening OCI ref %q: %w", refStr, err)
	}
	spec := oimg.Manifest.Spec()
	if spec.ID() == "" && oimg.Manifest.ID != "" {
		if parsed, err := image.ParseSpec(oimg.Manifest.ID); err == nil {
			spec = parsed
		}
	}

	bootImg, err := oimg.FetchBootFiles(ctx, opts.OCICacheDir)
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("fetching OCI boot files for %s: %w", refStr, err)
	}
	lazy, err := oimg.OpenLazyDisk(ctx, opts.OCICacheDir)
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("opening lazy OCI disk for %s: %w", refStr, err)
	}
	return spec, bootImg, lazy, oimg, nil
}

// lazyDiskSource wraps lazy as a guestbd.BaseImageSource whose Close is a
// no-op so caller owns lazy.Close() and can inspect stats / flush the bitset.
func lazyDiskSource(lazy *oci.LazyDisk) guestbd.BaseImageSource {
	return func() (guestbd.BaseImage, error) {
		return &lazyBaseImage{LazyDisk: lazy}, nil
	}
}

type lazyBaseImage struct {
	*oci.LazyDisk
}

func (*lazyBaseImage) Close() error      { return nil }
func (*lazyBaseImage) BaseImageKey() any { return nil }

// RunningVM is a booted VM ready for SSH commands, interactive shells, or
// external TCP connections on 127.0.0.1:SSHPort.
type RunningVM struct {
	Spec      image.Spec
	Profile   Profile
	Backend   Backend
	BootToSSH time.Duration
	SSHPort   int
	SSHClient *ssh.Client
	LazyDisk  *oci.LazyDisk // non-nil when booted lazily from an OCI ref
	OCIImage  *oci.Image    // non-nil when booted lazily from an OCI ref

	closeFn func() error
}

// RunSSH executes cmd over the VM's SSH connection and returns combined output.
func (vm *RunningVM) RunSSH(cmd string) (string, error) {
	return runSSHCmd(vm.SSHClient, cmd)
}

// Close gracefully powers off the guest, terminates the VMM, removes temporary
// files, and flushes/closes any lazy OCI disk cache.
func (vm *RunningVM) Close() error {
	if vm.closeFn != nil {
		return vm.closeFn()
	}
	return nil
}

// BootTarget identifies either a local image directory or an OCI image ref to
// boot via [Boot].
type BootTarget struct {
	ImageDir string // local version directory containing manifest.json
	OCIRef   string // OCI image reference, e.g. "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable"
	SSHPort  int    // optional fixed localhost port to forward to guest :22 (0 = auto)
}

// Boot launches a single VM from target on the selected backend (first entry in
// opts.Backends, or first supported auto-detected backend), waits for SSH
// readiness, and returns a live [*RunningVM]. Callers must call Close.
func Boot(ctx context.Context, target BootTarget, opts Options) (*RunningVM, error) {
	opts = opts.normalized()

	var (
		spec    image.Spec
		img     *image.Image
		diskSrc guestbd.BaseImageSource
		lazy    *oci.LazyDisk
		oimg    *oci.Image
		err     error
	)
	if target.OCIRef != "" {
		spec, img, lazy, oimg, err = openOCIImage(ctx, target.OCIRef, opts)
		if err != nil {
			return nil, err
		}
		diskSrc = lazyDiskSource(lazy)
	} else {
		img, err = image.LoadDir(target.ImageDir)
		if err != nil {
			return nil, fmt.Errorf("loading image dir %s: %w", target.ImageDir, err)
		}
		spec = img.Manifest.Spec()
		if spec.ID() == "" && img.Manifest.ID != "" {
			if parsed, err := image.ParseSpec(img.Manifest.ID); err == nil {
				spec = parsed
			}
		}
	}

	cleanupLazy := func() {
		if lazy != nil {
			_ = lazy.Close()
		}
	}

	prof, ok := ProfileFor(spec)
	if !ok {
		cleanupLazy()
		return nil, fmt.Errorf("no test profile for image spec %q", spec.ID())
	}

	be, err := pickBootBackend(spec, prof, diskSrc != nil, opts)
	if err != nil {
		cleanupLazy()
		return nil, err
	}

	logf := func(format string, args ...any) {
		if opts.Verbose {
			fmt.Fprintf(opts.LogWriter, "[%s/%s] %s\n", spec.ID(), be, fmt.Sprintf(format, args...))
		}
	}
	fmt.Fprintf(opts.LogWriter, "==> Booting %s on %s...\n", spec.ID(), be)

	bootCtx, cancelBoot := context.WithTimeout(ctx, opts.Timeout)
	defer cancelBoot()

	var rvm *RunningVM
	switch be {
	case BackendQEMU:
		rvm, err = bootQEMU(bootCtx, spec, img, diskSrc, target.SSHPort, prof, opts, logf)
	case BackendTHVKVM:
		rvm, err = bootTHV(bootCtx, spec, img, diskSrc, target.SSHPort, prof, opts, false, logf)
	case BackendTHVNitro:
		rvm, err = bootTHV(bootCtx, spec, img, diskSrc, target.SSHPort, prof, opts, true, logf)
	default:
		err = fmt.Errorf("boot does not support backend %q", be)
	}
	if err != nil {
		cleanupLazy()
		return nil, err
	}

	rvm.LazyDisk = lazy
	rvm.OCIImage = oimg
	origClose := rvm.closeFn
	rvm.closeFn = func() error {
		err1 := origClose()
		var err2 error
		if lazy != nil {
			err2 = lazy.Close()
		}
		if err1 != nil {
			return err1
		}
		return err2
	}
	return rvm, nil
}

func pickBootBackend(spec image.Spec, prof Profile, isOCI bool, opts Options) (Backend, error) {
	candidates := opts.Backends
	if len(candidates) == 0 {
		candidates = DetectBackends(opts)
	}
	for _, be := range candidates {
		if isOCI && be == BackendFirecracker {
			continue
		}
		if !prof.SupportsBackend(be) {
			continue
		}
		if reason := hostPrereqSkip(spec, be, opts); reason != "" {
			if len(opts.Backends) == 1 {
				return "", fmt.Errorf("backend %s unavailable: %s", be, reason)
			}
			continue
		}
		return be, nil
	}
	return "", fmt.Errorf("no usable backend for %s (requested=%v)", spec.ID(), opts.Backends)
}

func bootQEMU(
	bootCtx context.Context,
	spec image.Spec,
	img *image.Image,
	diskSrc guestbd.BaseImageSource,
	wantSSHPort int,
	prof Profile,
	opts Options,
	logf func(string, ...any),
) (*RunningVM, error) {
	tmpDir, err := os.MkdirTemp("", "ostopia-boot-qemu-*")
	if err != nil {
		return nil, err
	}

	var cleanups []func()
	runCleanups := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
		_ = os.RemoveAll(tmpDir)
	}

	var (
		diskDriveArg string
		ideDriveArg  string
		overlay      string
	)
	if diskSrc != nil {
		nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
		cleanupBD, err := startGuestBDUnix(nbdSock, diskSrc)
		if err != nil {
			runCleanups()
			return nil, err
		}
		cleanups = append(cleanups, cleanupBD)
		diskDriveArg = fmt.Sprintf("driver=nbd,server.type=unix,server.path=%s,if=none,id=hd0,cache=writeback", nbdSock)
		ideDriveArg = fmt.Sprintf("driver=nbd,server.type=unix,server.path=%s,if=ide,cache=writeback", nbdSock)
	} else {
		overlay = filepath.Join(tmpDir, "overlay.qcow2")
		qemuImg := qemu.ResolveBin("qemu-img")
		if out, err := exec.CommandContext(bootCtx, qemuImg, "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", img.Disk, overlay).CombinedOutput(); err != nil {
			runCleanups()
			return nil, fmt.Errorf("creating COW overlay: %w (%s)", err, string(out))
		}
		diskDriveArg = fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", overlay)
		ideDriveArg = fmt.Sprintf("file=%s,format=qcow2,if=ide,cache=writeback", overlay)
	}

	sshPort := wantSSHPort
	if sshPort <= 0 {
		sshPort, err = qemubuild.FreeTCPPort()
		if err != nil {
			runCleanups()
			return nil, err
		}
	}
	serialLog := filepath.Join(tmpDir, "serial.log")

	bin, _, _ := qemu.DefaultsForArch(spec.Arch)
	if opts.QEMUBin != "" && (spec.Arch == "amd64" || spec.Arch == "386") {
		bin = opts.QEMUBin
	}

	args := buildQEMUArgs(spec, img, prof, overlay, diskDriveArg, ideDriveArg, sshPort, serialLog)
	logf("running: %s %s", bin, strings.Join(args, " "))

	start := time.Now()
	var qemuOut bytes.Buffer
	vm, err := qemubuild.StartRawVM(context.Background(), bin, args, serialLog, &qemuOut, logf)
	if err != nil {
		runCleanups()
		return nil, err
	}

	exited := make(chan error, 1)
	dialCtx, cancelDial := context.WithCancel(bootCtx)
	defer cancelDial()
	go func() {
		exited <- <-vm.Done
		cancelDial()
	}()

	addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	sc, bootDur, err := dialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, "tcp", addr)
	}, prof, logf)
	if err != nil {
		select {
		case qerr := <-exited:
			if msg := strings.TrimSpace(qemuOut.String()); msg != "" {
				err = fmt.Errorf("QEMU exited early (%v): %s", qerr, msg)
			} else {
				err = fmt.Errorf("QEMU exited early: %v", qerr)
			}
		default:
			vm.Kill()
			<-exited
		}
		runCleanups()
		return nil, err
	}

	return &RunningVM{
		Spec:      spec,
		Profile:   prof,
		Backend:   BackendQEMU,
		BootToSSH: bootDur,
		SSHPort:   sshPort,
		SSHClient: sc,
		closeFn: func() error {
			gracefulPoweroff(sc, prof.PoweroffCmd)
			_ = sc.Close()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				vm.Kill()
				<-exited
			}
			runCleanups()
			return nil
		},
	}, nil
}

func bootTHV(
	bootCtx context.Context,
	spec image.Spec,
	img *image.Image,
	diskSrc guestbd.BaseImageSource,
	wantSSHPort int,
	prof Profile,
	opts Options,
	nitro bool,
	logf func(string, ...any),
) (*RunningVM, error) {
	tmpDir, err := os.MkdirTemp("", "ostopia-boot-thv-*")
	if err != nil {
		return nil, err
	}

	var cleanups []func()
	runCleanups := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
		_ = os.RemoveAll(tmpDir)
	}

	if diskSrc == nil {
		diskSrc = guestbd.FileSource(img.Disk)
	}
	nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
	cleanupBD, err := startGuestBDUnix(nbdSock, diskSrc)
	if err != nil {
		runCleanups()
		return nil, err
	}
	cleanups = append(cleanups, cleanupBD)

	tapName, cleanupTAP, err := createEphemeralTAP(bootCtx)
	if err != nil {
		runCleanups()
		return nil, fmt.Errorf("creating TAP for guestnet: %w", err)
	}
	cleanups = append(cleanups, cleanupTAP)

	if os.Getenv(guestnet.BestEffortIsolationEnv) == "" {
		_ = os.Setenv(guestnet.BestEffortIsolationEnv, "true")
	}
	tapLink, err := guestnet.NewTAPLink(tapName)
	if err != nil {
		runCleanups()
		return nil, fmt.Errorf("opening guestnet TAPLink on %s: %w", tapName, err)
	}
	gn, err := guestnet.New(guestnet.Config{
		Link: tapLink,
		Logf: func(format string, args ...any) {
			logf("guestnet: "+format, args...)
		},
	})
	if err != nil {
		tapLink.Close()
		runCleanups()
		return nil, fmt.Errorf("starting guestnet: %w", err)
	}
	cleanups = append(cleanups, func() { _ = gn.Close() })

	serialLog := filepath.Join(tmpDir, "serial.log")
	bootMode := prof.THVKVMBoot
	if nitro {
		bootMode = prof.THVNitro
	}
	args := buildTHVArgs(spec, img, prof, opts, nitro, bootMode, nbdSock, tapName, serialLog)
	if args == nil {
		runCleanups()
		return nil, fmt.Errorf("missing required firmware or kernel for %s (%s)", spec.ID(), bootMode)
	}
	logf("running: %s %s", opts.THVBin, strings.Join(args, " "))

	cmd := exec.Command(opts.THVBin, args...)
	vmmLogPath := filepath.Join(tmpDir, "thv.log")
	if f, err := os.Create(vmmLogPath); err == nil {
		cmd.Stdout = f
		cmd.Stderr = f
		cleanups = append(cleanups, func() { _ = f.Close() })
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		runCleanups()
		return nil, fmt.Errorf("starting thv: %w", err)
	}
	exited := make(chan error, 1)
	dialCtx, cancelDial := context.WithCancel(bootCtx)
	defer cancelDial()
	go func() {
		exited <- cmd.Wait()
		cancelDial()
	}()

	sc, bootDur, err := dialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
		return gn.DialGuest(dctx, 22)
	}, prof, logf)
	if err != nil {
		_ = cmd.Process.Kill()
		<-exited
		runCleanups()
		return nil, err
	}

	// Expose a localhost TCP forwarder to guest :22 so standard ssh/scp/mote
	// work on thv-kvm and thv-nitro identically to QEMU.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", wantSSHPort))
	if err != nil {
		_ = sc.Close()
		_ = cmd.Process.Kill()
		<-exited
		runCleanups()
		return nil, fmt.Errorf("listening local SSH forwarder: %w", err)
	}
	sshPort := ln.Addr().(*net.TCPAddr).Port
	cleanups = append(cleanups, func() { _ = ln.Close() })
	go serveTCPForward(ln, func(dctx context.Context) (net.Conn, error) {
		return gn.DialGuest(dctx, 22)
	})

	be := BackendTHVKVM
	if nitro {
		be = BackendTHVNitro
	}
	return &RunningVM{
		Spec:      spec,
		Profile:   prof,
		Backend:   be,
		BootToSSH: bootDur,
		SSHPort:   sshPort,
		SSHClient: sc,
		closeFn: func() error {
			gracefulPoweroff(sc, prof.PoweroffCmd)
			_ = sc.Close()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-exited
			}
			runCleanups()
			return nil
		},
	}, nil
}

func buildQEMUArgs(
	spec image.Spec,
	img *image.Image,
	prof Profile,
	overlay, diskDriveArg, ideDriveArg string,
	sshPort int,
	serialLog string,
) []string {
	if spec.OS == "aix" && spec.Arch == "ppc64" {
		if overlay != "" {
			return aix.QEMUArgs("ostopia-"+spec.ID(), overlay, qemu.AIX73VSCSIID, prof.RAMMB, prof.CPUs, sshPort, "file:"+serialLog)
		}
		args := aix.QEMUArgs("ostopia-"+spec.ID(), img.Disk, qemu.AIX73VSCSIID, prof.RAMMB, prof.CPUs, sshPort, "file:"+serialLog)
		for i := range args {
			if i > 0 && args[i-1] == "-drive" && strings.Contains(args[i], "id=hd0") {
				args[i] = diskDriveArg
			}
		}
		return args
	}

	_, machine, cpu := qemu.DefaultsForArch(spec.Arch)
	args := []string{
		"-name", "ostopia-" + spec.ID(),
		"-machine", machine,
		"-cpu", cpu,
		"-smp", strconv.Itoa(prof.CPUs),
		"-m", strconv.Itoa(prof.RAMMB),
		"-nodefaults",
	}

	switch prof.DiskBus {
	case DiskIDE:
		args = append(args, "-drive", ideDriveArg)
	case DiskVirtioSCSI:
		args = append(args,
			"-device", "virtio-scsi-pci,id=scsi0",
			"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
			"-drive", diskDriveArg,
		)
	case DiskVirtioCCW:
		args = append(args,
			"-drive", diskDriveArg,
			"-device", "virtio-blk-ccw,drive=hd0",
		)
	default:
		args = append(args,
			"-drive", diskDriveArg,
			"-device", "virtio-blk-pci,drive=hd0",
		)
	}

	switch prof.NICModel {
	case NICE1000:
		args = append(args,
			"-device", "e1000,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		)
	case NICVirtioCCW:
		args = append(args,
			"-device", "virtio-net-ccw,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		)
	default:
		args = append(args,
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		)
	}

	if (prof.QEMUBoot == BootDirectKernel || prof.QEMUBoot == BootMultiboot1) && img.Kernel != "" {
		args = append(args, "-kernel", img.Kernel)
		if img.Initrd != "" {
			args = append(args, "-initrd", img.Initrd)
		}
		if prof.KernelArgs != "" {
			args = append(args, "-append", prof.KernelArgs)
		}
	}

	if spec.Arch == "s390x" {
		args = append(args,
			"-device", "sclpconsole,chardev=con0",
			"-chardev", "file,id=con0,path="+serialLog,
		)
	} else {
		args = append(args, "-serial", "file:"+serialLog)
	}
	args = append(args, "-display", "none")
	return args
}

func dialSSHReady(
	ctx context.Context,
	startTime time.Time,
	dialFn func(context.Context) (net.Conn, error),
	prof Profile,
	logf func(string, ...any),
) (*ssh.Client, time.Duration, error) {
	sshCfg := &ssh.ClientConfig{
		User:            prof.SSHUser,
		Auth:            []ssh.AuthMethod{ssh.Password(prof.SSHPassword)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         4 * time.Second,
	}
	var lastErr error
	for {
		if ctx.Err() != nil {
			return nil, 0, fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		}
		nc, err := dialFn(ctx)
		if err == nil {
			_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
			c, chans, reqs, serr := ssh.NewClientConn(nc, "guest:22", sshCfg)
			if serr == nil {
				_ = nc.SetDeadline(time.Time{})
				sc := ssh.NewClient(c, chans, reqs)
				dur := time.Since(startTime)
				logf("SSH connected in %v", dur.Round(10*time.Millisecond))
				return sc, dur, nil
			}
			nc.Close()
			lastErr = serr
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, 0, fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func gracefulPoweroff(sc *ssh.Client, poweroffCmd string) {
	if sc == nil || poweroffCmd == "" {
		return
	}
	poDone := make(chan struct{})
	go func() {
		defer close(poDone)
		_, _ = runSSHCmd(sc, poweroffCmd)
	}()
	select {
	case <-poDone:
	case <-time.After(2 * time.Second):
	}
}

func serveTCPForward(ln net.Listener, dial func(context.Context) (net.Conn, error)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(src net.Conn) {
			defer src.Close()
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			dst, err := dial(dctx)
			cancel()
			if err != nil {
				return
			}
			defer dst.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(dst, src); done <- struct{}{} }()
			go func() { _, _ = io.Copy(src, dst); done <- struct{}{} }()
			<-done
		}(c)
	}
}
