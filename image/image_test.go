// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package image

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSpecIDAndParse(t *testing.T) {
	cases := []struct {
		id   string
		want Spec
	}{
		{"linux-ubuntu-24.04-amd64", Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}},
		{"linux-ubuntu-26.04-arm64", Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "arm64"}},
		{"linux-ubuntu-26.04-s390x", Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "s390x"}},
		{"windows-server-2025-amd64", Spec{OS: "windows", Distro: "server", Version: "2025", Arch: "amd64"}},
		{"freebsd-15.0-amd64", Spec{OS: "freebsd", Version: "15.0", Arch: "amd64"}},
		{"openbsd-8.0-arm64", Spec{OS: "openbsd", Version: "8.0", Arch: "arm64"}},
		{"plan9-9legacy-386", Spec{OS: "plan9", Distro: "9legacy", Arch: "386"}},
		{"plan9-9front-amd64", Spec{OS: "plan9", Distro: "9front", Arch: "amd64"}},
		{"haiku-r1beta6-amd64", Spec{OS: "haiku", Version: "r1beta6", Arch: "amd64"}},
		{"linux-arch-rolling-amd64", Spec{OS: "linux", Distro: "arch", Version: "rolling", Arch: "amd64"}},
		{"linux-debian-desktop-13-amd64", Spec{OS: "linux", Distro: "debian-desktop", Version: "13", Arch: "amd64"}},
		{"linux-ubuntu-desktop-26.04-arm64", Spec{OS: "linux", Distro: "ubuntu-desktop", Version: "26.04", Arch: "arm64"}},
	}
	for _, tc := range cases {
		if got := tc.want.ID(); got != tc.id {
			t.Errorf("%+v.ID() = %q, want %q", tc.want, got, tc.id)
		}
		parsed, err := ParseSpec(tc.id)
		if err != nil {
			t.Errorf("ParseSpec(%q): %v", tc.id, err)
			continue
		}
		if parsed != tc.want {
			t.Errorf("ParseSpec(%q) = %+v, want %+v", tc.id, parsed, tc.want)
		}
	}

	for _, bad := range []string{"", "linux", "linux-ubuntu-24.04-mips", "a-b-c-d-amd64"} {
		if _, err := ParseSpec(bad); err == nil {
			t.Errorf("ParseSpec(%q) succeeded, want error", bad)
		}
	}
}

func TestSpecMatches(t *testing.T) {
	s := Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "arm64"}
	if !s.Matches(Filter{OS: "linux", Arch: "arm64"}) {
		t.Fatal("expected match")
	}
	if s.Matches(Filter{OS: "linux", Arch: "amd64"}) {
		t.Fatal("expected arch mismatch")
	}
}

func TestResolveVersionLocal(t *testing.T) {
	root := t.TempDir()
	spec := Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}

	mkVer := func(ver string, m Manifest, files ...string) {
		t.Helper()
		dir := filepath.Join(root, spec.ID(), ver)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := m.WriteFile(filepath.Join(dir, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}

	mkVer("2026-12-01T000000Z-aaaaaaaaaa", Manifest{
		Schema: 1, ID: spec.ID(), OS: spec.OS, Distro: spec.Distro, OSVersion: spec.Version, Arch: spec.Arch,
		DiskFile: "disk.qcow2", KernelFile: "kernel", Channel: ChannelStable, Version: "2026-12-01T000000Z-aaaaaaaaaa",
	}, "disk.qcow2", "kernel")

	mkVer("2026-12-02T000000Z-bbbbbbbbbb-unstable", Manifest{
		Schema: 1, ID: spec.ID(), OS: spec.OS, Distro: spec.Distro, OSVersion: spec.Version, Arch: spec.Arch,
		DiskFile: "disk.qcow2", KernelFile: "kernel", EFIKernelFile: "kernel.efi", Channel: ChannelUnstable, Version: "2026-12-02T000000Z-bbbbbbbbbb-unstable",
	}, "disk.qcow2", "kernel", "kernel.efi")

	// Channel mismatch must be skipped.
	mkVer("2026-12-03T000000Z-cccccccccc", Manifest{
		Schema: 1, ID: spec.ID(), OS: spec.OS, DiskFile: "disk.qcow2", Channel: ChannelUnstable, Version: "2026-12-03T000000Z-cccccccccc",
	}, "disk.qcow2")

	img, err := ResolveVersion(root, spec, VersionStable)
	if err != nil {
		t.Fatalf("ResolveVersion(stable): %v", err)
	}
	if img.Manifest.Version != "2026-12-01T000000Z-aaaaaaaaaa" {
		t.Fatalf("got %q", img.Manifest.Version)
	}

	img, err = ResolveVersion(root, spec, VersionUnstable)
	if err != nil {
		t.Fatalf("ResolveVersion(unstable): %v", err)
	}
	if img.EFIKernel == "" {
		t.Fatal("expected EFIKernel")
	}

	if _, err := ResolveVersion(root, Spec{OS: "freebsd", Version: "15.0", Arch: "arm64"}, VersionStable); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("want ErrImageNotFound, got %v", err)
	}
}
