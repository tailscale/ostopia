// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package vmboot holds guest OS runtime profiles, VMM backend selection,
// VMM command-line construction, and live VM boot lifecycle across QEMU,
// Firecracker, thv KVM, thv Nitro Sandbox, and mantsana (macOS).
package vmboot

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/vmm/qemu"
)

// Backend identifies a VMM execution backend for booting an image.
type Backend string

const (
	BackendQEMU        Backend = "qemu"
	BackendFirecracker Backend = "firecracker"
	BackendTHVKVM      Backend = "thv-kvm"
	BackendTHVNitro    Backend = "thv-nitro"
	BackendMantsana    Backend = "mantsana"
)

// AllBackends lists every supported VMM backend in display order.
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
	case "thv", "thv-whpx", "thv-hvf", "thv-vz":
		return BackendTHVKVM, nil
	default:
		return "", fmt.Errorf("unknown backend %q (want qemu, firecracker, thv-kvm, thv-nitro, or mantsana)", s)
	}
}

// Options configures VMM binaries, firmware, OCI caching, and display settings
// for booting an OStopia VM image.
type Options struct {
	// Backends lists the preferred VMM backends. If empty, available backends
	// are auto-detected on the current host.
	Backends []Backend

	// Timeout bounds VM boot-to-SSH readiness. It defaults to 3 minutes.
	Timeout time.Duration

	// Binary paths (auto-detected when empty).
	QEMUBin        string
	FirecrackerBin string
	THVBin         string

	// FirmwareDir holds VMM firmware blobs (CLOUDHV.fd, bios-256k.bin,
	// NitroBoot.efi, plan9boot.efi, vgabios-stdvga.bin). It is auto-searched in
	// common locations when empty.
	FirmwareDir string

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

	// VNC optionally exposes a QEMU or mantsana VNC display (for example
	// "127.0.0.1:0") and implies GUI.
	VNC string

	// DisplaySocket optionally sets the Unix socket path for thv's yardparty
	// deskipc display and input server (--display=socket=<path>,...) and
	// implies GUI. When GUI is true on thv-kvm and DisplaySocket is empty,
	// vmboot creates a temporary socket and exposes it on [RunningVM.DisplaySocket].
	DisplaySocket string

	// DisplayWidth and DisplayHeight optionally set the initial display
	// dimensions in pixels for thv --display (default 1280x800).
	DisplayWidth  int
	DisplayHeight int

	// CPUs and RAMMB, when positive, override the guest profile's default
	// vCPU count and memory size (in MiB).
	CPUs  int
	RAMMB int

	// Nested, when true, enables nested virtualization on thv (appending
	// ",nested=on" to --cpus for non-Nitro runs).
	Nested bool

	// Verbose streams detailed VMM and SSH output to LogWriter.
	Verbose bool

	// LogWriter receives progress logs (defaults to os.Stderr).
	LogWriter io.Writer
}

// Normalized returns a copy of o with empty fields filled with host defaults.
func (o Options) Normalized() Options {
	if o.Timeout <= 0 {
		o.Timeout = 3 * time.Minute
	}
	if o.LogWriter == nil {
		o.LogWriter = os.Stderr
	}
	if o.THVBin == "" {
		home := UserHome()
		if runtime.GOOS == "windows" {
			var cands []string
			if exe, err := os.Executable(); err == nil {
				cands = append(cands, filepath.Join(filepath.Dir(exe), "thv.exe"))
			}
			cands = append(cands, filepath.Join(home, "thv-bin", "thv.exe"))
			if runtime.GOARCH == "arm64" {
				cands = append(cands,
					filepath.Join(home, "src", "thv", "target", "aarch64-pc-windows-msvc", "release", "thv.exe"),
					filepath.Join(home, "src", "thv", "target", "release", "thv.exe"),
				)
			} else {
				cands = append(cands,
					filepath.Join(home, "src", "thv", "target", "x86_64-pc-windows-gnu", "release", "thv.exe"),
					filepath.Join(home, "src", "thv", "target", "x86_64-pc-windows-msvc", "release", "thv.exe"),
					filepath.Join(home, "src", "thv", "target", "release", "thv.exe"),
				)
			}
			cands = append(cands, `C:\thvtest\thv.exe`)
			o.THVBin = FindBin("thv.exe", cands...)
		} else {
			o.THVBin = FindBin("thv",
				filepath.Join(home, "thv-bin", "thv"),
				filepath.Join(home, "src", "thv", "target", "release", "thv"),
			)
		}
	}
	if o.FirecrackerBin == "" {
		o.FirecrackerBin = FindBin("firecracker", "/usr/local/bin/firecracker")
	}
	if o.QEMUBin == "" {
		o.QEMUBin = qemu.ResolveBin("qemu-system-x86_64")
	}
	if o.OCICacheDir == "" {
		o.OCICacheDir = filepath.Join(UserHome(), ".cache", "ostopia-oci")
	}
	return o
}

// DetectBackends returns the backends that appear usable on the current host.
func DetectBackends(opts Options) []Backend {
	opts = opts.Normalized()
	var out []Backend
	if runtime.GOOS == "windows" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") && opts.THVBin != "" {
		if FileExists(opts.THVBin) {
			out = append(out, BackendTHVKVM)
		} else if _, err := exec.LookPath(opts.THVBin); err == nil {
			out = append(out, BackendTHVKVM)
		}
	}
	if _, err := exec.LookPath(opts.QEMUBin); err == nil {
		out = append(out, BackendQEMU)
	} else if _, err := exec.LookPath(qemu.ResolveBin(qemu.ARM64Binary)); err == nil {
		out = append(out, BackendQEMU)
	}
	hasKVM := FileExists("/dev/kvm")
	hasNitro := FileExists("/dev/nitro_enclaves")
	if hasKVM && opts.FirecrackerBin != "" {
		if _, err := exec.LookPath(opts.FirecrackerBin); err == nil {
			out = append(out, BackendFirecracker)
		}
	}
	if runtime.GOOS == "linux" && opts.THVBin != "" {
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
		if opts.THVBin != "" {
			if FileExists(opts.THVBin) {
				out = append(out, BackendTHVKVM)
			} else if _, err := exec.LookPath(opts.THVBin); err == nil {
				out = append(out, BackendTHVKVM)
			}
		}
		out = append(out, BackendMantsana)
	}
	return out
}

// HostPrereqSkip returns a human-readable reason to skip be on the current host
// for spec, or the empty string if all host prerequisites are satisfied.
func HostPrereqSkip(spec image.Spec, be Backend, opts Options) string {
	switch be {
	case BackendTHVKVM:
		if spec.Arch != runtime.GOARCH && !(spec.Arch == "386" && runtime.GOARCH == "amd64") {
			return fmt.Sprintf("host arch %s cannot KVM-run %s", runtime.GOARCH, spec.Arch)
		}
		if runtime.GOOS == "windows" {
			if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
				return fmt.Sprintf("thv WHPX requires windows/amd64 or windows/arm64, not windows/%s", runtime.GOARCH)
			}
			if opts.THVBin == "" {
				return "thv.exe binary not found"
			}
			return ""
		}
		if runtime.GOOS == "darwin" {
			if runtime.GOARCH != "arm64" {
				return fmt.Sprintf("thv HVF requires darwin/arm64, not darwin/%s", runtime.GOARCH)
			}
			if NeedsTCGOnDarwinHVF(spec) {
				return "Rocky Linux 8 arm64 uses 64 KiB kernel pages, unsupported by Apple Silicon HVF (use --backend=qemu for TCG)"
			}
			if opts.THVBin == "" {
				return "thv binary not found"
			}
			return ""
		}
		if !FileExists("/dev/kvm") {
			return "/dev/kvm not available"
		}
		if opts.THVBin == "" {
			return "thv binary not found"
		}
	case BackendTHVNitro:
		if spec.Arch != runtime.GOARCH && !(spec.Arch == "386" && runtime.GOARCH == "amd64") {
			return fmt.Sprintf("host arch %s cannot Nitro-run %s", runtime.GOARCH, spec.Arch)
		}
		if !FileExists("/dev/nitro_enclaves") {
			return "/dev/nitro_enclaves not available"
		}
		if opts.THVBin == "" {
			return "thv binary not found"
		}
	case BackendFirecracker:
		if spec.Arch != runtime.GOARCH {
			return fmt.Sprintf("host arch %s cannot Firecracker-run %s", runtime.GOARCH, spec.Arch)
		}
		if !FileExists("/dev/kvm") {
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

// PickBootBackend chooses the first usable backend for spec from opts.Backends
// (or auto-detected backends when empty).
func PickBootBackend(spec image.Spec, prof Profile, isOCI bool, opts Options) (Backend, error) {
	candidates := opts.Backends
	if len(candidates) == 0 {
		candidates = DetectBackends(opts)
	}
	if len(candidates) == 0 {
		bin, _, _ := qemu.BootDefaultsForArch(spec.Arch)
		return "", fmt.Errorf("no VMM backend found: %s", qemu.InstallHint(bin))
	}
	var lastReason string
	for _, be := range candidates {
		if isOCI && be == BackendFirecracker {
			continue
		}
		if !prof.SupportsBackend(be) {
			continue
		}
		if reason := HostPrereqSkip(spec, be, opts); reason != "" {
			lastReason = reason
			if len(opts.Backends) == 1 {
				return "", fmt.Errorf("backend %s unavailable: %s", be, reason)
			}
			continue
		}
		return be, nil
	}
	if lastReason != "" {
		return "", fmt.Errorf("no usable backend for %s: %s", spec.ID(), lastReason)
	}
	return "", fmt.Errorf("no usable backend for %s (requested=%v)", spec.ID(), opts.Backends)
}

// ReadSerialTail reads up to the final maxBytes of path and trims whitespace.
func ReadSerialTail(path string, maxBytes int) string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return ""
	}
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return strings.TrimSpace(string(b))
}

// FindBin looks up name on PATH and then checks fallback absolute paths.
func FindBin(name string, fallbacks ...string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, fb := range fallbacks {
		if fb != "" && FileExists(fb) {
			return fb
		}
	}
	return ""
}

// FileExists reports whether path exists on disk.
func FileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// UserHome returns the invoking user's home directory, preserving the original
// non-root user's home when running under sudo.
func UserHome() string {
	if su := os.Getenv("SUDO_USER"); su != "" && su != "root" {
		if h := filepath.Join("/home", su); FileExists(h) {
			return h
		}
	}
	h, _ := os.UserHomeDir()
	return h
}
