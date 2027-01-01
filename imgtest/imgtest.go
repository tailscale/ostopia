// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package imgtest runs multi-backend smoke tests against built OStopia VM
// images (local directories or OCI references), waits for SSH readiness, runs
// per-OS smoke checks, records boot-to-SSH latency, and optionally captures
// boot-extents archives.
//
// Guest profiles, VMM argument construction, and interactive VM boot live in
// package [vmboot].
package imgtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/tb/guestbd"
	"golang.org/x/crypto/ssh"
)

// Options configures a smoke-test run across one or more backends.
type Options struct {
	vmboot.Options

	// ExtraCmds are additional shell commands run over SSH after the OS
	// profile's default SmokeCmds (useful for ad-hoc manual checks).
	ExtraCmds []string

	// Spec, if valid, overrides the image manifest's spec so a shared-image
	// variant (such as linux-debian-softfloat-12-386) can be booted and
	// recorded under its own profile.
	Spec image.Spec

	// RecordBootExtents, when true, serves the guest disk through an in-process
	// guestbd NBD server, records every 4 KiB page read during boot, writes
	// boot-extents.tar.zst next to disk.qcow2, and updates manifest.json.
	RecordBootExtents bool

	// THVRepo optionally points to a local thv git checkout so bootcheck
	// provenance can resolve VMM commit timestamps from short commit hashes.
	THVRepo string

	// OnResult, if non-nil, is called after each (image, backend) test finishes.
	OnResult func(Result)
}

func (o Options) normalized() Options {
	o.Options = o.Options.Normalized()
	return o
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
	ImageID                 string         `json:"image_id"`
	Spec                    image.Spec     `json:"spec"`
	ImageDir                string         `json:"image_dir"`
	Backend                 vmboot.Backend `json:"backend"`
	VMM                     string         `json:"vmm,omitzero"`
	Accel                   string         `json:"accel,omitzero"`
	GUI                     bool           `json:"gui,omitzero"`
	Host                    string         `json:"host,omitzero"`
	HostOS                  string         `json:"host_os,omitzero"`
	HostArch                string         `json:"host_arch,omitzero"`
	HostOSVersion           string         `json:"host_os_version,omitzero"`
	TestedAt                time.Time      `json:"tested_at,omitzero"`
	VMMVersion              string         `json:"vmm_version,omitzero"`
	VMMCommit               string         `json:"vmm_commit,omitzero"`
	VMMCommitTime           time.Time      `json:"vmm_commit_time,omitzero"`
	VMMDirty                bool           `json:"vmm_dirty,omitzero"`
	OStopiaCommit           string         `json:"ostopia_commit,omitzero"`
	ImageRef                string         `json:"image_ref,omitzero"`
	ImageChannel            string         `json:"image_channel,omitzero"`
	ImageDigest             string         `json:"image_digest,omitzero"`
	ImageVersion            string         `json:"image_version,omitzero"`
	DiskSizeBytes           int64          `json:"disk_size_bytes,omitzero"`
	Status                  Status         `json:"status"`
	BootToSSH               time.Duration  `json:"boot_to_ssh_ns,omitzero"`
	BootSec                 float64        `json:"boot_to_ssh_sec,omitzero"`
	Total                   time.Duration  `json:"total_ns,omitzero"`
	TotalSec                float64        `json:"total_sec,omitzero"`
	Uname                   string         `json:"uname,omitzero"`
	BootExtentsPath         string         `json:"boot_extents_path,omitzero"`
	BootExtentsBytes        int64          `json:"boot_extents_bytes,omitzero"`
	BootExtentsCount        int            `json:"boot_extents_count,omitzero"`
	BootExtentsArchiveBytes int64          `json:"boot_extents_archive_bytes,omitzero"`
	OCIRangeFetches         int64          `json:"oci_range_fetches,omitzero"`
	OCICacheHits            int64          `json:"oci_cache_hits,omitzero"`
	Note                    string         `json:"note,omitzero"`
	Error                   string         `json:"error,omitzero"`
	SerialTail              string         `json:"serial_tail,omitzero"`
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
	if opts.Spec.Valid() {
		spec = opts.Spec
	}
	prof, ok := vmboot.ProfileFor(spec)
	if !ok {
		return nil, fmt.Errorf("no VM profile for image spec %q", spec.ID())
	}

	backends := opts.Backends
	if len(backends) == 0 {
		backends = vmboot.DetectBackends(opts.Options)
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("no VMM backends detected on this host; pass --backends explicitly")
	}

	results := make([]Result, 0, len(backends))
	for _, be := range backends {
		res := runOneBackend(ctx, spec, img, imgDir, nil, nil, prof, be, opts)
		if opts.OnResult != nil {
			opts.OnResult(res)
		}
		results = append(results, res)
	}
	return results, nil
}

// RunOCI opens an OCI VM image reference (for example,
// "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable"), fetches only the small
// boot files and verified blockhashes index (plus streaming boot-extents.tar.zst
// in the background), and runs smoke tests across every backend in
// opts.Backends (or auto-detected backends) via in-process guestbd NBD.
func RunOCI(ctx context.Context, refStr string, opts Options) ([]Result, error) {
	opts = opts.normalized()
	spec, img, lazy, oimg, err := vmboot.OpenOCIImage(ctx, refStr, opts.Options, nil)
	if err != nil {
		return nil, err
	}
	defer lazy.Close()
	if opts.Spec.Valid() {
		spec = opts.Spec
	}

	prof, ok := vmboot.ProfileFor(spec)
	if !ok {
		return nil, fmt.Errorf("no VM profile for image spec %q", spec.ID())
	}

	backends := opts.Backends
	if len(backends) == 0 {
		backends = vmboot.DetectBackends(opts.Options)
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("no VMM backends detected on this host; pass --backends explicitly")
	}

	diskSrc := vmboot.LazyDiskSource(lazy)
	results := make([]Result, 0, len(backends))
	for _, be := range backends {
		beforeFetches := lazy.PhysicalReader().RangeFetches.Load()
		beforeHits := lazy.PhysicalReader().CacheHits.Load()

		res := runOneBackend(ctx, spec, img, oimg.Ref.String(), oimg, diskSrc, prof, be, opts)

		fetches := lazy.PhysicalReader().RangeFetches.Load() - beforeFetches
		hits := lazy.PhysicalReader().CacheHits.Load() - beforeHits
		res.OCIRangeFetches = fetches
		res.OCICacheHits = hits
		if res.Status == StatusPass {
			fmt.Fprintf(opts.LogWriter, "    oci lazy disk: %d range fetches, %d cache hits (block=%d KiB, boot_extents=%v)\n",
				fetches, hits, oimg.BlockSize>>10, oimg.BootExtents != nil)
		}
		if opts.OnResult != nil {
			opts.OnResult(res)
		}
		results = append(results, res)
	}
	return results, nil
}

// RunTailcat connects to a remote OStopia image served over tailcat, fetches
// its manifest and small boot files, prefetches boot-extents.tar.zst in the
// background if present, and runs smoke tests across every backend in
// opts.Backends (or auto-detected backends) via in-process guestbd NBD.
func RunTailcat(ctx context.Context, refStr string, opts Options) ([]Result, error) {
	opts = opts.normalized()
	spec, img, remote, err := vmboot.OpenTailcatImage(ctx, refStr, opts.Options, nil)
	if err != nil {
		return nil, err
	}
	defer remote.Close()
	if opts.Spec.Valid() {
		spec = opts.Spec
	}

	prof, ok := vmboot.ProfileFor(spec)
	if !ok {
		return nil, fmt.Errorf("no VM profile for image spec %q", spec.ID())
	}

	backends := opts.Backends
	if len(backends) == 0 {
		backends = vmboot.DetectBackends(opts.Options)
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("no VMM backends detected on this host; pass --backends explicitly")
	}

	diskSrc := remote.Source()
	results := make([]Result, 0, len(backends))
	for _, be := range backends {
		before := remote.Stats()

		// Pass a sanitized label instead of the raw tailcat capability address
		// so capability keys are never persisted into bootcheck JSON records.
		res := runOneBackend(ctx, spec, img, "tailcat:"+spec.ID(), nil, diskSrc, prof, be, opts)

		after := remote.Stats()
		fetches := after.RangeFetches - before.RangeFetches
		hits := after.CacheHits - before.CacheHits
		wireBytes := after.WireBytes - before.WireBytes
		zeros := after.ZeroFetches - before.ZeroFetches
		res.OCIRangeFetches = fetches
		res.OCICacheHits = hits
		if res.DiskSizeBytes == 0 && remote.Info.DiskFileSize > 0 {
			res.DiskSizeBytes = remote.Info.DiskFileSize
		}
		if res.BootExtentsArchiveBytes == 0 && remote.Info.BootExtentsSize > 0 {
			res.BootExtentsArchiveBytes = remote.Info.BootExtentsSize
		}
		if res.Status == StatusPass {
			fmt.Fprintf(opts.LogWriter, "    tailcat lazy disk: %d range fetches (%d zero), %d cache hits, %.1f MiB wire (block=%d KiB, boot_extents=%v)\n",
				fetches, zeros, hits, float64(wireBytes)/(1<<20), after.BlockSize>>10, remote.Info.HasBootExtents)
		}
		if opts.OnResult != nil {
			opts.OnResult(res)
		}
		results = append(results, res)
	}
	return results, nil
}

func runOneBackend(ctx context.Context, spec image.Spec, img *image.Image, imgDir string, oimg *oci.Image, diskSrc guestbd.BaseImageSource, prof vmboot.Profile, be vmboot.Backend, opts Options) Result {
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
	if diskSrc != nil && be == vmboot.BackendFirecracker {
		res.Status = StatusSkip
		res.Note = "firecracker does not support lazy NBD OCI boot"
		return res
	}
	if skipReason := vmboot.HostPrereqSkip(spec, be, opts.Options); skipReason != "" {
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
	case vmboot.BackendQEMU:
		err = runQEMU(runCtx, img, imgDir, diskSrc, prof, opts, &res, logf)
	case vmboot.BackendFirecracker:
		err = runFirecracker(runCtx, img, prof, opts, &res, logf)
	case vmboot.BackendTHVKVM:
		err = runTHV(runCtx, img, imgDir, diskSrc, prof, opts, false, &res, logf)
	case vmboot.BackendTHVNitro:
		err = runTHV(runCtx, img, imgDir, diskSrc, prof, opts, true, &res, logf)
	case vmboot.BackendMantsana:
		err = runMantsana(runCtx, img, imgDir, diskSrc, prof, opts, &res, logf)
	default:
		err = fmt.Errorf("unknown backend %q", be)
	}
	res.Total = time.Since(t0)
	res.TotalSec = res.Total.Seconds()
	if res.BootToSSH > 0 {
		res.BootSec = res.BootToSSH.Seconds()
	}
	populateResultMeta(&res, spec, img, imgDir, oimg, be, opts)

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
	prof vmboot.Profile,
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
		Auth:            prof.SSHAuthMethods(),
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         handshakeTimeout,
	}

	var sc *ssh.Client
	var lastErr error
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		}
		// Bound each dial attempt to 2s so guestnet's gVisor TCP stack does not
		// sit in a single long exponential SYN backoff (2s, 6s, 14s, 30s, 62s)
		// after pre-seeded ARP while the guest is still booting.
		dctx, cancelDial := context.WithTimeout(ctx, 2*time.Second)
		nc, err := dialFn(dctx)
		cancelDial()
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
	stopClose := context.AfterFunc(ctx, func() { _ = sc.Close() })
	defer stopClose()

	res.BootToSSH = time.Since(startTime)
	logf("SSH connected in %v", res.BootToSSH.Round(10*time.Millisecond))

	for i, cmdStr := range prof.SmokeCmds {
		out, err := vmboot.RunSSHCmd(sc, cmdStr)
		logf("  $ %s -> %s", cmdStr, strings.TrimSpace(out))
		if err != nil {
			return fmt.Errorf("smoke command %q failed: %w (out: %s)", cmdStr, err, strings.TrimSpace(out))
		}
		if i == 0 && res.Uname == "" {
			line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
			res.Uname = line
		}
	}

	vmboot.GracefulPoweroff(sc, prof.PoweroffCmd)
	return nil
}
