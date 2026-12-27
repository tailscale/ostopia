// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package imgtest boots built OStopia VM images across multiple VMM backends
// (QEMU, Firecracker, thv KVM, and thv Nitro Sandbox), waits for SSH readiness,
// runs per-OS smoke checks, and records boot-to-SSH latency.
package imgtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/guestbd"
	"golang.org/x/crypto/ssh"
)

// Backend identifies a VMM execution backend for testing an image.
type Backend string

const (
	BackendQEMU        Backend = "qemu"
	BackendFirecracker Backend = "firecracker"
	BackendTHVKVM      Backend = "thv-kvm"
	BackendTHVNitro    Backend = "thv-nitro"
	BackendMantsana    Backend = "mantsana"
)

// AllBackends lists every supported test backend in display order.
var AllBackends = []Backend{
	BackendQEMU,
	BackendFirecracker,
	BackendTHVKVM,
	BackendTHVNitro,
	BackendMantsana,
}

// ParseBackend validates s as a known Backend.
func ParseBackend(s string) (Backend, error) {
	b := Backend(strings.TrimSpace(s))
	switch b {
	case BackendQEMU, BackendFirecracker, BackendTHVKVM, BackendTHVNitro, BackendMantsana:
		return b, nil
	default:
		return "", fmt.Errorf("unknown backend %q (want qemu, firecracker, thv-kvm, thv-nitro, or mantsana)", s)
	}
}

// Options configures a test run across one or more backends.
type Options struct {
	// Backends lists the VMM backends to test. If empty, auto-detects available
	// backends on the current host.
	Backends []Backend

	// Timeout bounds each individual backend boot + smoke-test run.
	// Defaults to 3 minutes.
	Timeout time.Duration

	// Binary paths (auto-detected when empty).
	QEMUBin        string
	FirecrackerBin string
	THVBin         string

	// FirmwareDir holds VMM firmware blobs (CLOUDHV.fd, bios-256k.bin,
	// NitroBoot.efi, plan9boot.efi, vgabios-stdvga.bin). Auto-searched in
	// common locations when empty.
	FirmwareDir string

	// ExtraCmds are additional shell commands run over SSH after the OS
	// profile's default SmokeCmds (useful for ad-hoc manual checks).
	ExtraCmds []string

	// RecordBootExtents, when true, serves the guest disk through an in-process
	// guestbd NBD server, records every 4 KiB page read during boot, writes
	// boot-extents.tar.zst next to disk.qcow2, and updates manifest.json.
	RecordBootExtents bool

	// OCICacheDir is the local cache directory for verified lazy OCI disk
	// blocks, blockhashes, and small boot files (defaults to
	// ~/.cache/ostopia-oci).
	OCICacheDir string

	// OCIArch optionally selects a specific architecture when opening a
	// multi-arch OCI Image Index.
	OCIArch string

	// OCIClient overrides the default [oci.Client] used for OCI refs.
	OCIClient *oci.Client

	// GUI, when true, attaches display and input devices and passes the SMBIOS
	// Type 11 systemd credential (io.systemd.credential:ostopia.gui=1) so
	// desktop guest images start graphical.target on demand.
	GUI bool

	// VNC optionally exposes a QEMU VNC display (for example "127.0.0.1:0") and
	// implies GUI.
	VNC string

	// DisplaySocket optionally sets the Unix socket path for thv's yardparty
	// deskipc display and input server (--display=socket=<path>,...) and
	// implies GUI. When GUI is true on thv-kvm and DisplaySocket is empty,
	// imgtest creates a temporary socket and exposes it on [RunningVM.DisplaySocket].
	DisplaySocket string

	// DisplayWidth and DisplayHeight optionally set the initial display
	// dimensions in pixels for thv --display (default 1280x800).
	DisplayWidth  int
	DisplayHeight int

	// Verbose streams detailed VMM and SSH check output to LogWriter.
	Verbose bool

	// LogWriter receives progress logs (defaults to os.Stderr).
	LogWriter io.Writer
}

func (o Options) normalized() Options {
	if o.Timeout <= 0 {
		o.Timeout = 3 * time.Minute
	}
	if o.LogWriter == nil {
		o.LogWriter = os.Stderr
	}
	if o.THVBin == "" {
		home := userHome()
		o.THVBin = findBin("thv",
			filepath.Join(home, "thv-bin", "thv"),
			filepath.Join(home, "src", "thv", "target", "release", "thv"),
		)
	}
	if o.FirecrackerBin == "" {
		o.FirecrackerBin = findBin("firecracker", "/usr/local/bin/firecracker")
	}
	if o.QEMUBin == "" {
		o.QEMUBin = qemu.ResolveBin("qemu-system-x86_64")
	}
	if o.OCICacheDir == "" {
		o.OCICacheDir = filepath.Join(userHome(), ".cache", "ostopia-oci")
	}
	return o
}

// DetectBackends returns the backends that appear usable on the current host.
func DetectBackends(opts Options) []Backend {
	opts = opts.normalized()
	var out []Backend
	if _, err := exec.LookPath(opts.QEMUBin); err == nil {
		out = append(out, BackendQEMU)
	} else if _, err := exec.LookPath(qemu.ResolveBin(qemu.ARM64Binary)); err == nil {
		out = append(out, BackendQEMU)
	}
	hasKVM := fileExists("/dev/kvm")
	hasNitro := fileExists("/dev/nitro_enclaves")
	if hasKVM && opts.FirecrackerBin != "" {
		if _, err := exec.LookPath(opts.FirecrackerBin); err == nil {
			out = append(out, BackendFirecracker)
		}
	}
	if opts.THVBin != "" {
		if _, err := exec.LookPath(opts.THVBin); err == nil {
			if hasKVM {
				out = append(out, BackendTHVKVM)
			}
			if hasNitro {
				out = append(out, BackendTHVNitro)
			}
		}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		out = append(out, BackendMantsana)
	}
	return out
}

// Status is the outcome of a single (image, backend) test run.
type Status string

const (
	StatusPass Status = "PASS"
	StatusFail Status = "FAIL"
	StatusSkip Status = "SKIP"
)

// Result holds the outcome and timing of testing one image on one backend.
type Result struct {
	ImageID         string        `json:"image_id"`
	Spec            image.Spec    `json:"spec"`
	ImageDir        string        `json:"image_dir"`
	Backend         Backend       `json:"backend"`
	Status          Status        `json:"status"`
	BootToSSH       time.Duration `json:"boot_to_ssh_ns,omitzero"`
	BootSec         float64       `json:"boot_to_ssh_sec,omitzero"`
	Total           time.Duration `json:"total_ns,omitzero"`
	Uname           string        `json:"uname,omitzero"`
	BootExtentsPath string        `json:"boot_extents_path,omitzero"`
	Note            string        `json:"note,omitzero"`
	Error           string        `json:"error,omitzero"`
	SerialTail      string        `json:"serial_tail,omitzero"`
}

// RunImage tests the built image in imgDir across every backend in opts.Backends
// (or auto-detected backends if empty).
func RunImage(ctx context.Context, imgDir string, opts Options) ([]Result, error) {
	opts = opts.normalized()
	img, err := image.LoadDir(imgDir)
	if err != nil {
		return nil, fmt.Errorf("loading image dir %s: %w", imgDir, err)
	}
	spec := img.Manifest.Spec()
	if spec.ID() == "" && img.Manifest.ID != "" {
		if parsed, err := image.ParseSpec(img.Manifest.ID); err == nil {
			spec = parsed
		}
	}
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

	results := make([]Result, 0, len(backends))
	for _, be := range backends {
		res := runOneBackend(ctx, spec, img, imgDir, nil, prof, be, opts)
		results = append(results, res)
	}
	return results, nil
}

func runOneBackend(ctx context.Context, spec image.Spec, img *image.Image, imgDir string, diskSrc guestbd.BaseImageSource, prof Profile, be Backend, opts Options) Result {
	res := Result{
		ImageID:  spec.ID(),
		Spec:     spec,
		ImageDir: imgDir,
		Backend:  be,
	}

	if !prof.SupportsBackend(be) {
		res.Status = StatusSkip
		res.Note = "unsupported for this OS/arch"
		return res
	}
	if diskSrc != nil && be == BackendFirecracker {
		res.Status = StatusSkip
		res.Note = "firecracker does not support lazy NBD OCI boot"
		return res
	}
	if skipReason := hostPrereqSkip(spec, be, opts); skipReason != "" {
		res.Status = StatusSkip
		res.Note = skipReason
		return res
	}

	logf := func(format string, args ...any) {
		if opts.Verbose {
			fmt.Fprintf(opts.LogWriter, "[%s/%s] %s\n", spec.ID(), be, fmt.Sprintf(format, args...))
		}
	}
	fmt.Fprintf(opts.LogWriter, "==> Testing %s on %s...\n", spec.ID(), be)

	if len(opts.ExtraCmds) > 0 {
		prof.SmokeCmds = append(append([]string(nil), prof.SmokeCmds...), opts.ExtraCmds...)
	}

	runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	t0 := time.Now()
	var err error
	switch be {
	case BackendQEMU:
		err = runQEMU(runCtx, img, imgDir, diskSrc, prof, opts, &res, logf)
	case BackendFirecracker:
		err = runFirecracker(runCtx, img, prof, opts, &res, logf)
	case BackendTHVKVM:
		err = runTHV(runCtx, img, imgDir, diskSrc, prof, opts, false, &res, logf)
	case BackendTHVNitro:
		err = runTHV(runCtx, img, imgDir, diskSrc, prof, opts, true, &res, logf)
	case BackendMantsana:
		err = runMantsana(runCtx, img, imgDir, diskSrc, prof, opts, &res, logf)
	default:
		err = fmt.Errorf("unknown backend %q", be)
	}
	res.Total = time.Since(t0)
	if res.BootToSSH > 0 {
		res.BootSec = res.BootToSSH.Seconds()
	}

	if err != nil {
		res.Status = StatusFail
		res.Error = err.Error()
		fmt.Fprintf(opts.LogWriter, "FAIL %s [%s] (%v): %v\n", spec.ID(), be, res.Total.Round(100*time.Millisecond), err)
	} else {
		res.Status = StatusPass
		fmt.Fprintf(opts.LogWriter, "PASS %s [%s] ssh=%v total=%v (%s)\n",
			spec.ID(), be, res.BootToSSH.Round(10*time.Millisecond), res.Total.Round(100*time.Millisecond), res.Uname)
	}
	return res
}

func hostPrereqSkip(spec image.Spec, be Backend, opts Options) string {
	switch be {
	case BackendTHVKVM:
		if spec.Arch != runtime.GOARCH && !(spec.Arch == "386" && runtime.GOARCH == "amd64") {
			return fmt.Sprintf("host arch %s cannot KVM-run %s", runtime.GOARCH, spec.Arch)
		}
		if !fileExists("/dev/kvm") {
			return "/dev/kvm not available"
		}
		if opts.THVBin == "" {
			return "thv binary not found"
		}
	case BackendTHVNitro:
		if spec.Arch != runtime.GOARCH && !(spec.Arch == "386" && runtime.GOARCH == "amd64") {
			return fmt.Sprintf("host arch %s cannot Nitro-run %s", runtime.GOARCH, spec.Arch)
		}
		if !fileExists("/dev/nitro_enclaves") {
			return "/dev/nitro_enclaves not available"
		}
		if opts.THVBin == "" {
			return "thv binary not found"
		}
	case BackendFirecracker:
		if spec.Arch != runtime.GOARCH {
			return fmt.Sprintf("host arch %s cannot Firecracker-run %s", runtime.GOARCH, spec.Arch)
		}
		if !fileExists("/dev/kvm") {
			return "/dev/kvm not available"
		}
		if opts.FirecrackerBin == "" {
			return "firecracker binary not found"
		}
	case BackendMantsana:
		if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
			return "mantsana requires macOS on Apple Silicon (darwin/arm64)"
		}
		if spec.Arch != "arm64" {
			return fmt.Sprintf("mantsana only supports arm64 guests, not %s", spec.Arch)
		}
	case BackendQEMU:
		bin, _, _ := qemu.BootDefaultsForArch(spec.Arch)
		if opts.QEMUBin != "" && (spec.Arch == "amd64" || spec.Arch == "386") {
			bin = opts.QEMUBin
		}
		if _, err := exec.LookPath(qemu.ResolveBin(bin)); err != nil {
			return qemu.InstallHint(bin)
		}
	}
	return ""
}

// FormatTable writes a human-readable summary matrix of results to w.
func FormatTable(w io.Writer, results []Result) {
	fmt.Fprintf(w, "%-30s %-12s %-6s %-10s %s\n", "IMAGE", "BACKEND", "STATUS", "SSH", "DETAILS")
	for _, r := range results {
		sshStr := "-"
		if r.BootToSSH > 0 {
			sshStr = r.BootToSSH.Round(10 * time.Millisecond).String()
		}
		detail := r.Uname
		if r.Status == StatusSkip {
			detail = r.Note
		} else if r.Status == StatusFail {
			detail = r.Error
		}
		fmt.Fprintf(w, "%-30s %-12s %-6s %-10s %s\n", r.ImageID, r.Backend, r.Status, sshStr, detail)
	}
}

// WriteJSON encodes results as indented JSON to w.
func WriteJSON(w io.Writer, results []Result) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(results)
}

// HasFailure reports whether any result has StatusFail.
func HasFailure(results []Result) bool {
	for _, r := range results {
		if r.Status == StatusFail {
			return true
		}
	}
	return false
}

// dialAndRunChecks polls dialFn over SSH, records BootToSSH, runs prof's smoke
// commands, and issues prof.PoweroffCmd.
func dialAndRunChecks(
	ctx context.Context,
	startTime time.Time,
	dialFn func(context.Context) (net.Conn, error),
	prof Profile,
	res *Result,
	logf func(string, ...any),
) error {
	handshakeTimeout := 15 * time.Second
	retryDelay := 300 * time.Millisecond
	if res.Spec.Arch == "s390x" || res.Spec.Arch == "ppc64" || (res.Spec.Arch == "arm64" && runtime.GOARCH != "arm64") {
		handshakeTimeout = 45 * time.Second
		retryDelay = time.Second
	}

	sshCfg := &ssh.ClientConfig{
		User:            prof.SSHUser,
		Auth:            []ssh.AuthMethod{ssh.Password(prof.SSHPassword)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         handshakeTimeout,
	}

	var sc *ssh.Client
	var lastErr error
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		}
		nc, err := dialFn(ctx)
		if err == nil {
			_ = nc.SetDeadline(time.Now().Add(handshakeTimeout))
			c, chans, reqs, serr := ssh.NewClientConn(nc, "guest:22", sshCfg)
			if serr == nil {
				_ = nc.SetDeadline(time.Time{})
				sc = ssh.NewClient(c, chans, reqs)
				break
			}
			nc.Close()
			lastErr = serr
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		case <-time.After(retryDelay):
		}
	}
	defer sc.Close()

	res.BootToSSH = time.Since(startTime)
	logf("SSH connected in %v", res.BootToSSH.Round(10*time.Millisecond))

	for i, cmdStr := range prof.SmokeCmds {
		out, err := runSSHCmd(sc, cmdStr)
		logf("  $ %s -> %s", cmdStr, strings.TrimSpace(out))
		if err != nil {
			return fmt.Errorf("smoke command %q failed: %w (out: %s)", cmdStr, err, strings.TrimSpace(out))
		}
		if i == 0 && res.Uname == "" {
			line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
			res.Uname = line
		}
	}

	if prof.PoweroffCmd != "" {
		// Fire-and-forget with a short timeout: poweroff -f / ACPI shutdown can
		// terminate the guest before SSH sends a TCP FIN.
		poDone := make(chan struct{})
		go func() {
			defer close(poDone)
			_, _ = runSSHCmd(sc, prof.PoweroffCmd)
		}()
		select {
		case <-poDone:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

func runSSHCmd(sc *ssh.Client, cmd string) (string, error) {
	sess, err := sc.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	out, err := sess.CombinedOutput(cmd)
	return string(out), err
}

func readSerialTail(path string, maxBytes int) string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return ""
	}
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return strings.TrimSpace(string(b))
}

func findBin(name string, fallbacks ...string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, fb := range fallbacks {
		if fb != "" && fileExists(fb) {
			return fb
		}
	}
	return ""
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func userHome() string {
	if su := os.Getenv("SUDO_USER"); su != "" && su != "root" {
		if h := filepath.Join("/home", su); fileExists(h) {
			return h
		}
	}
	h, _ := os.UserHomeDir()
	return h
}
