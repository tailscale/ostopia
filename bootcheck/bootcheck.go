// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package bootcheck stores and queries per-image boot validation records in a
// git-tracked forest of JSON files rooted at bootcheck/<os>/<image-id>.json.
//
// Each JSON file contains a canonically sorted JSON array of [Record] values
// holding the single latest validation per unique [Key]
// (vmm, accel, host_os, host_arch, gui). Historical runs live in git history.
package bootcheck

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/imgtest"
	"github.com/tailscale/ostopia/vmboot"
)

// DefaultDir is the default repository-relative directory holding bootcheck
// validation JSON files.
const DefaultDir = "bootcheck"

// Key uniquely identifies one validation matrix cell for an image.
type Key struct {
	VMM      string `json:"vmm"`       // "qemu", "thv", "firecracker", "mantsana"
	Accel    string `json:"accel"`     // "kvm", "nitro", "whpx", "hvf", "tcg", "vz"
	HostOS   string `json:"host_os"`   // "linux", "darwin", "windows"
	HostArch string `json:"host_arch"` // "amd64", "arm64"
	GUI      bool   `json:"gui"`       // true when tested with graphical desktop enabled
}

// Compare orders k relative to other deterministically.
func (k Key) Compare(other Key) int {
	if c := cmp.Compare(k.VMM, other.VMM); c != 0 {
		return c
	}
	if c := cmp.Compare(k.Accel, other.Accel); c != 0 {
		return c
	}
	if c := cmp.Compare(k.HostOS, other.HostOS); c != 0 {
		return c
	}
	if c := cmp.Compare(k.HostArch, other.HostArch); c != 0 {
		return c
	}
	if k.GUI != other.GUI {
		if !k.GUI {
			return -1
		}
		return 1
	}
	return 0
}

// Label returns a compact human-readable label for k, such as "thv/nitro" or
// "thv/kvm+gui (linux/arm64)".
func (k Key) Label() string {
	s := k.VMM
	if k.Accel != "" {
		s += "/" + k.Accel
	}
	if k.GUI {
		s += "+gui"
	}
	if k.HostOS != "" || k.HostArch != "" {
		s += " (" + k.HostOS + "/" + k.HostArch + ")"
	}
	return s
}

// Mode returns the shorthand "<vmm>-<accel>" string for k (e.g. "thv-nitro",
// "thv-whpx", "qemu-kvm", "qemu-tcg").
func (k Key) Mode() string {
	if k.Accel == "" {
		return k.VMM
	}
	return k.VMM + "-" + k.Accel
}

// Record stores the latest boot validation outcome, provenance, timing, and
// boot-extent metrics for one image and one [Key].
type Record struct {
	VMM      string `json:"vmm"`
	Accel    string `json:"accel"`
	HostOS   string `json:"host_os"`
	HostArch string `json:"host_arch"`
	GUI      bool   `json:"gui"`

	Status   imgtest.Status `json:"status"` // "PASS" or "FAIL"
	TestedAt time.Time      `json:"tested_at"`

	VMMVersion    string    `json:"vmm_version,omitzero"`
	VMMCommit     string    `json:"vmm_commit,omitzero"`
	VMMCommitTime time.Time `json:"vmm_commit_time,omitzero"`
	VMMDirty      bool      `json:"vmm_dirty,omitzero"`
	OStopiaCommit string    `json:"ostopia_commit,omitzero"`

	ImageRef      string `json:"image_ref,omitzero"`
	ImageChannel  string `json:"image_channel,omitzero"`
	ImageDigest   string `json:"image_digest,omitzero"`
	ImageVersion  string `json:"image_version,omitzero"`
	DiskSizeBytes int64  `json:"disk_size_bytes,omitzero"`

	BootToSSHSec            float64 `json:"boot_to_ssh_sec,omitzero"`
	TotalSec                float64 `json:"total_sec,omitzero"`
	BootExtentsBytes        int64   `json:"boot_extents_bytes,omitzero"`
	BootExtentsCount        int     `json:"boot_extents_count,omitzero"`
	BootExtentsArchiveBytes int64   `json:"boot_extents_archive_bytes,omitzero"`
	OCIRangeFetches         int64   `json:"oci_range_fetches,omitzero"`
	OCICacheHits            int64   `json:"oci_cache_hits,omitzero"`

	Host          string `json:"host,omitzero"`
	HostOSVersion string `json:"host_os_version,omitzero"`
	Uname         string `json:"uname,omitzero"`
	Error         string `json:"error,omitzero"`

	// LastPassAt and LastPassVMMVersion are preserved when a previously passing
	// cell regresses to FAIL, making regressions immediately visible.
	LastPassAt         time.Time `json:"last_pass_at,omitzero"`
	LastPassVMMVersion string    `json:"last_pass_vmm_version,omitzero"`
}

// Key returns the deduplication key for r.
func (r Record) Key() Key {
	return Key{
		VMM:      r.VMM,
		Accel:    r.Accel,
		HostOS:   r.HostOS,
		HostArch: r.HostArch,
		GUI:      r.GUI,
	}
}

// NormalizeVMMAndAccel converts an [imgtest.Result] into normalized Option A
// (vmm, accel) identifiers.
func NormalizeVMMAndAccel(res imgtest.Result) (vmm, accel string) {
	vmm = res.VMM
	accel = res.Accel
	if vmm == "" {
		switch res.Backend {
		case vmboot.BackendQEMU:
			vmm = "qemu"
		case vmboot.BackendTHVKVM, vmboot.BackendTHVNitro:
			vmm = "thv"
		case vmboot.BackendFirecracker:
			vmm = "firecracker"
		case vmboot.BackendMantsana:
			vmm = "mantsana"
		default:
			vmm = string(res.Backend)
		}
	}
	if accel == "" {
		switch res.Backend {
		case vmboot.BackendTHVNitro:
			accel = "nitro"
		case vmboot.BackendFirecracker:
			accel = "kvm"
		case vmboot.BackendMantsana:
			accel = "vz"
		case vmboot.BackendTHVKVM:
			switch res.HostOS {
			case "windows":
				accel = "whpx"
			case "darwin":
				accel = "hvf"
			default:
				accel = "kvm"
			}
		case vmboot.BackendQEMU:
			if res.HostArch != "" && res.Spec.Arch != "" && res.HostArch != res.Spec.Arch {
				accel = "tcg"
			} else {
				switch res.HostOS {
				case "darwin":
					accel = "hvf"
				case "windows":
					accel = "whpx"
				default:
					accel = "kvm"
				}
			}
		}
	}
	return vmm, accel
}

func roundSec(sec float64, decimals int) float64 {
	if sec <= 0 {
		return 0
	}
	p := math.Pow(10, float64(decimals))
	return math.Round(sec*p) / p
}

// FromTestResult converts an [imgtest.Result] into a [Record].
// It returns false for skipped results, which are not persisted.
func FromTestResult(res imgtest.Result) (Record, bool) {
	if res.Status != imgtest.StatusPass && res.Status != imgtest.StatusFail {
		return Record{}, false
	}
	vmm, accel := NormalizeVMMAndAccel(res)
	testedAt := res.TestedAt
	if testedAt.IsZero() {
		testedAt = time.Now().UTC().Truncate(time.Second)
	}
	bootSec := res.BootSec
	if bootSec == 0 && res.BootToSSH > 0 {
		bootSec = res.BootToSSH.Seconds()
	}
	totalSec := res.TotalSec
	if totalSec == 0 && res.Total > 0 {
		totalSec = res.Total.Seconds()
	}
	return Record{
		VMM:                     vmm,
		Accel:                   accel,
		HostOS:                  res.HostOS,
		HostArch:                res.HostArch,
		GUI:                     res.GUI,
		Status:                  res.Status,
		TestedAt:                testedAt.UTC().Truncate(time.Second),
		VMMVersion:              res.VMMVersion,
		VMMCommit:               res.VMMCommit,
		VMMCommitTime:           res.VMMCommitTime.UTC().Truncate(time.Second),
		VMMDirty:                res.VMMDirty,
		OStopiaCommit:           res.OStopiaCommit,
		ImageRef:                res.ImageRef,
		ImageChannel:            res.ImageChannel,
		ImageDigest:             res.ImageDigest,
		ImageVersion:            res.ImageVersion,
		DiskSizeBytes:           res.DiskSizeBytes,
		BootToSSHSec:            roundSec(bootSec, 2),
		TotalSec:                roundSec(totalSec, 2),
		BootExtentsBytes:        res.BootExtentsBytes,
		BootExtentsCount:        res.BootExtentsCount,
		BootExtentsArchiveBytes: res.BootExtentsArchiveBytes,
		OCIRangeFetches:         res.OCIRangeFetches,
		OCICacheHits:            res.OCICacheHits,
		Host:                    res.Host,
		HostOSVersion:           res.HostOSVersion,
		Uname:                   res.Uname,
		Error:                   res.Error,
	}, true
}

// FilePath returns the JSON file path for spec inside dir:
// <dir>/<spec.OS>/<spec.ID()>.json.
func FilePath(dir string, spec image.Spec) string {
	return filepath.Join(dir, spec.OS, spec.ID()+".json")
}

// LoadFile reads the JSON array of validation records from path.
// If path does not exist, it returns nil, nil.
func LoadFile(path string) ([]Record, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []Record
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return recs, nil
}

// LoadAll walks dir and returns every validation file keyed by image ID.
// If dir does not exist, it returns an empty map and nil error.
func LoadAll(dir string) (map[string][]Record, error) {
	out := map[string][]Record{}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return nil
		}
		recs, err := LoadFile(path)
		if err != nil {
			return err
		}
		id := strings.TrimSuffix(d.Name(), ".json")
		out[id] = recs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MergeRecord inserts or updates rec in recs, retaining one latest record per
// unique [Key] and sorting canonically.
// If rec has StatusFail and an earlier record for the same key passed, the
// prior pass timestamp and VMM version are preserved on rec.
func MergeRecord(recs []Record, rec Record) []Record {
	k := rec.Key()
	found := false
	out := slices.Clone(recs)
	for i, prev := range out {
		if prev.Key() != k {
			continue
		}
		if rec.Status == imgtest.StatusFail {
			if prev.Status == imgtest.StatusPass {
				rec.LastPassAt = prev.TestedAt
				rec.LastPassVMMVersion = prev.VMMVersion
			} else if !prev.LastPassAt.IsZero() {
				rec.LastPassAt = prev.LastPassAt
				rec.LastPassVMMVersion = prev.LastPassVMMVersion
			}
		} else if rec.Status == imgtest.StatusPass {
			rec.LastPassAt = time.Time{}
			rec.LastPassVMMVersion = ""
		}
		out[i] = rec
		found = true
		break
	}
	if !found {
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b Record) int {
		return a.Key().Compare(b.Key())
	})
	return out
}

// WriteFile writes recs as canonically sorted, 2-space-indented JSON atomically
// to path, creating parent directories as needed.
func WriteFile(path string, recs []Record) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	chownIfSudo(filepath.Dir(parent))
	chownIfSudo(parent)
	sorted := slices.Clone(recs)
	slices.SortFunc(sorted, func(a, b Record) int {
		return a.Key().Compare(b.Key())
	})
	b, err := json.MarshalIndent(sorted, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	chownIfSudo(tmp)
	return os.Rename(tmp, path)
}

// Upsert merges rec into <dir>/<spec.OS>/<spec.ID()>.json atomically.
func Upsert(dir string, spec image.Spec, rec Record) error {
	path := FilePath(dir, spec)
	existing, err := LoadFile(path)
	if err != nil {
		return err
	}
	merged := MergeRecord(existing, rec)
	return WriteFile(path, merged)
}

// UpsertResult converts res to a [Record] and upserts it into dir.
// Skipped results are ignored and return nil.
func UpsertResult(dir string, res imgtest.Result) error {
	rec, ok := FromTestResult(res)
	if !ok {
		return nil
	}
	spec := res.Spec
	if spec.OS == "" || spec.Arch == "" {
		if parsed, err := image.ParseSpec(res.ImageID); err == nil {
			spec = parsed
		}
	}
	if spec.OS == "" {
		return fmt.Errorf("bootcheck: cannot determine OS for result image %q", res.ImageID)
	}
	return Upsert(dir, spec, rec)
}

// FormatBytes formats a byte count as a compact human-readable string such as
// "493 MiB" or "1.3 GiB".
func FormatBytes(n int64) string {
	if n <= 0 {
		return "-"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/gib)
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	case n >= kib:
		return fmt.Sprintf("%.0f KiB", float64(n)/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
