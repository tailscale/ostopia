// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package bootcheck

import (
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/imgtest"
	"github.com/tailscale/ostopia/vmboot"
)

// CellState classifies the current validation status of one expected image cell.
type CellState string

const (
	StatePass    CellState = "PASS"
	StateStale   CellState = "STALE"
	StateMissing CellState = "MISSING"
	StateFail    CellState = "FAIL"
)

// Query filters images and validation cells and defines staleness cutoffs.
type Query struct {
	Filter     image.Filter
	PublicOnly bool

	VMMs       []string // e.g. ["thv", "qemu"]
	Accels     []string // e.g. ["kvm", "nitro", "whpx", "hvf", "tcg"]
	HostOSes   []string // e.g. ["linux", "windows", "darwin"]
	HostArches []string // e.g. ["amd64", "arm64"]
	GUI        *bool    // nil matches both headless and GUI

	// Since flags records with TestedAt before Since as STALE.
	Since time.Time

	// SinceTHV flags thv records older than the given commit or version as STALE.
	// When THVRepo is set, git ancestry (merge-base --is-ancestor) is checked.
	SinceTHV string
	THVRepo  string

	// SinceQEMU flags qemu records with VMMVersion < SinceQEMU as STALE.
	SinceQEMU string

	// SinceOStopia flags records whose OStopiaCommit does not contain
	// SinceOStopia (via git ancestry against OStopiaRepo) as STALE.
	SinceOStopia string
	OStopiaRepo  string

	// Only restricts returned cells to the listed states (empty returns all).
	Only []CellState
}

// CellEval is the evaluated status of one expected (image, key) cell.
type CellEval struct {
	ImageID string     `json:"image_id"`
	Spec    image.Spec `json:"spec"`
	Desc    string     `json:"desc"`
	Key     Key        `json:"key"`
	State   CellState  `json:"state"`
	Reason  string     `json:"reason,omitzero"`
	Record  *Record    `json:"record,omitzero"`
}

// IsPublicGHCR reports whether spec is published by the public GitHub Actions
// workflow to ghcr.io/tailscale/ostopia.
func IsPublicGHCR(spec image.Spec) bool {
	return spec.OS != "windows" && spec.OS != "macos" && spec.OS != "aix"
}

// ParseModeShorthand splits a shorthand mode string such as "thv-nitro",
// "thv-whpx", "thv-hvf", "thv-kvm", "qemu-kvm", "qemu-tcg", "firecracker", or
// "mantsana" into (vmm, accel).
func ParseModeShorthand(mode string) (vmm, accel string, err error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "qemu":
		return "qemu", "", nil
	case "thv":
		return "thv", "", nil
	case "firecracker":
		return "firecracker", "kvm", nil
	case "mantsana":
		return "mantsana", "vz", nil
	}
	v, a, ok := strings.Cut(mode, "-")
	if !ok {
		return "", "", fmt.Errorf("unknown bootcheck mode %q (want e.g. thv-kvm, thv-nitro, thv-whpx, thv-hvf, qemu-kvm, qemu-tcg, firecracker, mantsana)", mode)
	}
	switch v {
	case "qemu", "thv", "firecracker", "mantsana":
		return v, a, nil
	default:
		return "", "", fmt.Errorf("unknown VMM %q in mode %q", v, mode)
	}
}

// ParseSince parses a staleness cutoff accepted by --since: RFC3339 timestamp,
// YYYY-MM-DD date, or relative duration including day suffix ("7d", "24h").
func ParseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	if daysStr, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.ParseFloat(daysStr, 64)
		if err == nil && days >= 0 {
			return now.UTC().Add(-time.Duration(days * float64(24*time.Hour))), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.UTC().Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("invalid --since value %q (want RFC3339, YYYY-MM-DD, or duration like 7d or 24h)", s)
}

// CompareVersions compares dotted numeric version strings such as "10.2.2" and
// "10.2.0", returning -1, 0, or +1.
func CompareVersions(a, b string) int {
	pa := strings.Split(strings.TrimPrefix(strings.TrimSpace(a), "v"), ".")
	pb := strings.Split(strings.TrimPrefix(strings.TrimSpace(b), "v"), ".")
	n := max(len(pa), len(pb))
	for i := range n {
		var va, vb int
		if i < len(pa) {
			va = parseLeadingInt(pa[i])
		}
		if i < len(pb) {
			vb = parseLeadingInt(pb[i])
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func parseLeadingInt(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0
	}
	v, _ := strconv.Atoi(s[:i])
	return v
}

// ExpectedKeys returns the baseline expected validation keys for spec based on
// its [vmboot.Profile], plus any additional recorded keys (such as Windows WHPX
// or macOS HVF) when present in recorded.
func ExpectedKeys(spec image.Spec, prof vmboot.Profile, recorded []Record, q Query) []Key {
	hostArch := spec.Arch
	if hostArch == "386" || hostArch == "riscv64" || hostArch == "s390x" || hostArch == "ppc64" {
		hostArch = "amd64"
	}

	var keys []Key
	add := func(k Key) {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}

	// If the caller explicitly asks for a specific host OS / accel (e.g.
	// --host-os=windows --accel=whpx or --host-os=darwin --accel=hvf), synthesize
	// expected keys for that host platform on supported VMMs.
	customHostOS := len(q.HostOSes) > 0
	for _, be := range prof.Backends {
		switch be {
		case vmboot.BackendQEMU:
			accel := "kvm"
			if spec.Arch == "riscv64" || spec.Arch == "s390x" || spec.Arch == "ppc64" {
				accel = "tcg"
			}
			hostOS := "linux"
			if customHostOS {
				for _, hos := range q.HostOSes {
					ha := hostArch
					if len(q.HostArches) == 1 {
						ha = q.HostArches[0]
					} else if hos == "darwin" {
						ha = "arm64"
					} else if hos == "windows" {
						ha = "amd64"
					}
					a := "tcg"
					native := spec.Arch == ha || (spec.Arch == "386" && ha == "amd64")
					if native {
						switch hos {
						case "darwin":
							if vmboot.NeedsTCGOnDarwinHVF(spec) {
								a = "tcg"
							} else {
								a = "hvf"
							}
						case "windows":
							a = "whpx"
						default:
							a = "kvm"
						}
					}
					add(Key{VMM: "qemu", Accel: a, HostOS: hos, HostArch: ha, GUI: false})
					if prof.Desktop {
						add(Key{VMM: "qemu", Accel: a, HostOS: hos, HostArch: ha, GUI: true})
					}
				}
			} else {
				add(Key{VMM: "qemu", Accel: accel, HostOS: hostOS, HostArch: hostArch, GUI: false})
				if prof.Desktop {
					add(Key{VMM: "qemu", Accel: accel, HostOS: hostOS, HostArch: hostArch, GUI: true})
				}
			}
		case vmboot.BackendTHVKVM:
			if spec.OS == "macos" {
				if !customHostOS || slices.Contains(q.HostOSes, "darwin") {
					if len(q.HostArches) == 0 || slices.Contains(q.HostArches, "arm64") {
						add(Key{VMM: "thv", Accel: "vz", HostOS: "darwin", HostArch: "arm64", GUI: false})
					}
				}
				break
			}
			if customHostOS {
				for _, hos := range q.HostOSes {
					a := "kvm"
					if hos == "windows" {
						a = "whpx"
					} else if hos == "darwin" {
						a = "hvf"
					}
					ha := hostArch
					if len(q.HostArches) == 1 {
						ha = q.HostArches[0]
					}
					// thv only runs native guest architectures (386 runs on amd64).
					if (spec.Arch == "arm64" && ha != "arm64") || ((spec.Arch == "amd64" || spec.Arch == "386") && ha != "amd64") {
						continue
					}
					if hos == "darwin" && vmboot.NeedsTCGOnDarwinHVF(spec) {
						continue
					}
					add(Key{VMM: "thv", Accel: a, HostOS: hos, HostArch: ha, GUI: false})
					if prof.Desktop {
						add(Key{VMM: "thv", Accel: a, HostOS: hos, HostArch: ha, GUI: true})
					}
				}
			} else {
				add(Key{VMM: "thv", Accel: "kvm", HostOS: "linux", HostArch: hostArch, GUI: false})
				if prof.Desktop {
					add(Key{VMM: "thv", Accel: "kvm", HostOS: "linux", HostArch: hostArch, GUI: true})
				}
			}
		case vmboot.BackendTHVNitro:
			add(Key{VMM: "thv", Accel: "nitro", HostOS: "linux", HostArch: hostArch, GUI: false})
		case vmboot.BackendFirecracker:
			add(Key{VMM: "firecracker", Accel: "kvm", HostOS: "linux", HostArch: hostArch, GUI: false})
		case vmboot.BackendMantsana:
			add(Key{VMM: "mantsana", Accel: "vz", HostOS: "darwin", HostArch: "arm64", GUI: false})
			if prof.Desktop {
				add(Key{VMM: "mantsana", Accel: "vz", HostOS: "darwin", HostArch: "arm64", GUI: true})
			}
		}
	}

	// Include any additional actually-recorded keys (e.g. qemu/tcg on amd64,
	// thv/whpx on windows, thv/hvf on darwin).
	for _, rec := range recorded {
		add(rec.Key())
	}

	slices.SortFunc(keys, func(a, b Key) int { return a.Compare(b) })
	return keys
}

func matchesKeyFilter(k Key, q Query) bool {
	if len(q.VMMs) > 0 && !slices.Contains(q.VMMs, k.VMM) {
		return false
	}
	if len(q.Accels) > 0 && !slices.Contains(q.Accels, k.Accel) {
		return false
	}
	if len(q.HostOSes) > 0 && !slices.Contains(q.HostOSes, k.HostOS) {
		return false
	}
	if len(q.HostArches) > 0 && !slices.Contains(q.HostArches, k.HostArch) {
		return false
	}
	if q.GUI != nil && k.GUI != *q.GUI {
		return false
	}
	return true
}

// Evaluate compares registered images and their profiles against store
// according to q and returns every matching [CellEval].
func Evaluate(reg *ostopia.Registry, store map[string][]Record, q Query) []CellEval {
	ancCache := map[string]bool{}
	isAncestor := func(repo, ancestor, descendant string) (bool, bool) {
		if repo == "" || ancestor == "" || descendant == "" {
			return false, false
		}
		desc := strings.TrimSuffix(descendant, "-dirty")
		key := repo + "|" + ancestor + "|" + desc
		if v, ok := ancCache[key]; ok {
			return v, true
		}
		cmd := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", ancestor, desc)
		err := cmd.Run()
		if err == nil {
			ancCache[key] = true
			return true, true
		}
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			ancCache[key] = false
			return false, true
		}
		return false, false
	}

	var sinceTHVTime time.Time
	if q.SinceTHV != "" && q.THVRepo != "" {
		if out, err := exec.Command("git", "-C", q.THVRepo, "show", "-s", "--format=%cI", q.SinceTHV).Output(); err == nil {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(out))); err == nil {
				sinceTHVTime = t.UTC()
			}
		}
	}

	var out []CellEval
	for _, b := range reg.Matching(q.Filter) {
		spec := b.Spec()
		if q.PublicOnly && !IsPublicGHCR(spec) {
			continue
		}
		prof, ok := vmboot.ProfileFor(spec)
		if !ok {
			continue
		}
		id := spec.ID()
		recs := store[id]
		byKey := make(map[Key]*Record, len(recs))
		for i := range recs {
			byKey[recs[i].Key()] = &recs[i]
		}

		for _, k := range ExpectedKeys(spec, prof, recs, q) {
			if !matchesKeyFilter(k, q) {
				continue
			}
			rec := byKey[k]
			state, reason := evalRecord(rec, q, isAncestor, sinceTHVTime)
			if len(q.Only) > 0 && !slices.Contains(q.Only, state) {
				continue
			}
			out = append(out, CellEval{
				ImageID: id,
				Spec:    spec,
				Desc:    b.Desc(),
				Key:     k,
				State:   state,
				Reason:  reason,
				Record:  rec,
			})
		}
	}
	return out
}

func evalRecord(
	rec *Record,
	q Query,
	isAncestor func(repo, ancestor, descendant string) (bool, bool),
	sinceTHVTime time.Time,
) (CellState, string) {
	if rec == nil {
		return StateMissing, "never validated"
	}
	if rec.Status == imgtest.StatusFail {
		msg := rec.Error
		if msg == "" {
			msg = "last validation failed"
		}
		return StateFail, msg
	}

	var staleReasons []string
	if !q.Since.IsZero() && rec.TestedAt.Before(q.Since) {
		staleReasons = append(staleReasons, fmt.Sprintf("tested %s < %s", rec.TestedAt.Format("2006-01-02"), q.Since.Format("2006-01-02")))
	}
	if q.SinceTHV != "" && rec.VMM == "thv" {
		if rec.VMMCommit == "" && rec.VMMVersion == "" {
			staleReasons = append(staleReasons, "missing thv version")
		} else if ok, checked := isAncestor(q.THVRepo, q.SinceTHV, rec.VMMCommit); checked {
			if !ok {
				staleReasons = append(staleReasons, fmt.Sprintf("thv %s predates %s", rec.VMMCommit, q.SinceTHV))
			}
		} else if !sinceTHVTime.IsZero() && !rec.VMMCommitTime.IsZero() {
			if rec.VMMCommitTime.Before(sinceTHVTime) {
				staleReasons = append(staleReasons, fmt.Sprintf("thv commit %s < %s", rec.VMMCommitTime.Format("2006-01-02"), sinceTHVTime.Format("2006-01-02")))
			}
		} else if rec.VMMCommit != q.SinceTHV && !strings.Contains(rec.VMMVersion, q.SinceTHV) {
			staleReasons = append(staleReasons, fmt.Sprintf("thv %s != %s", rec.VMMVersion, q.SinceTHV))
		}
	}
	if q.SinceQEMU != "" && rec.VMM == "qemu" {
		if rec.VMMVersion == "" {
			staleReasons = append(staleReasons, "missing qemu version")
		} else if CompareVersions(rec.VMMVersion, q.SinceQEMU) < 0 {
			staleReasons = append(staleReasons, fmt.Sprintf("qemu %s < %s", rec.VMMVersion, q.SinceQEMU))
		}
	}
	if q.SinceOStopia != "" {
		if rec.OStopiaCommit == "" {
			staleReasons = append(staleReasons, "missing ostopia commit")
		} else if ok, checked := isAncestor(q.OStopiaRepo, q.SinceOStopia, rec.OStopiaCommit); checked {
			if !ok {
				staleReasons = append(staleReasons, fmt.Sprintf("ostopia %s predates %s", rec.OStopiaCommit, q.SinceOStopia))
			}
		} else if !strings.HasPrefix(rec.OStopiaCommit, q.SinceOStopia) {
			staleReasons = append(staleReasons, fmt.Sprintf("ostopia %s != %s", rec.OStopiaCommit, q.SinceOStopia))
		}
	}
	if len(staleReasons) > 0 {
		return StateStale, strings.Join(staleReasons, "; ")
	}
	return StatePass, ""
}
