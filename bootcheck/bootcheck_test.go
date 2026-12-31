// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package bootcheck

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tailscale/ostopia/guests/all"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/imgtest"
	"github.com/tailscale/ostopia/vmboot"
)

func TestUpsertDedupSortAndRegression(t *testing.T) {
	dir := t.TempDir()
	spec := image.Spec{OS: "android", Distro: "aosp", Version: "8.1", Arch: "amd64"}

	t1 := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)

	rNitro := Record{
		VMM: "thv", Accel: "nitro", HostOS: "linux", HostArch: "amd64", GUI: false,
		Status: imgtest.StatusPass, TestedAt: t1, VMMVersion: "v55.0-23-g35b3b5594",
		VMMCommit: "35b3b5594", BootToSSHSec: 2.31, BootExtentsBytes: 42 << 20,
		BootExtentsArchiveBytes: 12 << 20,
	}
	rQEMU := Record{
		VMM: "qemu", Accel: "kvm", HostOS: "linux", HostArch: "amd64", GUI: false,
		Status: imgtest.StatusPass, TestedAt: t1, VMMVersion: "10.2.2", BootToSSHSec: 15.65,
	}
	if err := Upsert(dir, spec, rNitro); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(dir, spec, rQEMU); err != nil {
		t.Fatal(err)
	}

	// Now regress thv/nitro to FAIL and verify last_pass_* is preserved.
	rFail := rNitro
	rFail.Status = imgtest.StatusFail
	rFail.TestedAt = t2
	rFail.VMMVersion = "v55.0-24-gdeadbeef0"
	rFail.VMMCommit = "deadbeef0"
	rFail.Error = "SSH timeout"
	if err := Upsert(dir, spec, rFail); err != nil {
		t.Fatal(err)
	}

	recs, err := LoadFile(FilePath(dir, spec))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2", len(recs))
	}
	// Canonical order puts qemu before thv.
	if recs[0].VMM != "qemu" || recs[1].VMM != "thv" {
		t.Fatalf("unexpected order: %+v", recs)
	}
	if recs[1].Status != imgtest.StatusFail {
		t.Fatalf("status = %s, want FAIL", recs[1].Status)
	}
	if !recs[1].LastPassAt.Equal(t1) || recs[1].LastPassVMMVersion != "v55.0-23-g35b3b5594" {
		t.Fatalf("regression lost last_pass metadata: %+v", recs[1])
	}
}

func TestParseSinceAndCompareVersions(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	got, err := ParseSince("7d", now)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(now.Add(-7 * 24 * time.Hour)) {
		t.Fatalf("ParseSince(7d) = %v", got)
	}
	got, err = ParseSince("2026-12-30", now)
	if err != nil || got.Year() != 2026 || got.Day() != 30 {
		t.Fatalf("ParseSince(2026-12-30) = %v, %v", got, err)
	}

	if CompareVersions("10.2.2", "10.2.0") <= 0 {
		t.Fatalf("expected 10.2.2 > 10.2.0")
	}
	if CompareVersions("9.2.1", "10.0.0") >= 0 {
		t.Fatalf("expected 9.2.1 < 10.0.0")
	}
	if CompareVersions("v10.2.2", "10.2.2") != 0 {
		t.Fatalf("expected v10.2.2 == 10.2.2")
	}
}

func TestEvaluateStalenessAndMissing(t *testing.T) {
	reg := all.NewRegistry(nil)
	spec := image.Spec{OS: "android", Distro: "aosp", Version: "8.1", Arch: "amd64"}
	tOld := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)

	store := map[string][]Record{
		spec.ID(): {
			{
				VMM: "qemu", Accel: "kvm", HostOS: "linux", HostArch: "amd64", GUI: false,
				Status: imgtest.StatusPass, TestedAt: tOld, VMMVersion: "9.2.0",
			},
			{
				VMM: "thv", Accel: "nitro", HostOS: "linux", HostArch: "amd64", GUI: false,
				Status: imgtest.StatusPass, TestedAt: tNew, VMMVersion: "v55.0-23-g35b3b5594", VMMCommit: "35b3b5594",
			},
		},
	}

	headless := false
	evals := Evaluate(reg, store, Query{
		Filter:    image.Filter{OS: "android", Distro: "aosp", Version: "8.1", Arch: "amd64"},
		GUI:       &headless,
		SinceQEMU: "10.2.0",
	})
	states := map[string]CellState{}
	for _, e := range evals {
		states[e.Key.Mode()] = e.State
	}
	if states["qemu-kvm"] != StateStale {
		t.Fatalf("qemu-kvm state = %s, want STALE", states["qemu-kvm"])
	}
	if states["thv-nitro"] != StatePass {
		t.Fatalf("thv-nitro state = %s, want PASS", states["thv-nitro"])
	}
	if states["thv-kvm"] != StateMissing {
		t.Fatalf("thv-kvm state = %s, want MISSING", states["thv-kvm"])
	}
}

func TestFromTestResultOptionANormalization(t *testing.T) {
	rec, ok := FromTestResult(imgtest.Result{
		ImageID:  "windows-server-2025-amd64",
		Spec:     image.Spec{OS: "windows", Distro: "server", Version: "2025", Arch: "amd64"},
		Backend:  vmboot.BackendTHVKVM,
		HostOS:   "windows",
		HostArch: "amd64",
		Status:   imgtest.StatusPass,
		BootSec:  12.3456,
	})
	if !ok {
		t.Fatal("expected ok")
	}
	if rec.VMM != "thv" || rec.Accel != "whpx" || rec.BootToSSHSec != 12.35 {
		t.Fatalf("got %+v", rec)
	}
}

// TestRepoBootcheckFilesValid verifies that every checked-in JSON file under
// ../bootcheck/ parses cleanly, corresponds to a registered image, and has
// canonically sorted unique keys.
func TestRepoBootcheckFilesValid(t *testing.T) {
	dir := filepath.Join("..", DefaultDir)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return
	}
	reg := all.NewRegistry(nil)
	store, err := LoadAll(dir)
	if err != nil {
		t.Fatalf("LoadAll(%s): %v", dir, err)
	}
	for id, recs := range store {
		b := reg.Lookup(id)
		if b == nil {
			t.Errorf("bootcheck file for unregistered image %q", id)
			continue
		}
		wantPath := FilePath(dir, b.Spec())
		if _, err := os.Stat(wantPath); err != nil {
			t.Errorf("expected bootcheck file at %s: %v", wantPath, err)
		}
		seen := map[Key]bool{}
		for i, r := range recs {
			k := r.Key()
			if k.VMM == "" || k.Accel == "" || k.HostOS == "" || k.HostArch == "" {
				t.Errorf("%s[%d]: incomplete key %+v", id, i, k)
			}
			if seen[k] {
				t.Errorf("%s: duplicate key %+v", id, k)
			}
			seen[k] = true
			if i > 0 && recs[i-1].Key().Compare(k) >= 0 {
				t.Errorf("%s: records not sorted canonically at index %d", id, i)
			}
		}
	}
	_ = slices.Sort[[]int]
}
