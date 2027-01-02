// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/tailcatimg"
	"github.com/tailscale/tb/guestbd"
	"golang.org/x/crypto/ssh"
)

// OpenOCIImage opens refStr from an OCI registry, fetches its small boot files,
// and opens its verified lazy disk reader.
func OpenOCIImage(ctx context.Context, refStr string, opts Options, hooks *BootHooks) (image.Spec, *image.Image, *oci.LazyDisk, *oci.Image, error) {
	cli := opts.OCIClient
	if cli == nil {
		cli = &oci.Client{}
	}
	if hooks != nil && hooks.OnPhase != nil {
		hooks.OnPhase("opening OCI manifest " + refStr + "...")
	} else {
		fmt.Fprintf(opts.LogWriter, "==> Opening OCI image %s...\n", refStr)
	}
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
	if hooks != nil && hooks.OnSpec != nil {
		hooks.OnSpec(spec)
	}

	var onBootFileProgress func(name string, done, total int64)
	if hooks != nil && hooks.OnPhase != nil {
		onBootFileProgress = func(name string, done, total int64) {
			hooks.OnPhase(fmt.Sprintf("fetching %s (%.1f/%.1f MiB)...", name, float64(done)/(1<<20), float64(total)/(1<<20)))
		}
	}
	bootImg, err := oimg.FetchBootFilesProgress(ctx, opts.OCICacheDir, onBootFileProgress)
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("fetching OCI boot files for %s: %w", refStr, err)
	}
	if hooks != nil && hooks.OnPhase != nil {
		hooks.OnPhase("loading verified blockhashes and starting boot-extents prefetch...")
	}
	lazy, err := oimg.OpenLazyDisk(ctx, opts.OCICacheDir)
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("opening lazy OCI disk for %s: %w", refStr, err)
	}
	if hooks != nil && hooks.OnLazyDisk != nil {
		hooks.OnLazyDisk(lazy)
	}
	return spec, bootImg, lazy, oimg, nil
}

// OpenTailcatImage connects to a remote OStopia image served over tailcat,
// fetches its manifest and small boot files, and starts background boot-extents
// prefetching if available.
func OpenTailcatImage(ctx context.Context, refStr string, opts Options, hooks *BootHooks) (image.Spec, *image.Image, *tailcatimg.RemoteImage, error) {
	opts = opts.Normalized()
	if hooks != nil && hooks.OnPhase != nil {
		hooks.OnPhase("connecting to tailcat image server...")
	} else {
		fmt.Fprintf(opts.LogWriter, "==> Connecting to tailcat image server...\n")
	}
	var logf func(string, ...any)
	if opts.Verbose {
		logf = func(format string, args ...any) {
			fmt.Fprintf(opts.LogWriter, "[tailcat] "+format+"\n", args...)
		}
	}
	ri, err := tailcatimg.Open(ctx, refStr, tailcatimg.OpenOptions{
		CacheDir: opts.OCICacheDir,
		Logf:     logf,
	})
	if err != nil {
		return image.Spec{}, nil, nil, err
	}
	if hooks != nil {
		if hooks.OnSpec != nil {
			hooks.OnSpec(ri.Spec)
		}
		if hooks.OnTailcatImage != nil {
			hooks.OnTailcatImage(ri)
		}
	}
	return ri.Spec, ri.Image, ri, nil
}

// LazyDiskSource wraps lazy as a guestbd.BaseImageSource whose Close is a
// no-op so the caller owns lazy.Close and can inspect stats or flush caches.
func LazyDiskSource(lazy *oci.LazyDisk) guestbd.BaseImageSource {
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
	Spec          image.Spec
	Profile       Profile
	Backend       Backend
	BootToSSH     time.Duration
	SSHPort       int
	SSHClient     *ssh.Client
	DisplaySocket string                  // non-empty when thv --display yardparty deskipc server is active
	LazyDisk      *oci.LazyDisk           // non-nil when booted lazily from an OCI ref
	OCIImage      *oci.Image              // non-nil when booted lazily from an OCI ref
	RemoteImage   *tailcatimg.RemoteImage // non-nil when booted over tailcat

	closeFn func() error
}

// RunSSH executes cmd over the VM's SSH connection and returns combined output.
func (vm *RunningVM) RunSSH(cmd string) (string, error) {
	return RunSSHCmd(vm.SSHClient, cmd)
}

// Close gracefully powers off the guest, terminates the VMM, removes temporary
// files, and flushes/closes any lazy OCI disk cache.
func (vm *RunningVM) Close() error {
	if vm.closeFn != nil {
		return vm.closeFn()
	}
	return nil
}

// BootHooks receives live progress callbacks during [Boot] so callers (such as
// an inline terminal progress UI or web playground) can display download
// progress, live OCI block stats, and guest serial output without coupling
// vmboot to UI concerns.
type BootHooks struct {
	OnSpec      func(spec image.Spec)
	OnBackend   func(be Backend)
	OnPhase     func(status string)
	OnProgress  func(pct int)
	OnLazyDisk     func(d *oci.LazyDisk)
	OnTailcatImage func(ri *tailcatimg.RemoteImage)
	OnSerialLog    func(path string)
	OnVNCReady  func(vncAddr string)
}

// BootTarget identifies a local image directory, an OCI image ref, or a
// tailcat image ref to boot via [Boot].
type BootTarget struct {
	ImageDir   string     // local version directory containing manifest.json
	OCIRef     string     // OCI image reference, e.g. "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable"
	TailcatRef string     // tailcat image server address ("tc..." or "tailcat://tc...")
	Spec       image.Spec // optional spec override when booting a shared-image variant profile
	SSHPort    int        // optional fixed localhost port to forward to guest :22 (0 = auto)
	Hooks      *BootHooks // optional live progress hooks
}

// Boot launches a single VM from target on the selected backend (first entry in
// opts.Backends, or first supported auto-detected backend), waits for SSH
// readiness, and returns a live [*RunningVM]. Callers must call Close.
func Boot(ctx context.Context, target BootTarget, opts Options) (*RunningVM, error) {
	opts = opts.Normalized()

	var (
		spec    image.Spec
		img     *image.Image
		diskSrc guestbd.BaseImageSource
		lazy    *oci.LazyDisk
		oimg    *oci.Image
		remote  *tailcatimg.RemoteImage
		err     error
	)
	if target.TailcatRef != "" {
		spec, img, remote, err = OpenTailcatImage(ctx, target.TailcatRef, opts, target.Hooks)
		if err != nil {
			return nil, err
		}
		diskSrc = remote.Source()
	} else if target.OCIRef != "" {
		spec, img, lazy, oimg, err = OpenOCIImage(ctx, target.OCIRef, opts, target.Hooks)
		if err != nil {
			return nil, err
		}
		diskSrc = LazyDiskSource(lazy)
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
		if target.Hooks != nil && target.Hooks.OnSpec != nil {
			target.Hooks.OnSpec(spec)
		}
	}

	if target.Spec.Valid() {
		spec = target.Spec
	}
	if target.Hooks != nil && target.Hooks.OnSpec != nil {
		target.Hooks.OnSpec(spec)
	}

	cleanupLazy := func() {
		if lazy != nil {
			_ = lazy.Close()
		}
		if remote != nil {
			_ = remote.Close()
		}
	}

	prof, ok := ProfileFor(spec)
	if !ok {
		cleanupLazy()
		return nil, fmt.Errorf("no VM profile for image spec %q", spec.ID())
	}
	if opts.CPUs > 0 {
		prof.CPUs = opts.CPUs
	}
	if opts.RAMMB > 0 {
		prof.RAMMB = opts.RAMMB
	}

	be, err := PickBootBackend(spec, prof, diskSrc != nil, opts)
	if err != nil {
		cleanupLazy()
		return nil, err
	}
	if target.Hooks != nil && target.Hooks.OnBackend != nil {
		target.Hooks.OnBackend(be)
	}

	logf := func(format string, args ...any) {
		if opts.Verbose {
			fmt.Fprintf(opts.LogWriter, "[%s/%s] %s\n", spec.ID(), be, fmt.Sprintf(format, args...))
		}
	}
	if target.Hooks != nil && target.Hooks.OnPhase != nil {
		target.Hooks.OnPhase("waiting for SSH...")
	} else {
		fmt.Fprintf(opts.LogWriter, "==> Booting %s on %s...\n", spec.ID(), be)
	}

	bootCtx, cancelBoot := context.WithTimeout(ctx, opts.Timeout)
	defer cancelBoot()

	var rvm *RunningVM
	switch be {
	case BackendQEMU:
		rvm, err = bootQEMU(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, logf)
	case BackendTHVKVM:
		rvm, err = bootTHV(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, false, logf)
	case BackendTHVNitro:
		rvm, err = bootTHV(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, true, logf)
	case BackendMantsana:
		rvm, err = bootMantsana(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, logf)
	default:
		err = fmt.Errorf("boot does not support backend %q", be)
	}
	if err != nil {
		cleanupLazy()
		return nil, err
	}

	rvm.LazyDisk = lazy
	rvm.OCIImage = oimg
	rvm.RemoteImage = remote
	origClose := rvm.closeFn
	rvm.closeFn = func() error {
		err1 := origClose()
		var err2 error
		if lazy != nil {
			err2 = lazy.Close()
		}
		var err3 error
		if remote != nil {
			err3 = remote.Close()
		}
		if err1 != nil {
			return err1
		}
		if err2 != nil {
			return err2
		}
		return err3
	}
	return rvm, nil
}

// RunSSHCmd runs cmd over sc and returns combined stdout and stderr.
func RunSSHCmd(sc *ssh.Client, cmd string) (string, error) {
	sess, err := sc.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	out, err := sess.CombinedOutput(cmd)
	return string(out), err
}

// DialSSHReady polls dialFn until an SSH connection authenticates using prof,
// returning the connected client and elapsed duration since startTime.
func DialSSHReady(
	ctx context.Context,
	startTime time.Time,
	dialFn func(context.Context) (net.Conn, error),
	prof Profile,
	logf func(string, ...any),
) (*ssh.Client, time.Duration, error) {
	sshCfg := &ssh.ClientConfig{
		User:            prof.SSHUser,
		Auth:            prof.SSHAuthMethods(),
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         30 * time.Second,
	}
	var lastErr error
	for {
		if ctx.Err() != nil {
			return nil, 0, fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		}
		// Bound each dial attempt to 2s so guestnet's gVisor TCP stack does not
		// sit in a single long exponential SYN backoff (2s, 6s, 14s, 30s, 62s)
		// while the guest is still booting.
		dctx, cancelDial := context.WithTimeout(ctx, 2*time.Second)
		nc, err := dialFn(dctx)
		cancelDial()
		if err == nil {
			_ = nc.SetDeadline(time.Now().Add(30 * time.Second))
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
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// WaitForSerialReady polls serialLog until marker appears or ctx expires.
// When marker is empty, it returns immediately.
func WaitForSerialReady(ctx context.Context, start time.Time, serialLog, marker string) (time.Duration, error) {
	if marker == "" {
		return time.Since(start), nil
	}
	want := []byte(marker)
	for {
		if b, err := os.ReadFile(serialLog); err == nil && strings.Contains(string(b), string(want)) {
			return time.Since(start), nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("serial readiness marker %q not seen before timeout", marker)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// GracefulPoweroff sends poweroffCmd over sc with a short timeout so abrupt
// guest poweroff does not block shutdown.
func GracefulPoweroff(sc *ssh.Client, poweroffCmd string) {
	if sc == nil || poweroffCmd == "" {
		return
	}
	poDone := make(chan struct{})
	go func() {
		defer close(poDone)
		_, _ = RunSSHCmd(sc, poweroffCmd)
	}()
	select {
	case <-poDone:
	case <-time.After(2 * time.Second):
	}
}

// ShortSocketTempDir creates a temporary directory with a short path so Unix
// domain sockets (such as hd0-nbd.sock) stay well below macOS's 104-byte
// sun_path limit even when TMPDIR is under /var/folders/...
func ShortSocketTempDir(prefix string) (string, error) {
	if len(os.TempDir()) > 40 {
		if st, err := os.Stat("/tmp"); err == nil && st.IsDir() {
			return os.MkdirTemp("/tmp", prefix+"*")
		}
	}
	return os.MkdirTemp("", prefix+"*")
}

// StartGuestBDUnix starts an in-process guestbd NBD server on sockPath backed
// by src and returns a cleanup function that stops it.
func StartGuestBDUnix(sockPath string, src guestbd.BaseImageSource) (cleanup func(), err error) {
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listening NBD unix socket: %w", err)
	}
	srv := guestbd.NewServer(src, guestbd.WithSharedSnapshot())
	go func() { _ = srv.Serve(ln) }()
	return func() {
		srv.Close()
		ln.Close()
	}, nil
}

// StartGuestBDTCP starts an in-process guestbd NBD server on an ephemeral
// loopback TCP port backed by src (with a shared writable snapshot) and returns
// its "127.0.0.1:<port>" address and cleanup function.
func StartGuestBDTCP(src guestbd.BaseImageSource) (addr string, cleanup func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("listening NBD TCP socket: %w", err)
	}
	srv := guestbd.NewServer(src, guestbd.WithSharedSnapshot())
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() {
		srv.Close()
		ln.Close()
	}, nil
}

// FormatQEMUEarlyExit formats a QEMU exit error with actionable host hints.
func FormatQEMUEarlyExit(qerr error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return fmt.Errorf("QEMU exited early: %v", qerr)
	}
	hint := ""
	switch {
	case strings.Contains(msg, "unsupported machine type") || strings.Contains(msg, "Property") && strings.Contains(msg, "not found"):
		hint = "\nHint: your QEMU installation may be too old (on macOS, try: brew upgrade qemu)"
	case strings.Contains(msg, "x-aix-vscsi-id") || strings.Contains(msg, "aix-compat"):
		hint = "\nHint: AIX 7.3 requires OStopia's patched qemu-system-ppc64 (built via vmm/qemu/Dockerfile.qemu)"
	case strings.Contains(msg, "Could not access KVM"):
		hint = "\nHint: /dev/kvm is not accessible; check permissions or add your user to the kvm group"
	}
	return fmt.Errorf("QEMU exited early (%v): %s%s", qerr, msg, hint)
}
