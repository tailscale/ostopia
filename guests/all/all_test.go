// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package all

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
)

func TestAllBuildersRegisterAliasesAndGraphs(t *testing.T) {
	r := NewRegistry(nil)
	wantIDs := []string{
		"aix-7.3-ppc64",
		"android-aosp-8.1-amd64",
		"android-aosp-8.1-arm64",
		"android-aosp-11-amd64",
		"android-aosp-11-arm64",
		"android-aosp-12-amd64",
		"android-aosp-12-arm64",
		"android-aosp-13-amd64",
		"android-aosp-13-arm64",
		"android-aosp-14-amd64",
		"android-aosp-14-arm64",
		"android-aosp-15-amd64",
		"android-aosp-15-arm64",
		"android-aosp-16-amd64",
		"android-aosp-16-arm64",
		"android-aosp-17-amd64",
		"android-aosp-17-arm64",
		"android-blissos-20.2-amd64",
		"dragonfly-6.4.2-amd64",
		"freebsd-15.2-amd64",
		"freebsd-15.2-arm64",
		"freebsd-opnsense-26.7-amd64",
		"freedos-1.4-386",
		"fuchsia-34-amd64",
		"fuchsia-34-arm64",
		"haiku-r1beta6-amd64",
		"hurd-debian-2025-amd64",
		"illumos-omnios-r151060-amd64",
		"inferno-4e-386",
		"linux-alpine-3.25-amd64",
		"linux-alpine-3.25-arm64",
		"linux-amazonlinux-2023-amd64",
		"linux-amazonlinux-2023-arm64",
		"linux-amazonlinux-2027-amd64",
		"linux-amazonlinux-2027-arm64",
		"linux-arch-rolling-amd64",
		"linux-arch-rolling-arm64",
		"linux-chimera-rolling-amd64",
		"linux-chimera-rolling-arm64",
		"linux-debian-12-386",
		"linux-debian-12-amd64",
		"linux-debian-12-arm64",
		"linux-debian-13-amd64",
		"linux-debian-13-arm64",
		"linux-debian-13-riscv64",
		"linux-debian-14-amd64",
		"linux-debian-14-arm64",
		"linux-debian-desktop-12-amd64",
		"linux-debian-desktop-12-arm64",
		"linux-debian-desktop-13-amd64",
		"linux-debian-desktop-13-arm64",
		"linux-debian-desktop-14-amd64",
		"linux-debian-desktop-14-arm64",
		"linux-debian-softfloat-12-386",
		"linux-fedora-45-amd64",
		"linux-fedora-45-arm64",
		"linux-flatcar-rolling-amd64",
		"linux-flatcar-rolling-arm64",
		"linux-gentoo-rolling-amd64",
		"linux-gentoo-rolling-arm64",
		"linux-guix-1.5.0-amd64",
		"linux-guix-1.5.0-arm64",
		"linux-nixos-26.11-amd64",
		"linux-nixos-26.11-arm64",
		"linux-opensuse-16.1-amd64",
		"linux-opensuse-16.1-arm64",
		"linux-opensuse-tumbleweed-amd64",
		"linux-opensuse-tumbleweed-arm64",
		"linux-openwrt-25.12-amd64",
		"linux-openwrt-25.12-arm64",
		"linux-rocky-8-amd64",
		"linux-rocky-8-arm64",
		"linux-rocky-9-amd64",
		"linux-rocky-9-arm64",
		"linux-rocky-10-amd64",
		"linux-rocky-10-arm64",
		"linux-ubuntu-22.04-amd64",
		"linux-ubuntu-22.04-arm64",
		"linux-ubuntu-24.04-amd64",
		"linux-ubuntu-24.04-arm64",
		"linux-ubuntu-26.04-amd64",
		"linux-ubuntu-26.04-arm64",
		"linux-ubuntu-26.04-s390x",
		"linux-ubuntu-desktop-26.04-amd64",
		"linux-ubuntu-desktop-26.04-arm64",
		"linux-ubuntu-desktop-26.10-amd64",
		"linux-ubuntu-desktop-26.10-arm64",
		"linux-void-rolling-amd64",
		"linux-void-rolling-arm64",
		"linux-void-musl-rolling-amd64",
		"linux-void-musl-rolling-arm64",
		"macos-15-arm64",
		"macos-26-arm64",
		"macos-27-arm64",
		"netbsd-11.1-amd64",
		"netbsd-11.1-arm64",
		"nuttx-13.1.1-amd64",
		"openbsd-8.0-amd64",
		"openbsd-8.0-arm64",
		"plan9-9front-amd64",
		"plan9-9front-arm64",
		"plan9-9legacy-386",
		"reactos-0.4.17-386",
		"reactos-0.4.17-amd64",
		"redox-0.9.0-amd64",
		"redox-desktop-0.9.0-amd64",
		"serenity-rolling-amd64",
		"windows-client-10-amd64",
		"windows-client-11-amd64",
		"windows-client-11-arm64",
		"windows-ltsc-11-arm64",
		"windows-server-2022-amd64",
		"windows-server-2025-amd64",
		"xnulinux-2026.12-arm64",
	}

	gotIDs := r.IDs()
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("registered %d builders (%v), want %d (%v)", len(gotIDs), gotIDs, len(wantIDs), wantIDs)
	}

	// Verify key short aliases resolve cleanly.
	aliasChecks := map[string]string{
		"ubuntu":                   "linux-ubuntu-26.04-amd64",
		"ubuntu-22.04":             "linux-ubuntu-22.04-amd64",
		"ubuntu-22.04-arm64":       "linux-ubuntu-22.04-arm64",
		"ubuntu-jammy":             "linux-ubuntu-22.04-amd64",
		"ubuntu-24.04":             "linux-ubuntu-24.04-amd64",
		"ubuntu-26.04":             "linux-ubuntu-26.04-amd64",
		"ubuntu-arm64":             "linux-ubuntu-26.04-arm64",
		"ubuntu-desktop":           "linux-ubuntu-desktop-26.04-amd64",
		"ubuntu-desktop-arm64":     "linux-ubuntu-desktop-26.04-arm64",
		"ubuntu-desktop-stonking":  "linux-ubuntu-desktop-26.10-amd64",
		"debian":                   "linux-debian-13-amd64",
		"debian-arm64":             "linux-debian-13-arm64",
		"debian-riscv64":           "linux-debian-13-riscv64",
		"debian-13-riscv64":        "linux-debian-13-riscv64",
		"debian-oldstable":         "linux-debian-12-amd64",
		"debian-bookworm-arm64":    "linux-debian-12-arm64",
		"debian-386":               "linux-debian-12-386",
		"debian-12-386":            "linux-debian-12-386",
		"debian-softfloat":         "linux-debian-softfloat-12-386",
		"debian-i686":              "linux-debian-softfloat-12-386",
		"debian-stable":            "linux-debian-13-amd64",
		"debian-trixie":            "linux-debian-13-amd64",
		"debian-testing":           "linux-debian-14-amd64",
		"debian-forky-arm64":       "linux-debian-14-arm64",
		"debian-desktop":           "linux-debian-desktop-13-amd64",
		"debian-desktop-arm64":     "linux-debian-desktop-13-arm64",
		"debian-desktop-oldstable": "linux-debian-desktop-12-amd64",
		"debian-desktop-testing":   "linux-debian-desktop-14-amd64",
		"alpine":                   "linux-alpine-3.25-amd64",
		"alpine-arm64":             "linux-alpine-3.25-arm64",
		"amazonlinux":              "linux-amazonlinux-2023-amd64",
		"al2023":                   "linux-amazonlinux-2023-amd64",
		"al2023-arm64":             "linux-amazonlinux-2023-arm64",
		"al2027":                   "linux-amazonlinux-2027-amd64",
		"al2027-arm64":             "linux-amazonlinux-2027-arm64",
		"fedora-arm64":             "linux-fedora-45-arm64",
		"flatcar":                  "linux-flatcar-rolling-amd64",
		"flatcar-arm64":            "linux-flatcar-rolling-arm64",
		"gentoo":                   "linux-gentoo-rolling-amd64",
		"gentoo-arm64":             "linux-gentoo-rolling-arm64",
		"opensuse":                 "linux-opensuse-16.1-amd64",
		"opensuse-arm64":           "linux-opensuse-16.1-arm64",
		"tumbleweed":               "linux-opensuse-tumbleweed-amd64",
		"tumbleweed-arm64":         "linux-opensuse-tumbleweed-arm64",
		"guix":                     "linux-guix-1.5.0-amd64",
		"guix-arm64":               "linux-guix-1.5.0-arm64",
		"rocky":                    "linux-rocky-10-amd64",
		"rocky-arm64":              "linux-rocky-10-arm64",
		"rocky-9":                  "linux-rocky-9-amd64",
		"rocky-9-arm64":            "linux-rocky-9-arm64",
		"rocky-10":                 "linux-rocky-10-amd64",
		"rocky-10-arm64":           "linux-rocky-10-arm64",
		"nixos-arm64":              "linux-nixos-26.11-arm64",
		"void-arm64":               "linux-void-rolling-arm64",
		"void-musl":                "linux-void-musl-rolling-amd64",
		"void-musl-arm64":          "linux-void-musl-rolling-arm64",
		"chimera":                  "linux-chimera-rolling-amd64",
		"chimera-arm64":            "linux-chimera-rolling-arm64",
		"openwrt-arm64":            "linux-openwrt-25.12-arm64",
		"freebsd-arm64":            "freebsd-15.2-arm64",
		"opnsense":                 "freebsd-opnsense-26.7-amd64",
		"netbsd-arm64":             "netbsd-11.1-arm64",
		"openbsd-arm64":            "openbsd-8.0-arm64",
		"dragonfly":                "dragonfly-6.4.2-amd64",
		"windows":                  "windows-server-2022-amd64",
		"windows-2025":             "windows-server-2025-amd64",
		"windows-10":               "windows-client-10-amd64",
		"windows-11":               "windows-client-11-arm64",
		"windows-ltsc":             "windows-ltsc-11-arm64",
		"macos":                    "macos-26-arm64",
		"macos-tahoe":              "macos-26-arm64",
		"macos-sequoia":            "macos-15-arm64",
		"macos-27":                 "macos-27-arm64",
		"macos-golden-gate":        "macos-27-arm64",
		"golden-gate":              "macos-27-arm64",
		"linux-s390x":              "linux-ubuntu-26.04-s390x",
		"9front":                   "plan9-9front-amd64",
		"xnulinux":                 "xnulinux-2026.12-arm64",
		"puredarwin":               "xnulinux-2026.12-arm64",
		"plan9":                    "plan9-9legacy-386",
		"netbsd":                   "netbsd-11.1-amd64",
		"hurd":                     "hurd-debian-2025-amd64",
		"inferno":                  "inferno-4e-386",
		"inferno-4e":               "inferno-4e-386",
		"nuttx":                    "nuttx-13.1.1-amd64",
		"reactos":                  "reactos-0.4.17-386",
		"reactos-amd64":            "reactos-0.4.17-amd64",
		"freedos":                  "freedos-1.4-386",
		"redox":                    "redox-0.9.0-amd64",
		"redox-desktop":            "redox-desktop-0.9.0-amd64",
		"serenity":                 "serenity-rolling-amd64",
		"fuchsia":                  "fuchsia-34-amd64",
		"fuchsia-arm64":            "fuchsia-34-arm64",
		"android-8.1":              "android-aosp-8.1-amd64",
		"android-8.1-arm64":        "android-aosp-8.1-arm64",
		"android-11":               "android-aosp-11-amd64",
		"android-11-arm64":         "android-aosp-11-arm64",
		"android-12":               "android-aosp-12-amd64",
		"android-12-arm64":         "android-aosp-12-arm64",
		"android-13":               "android-aosp-13-amd64",
		"android-13-arm64":         "android-aosp-13-arm64",
		"android-14":               "android-aosp-14-amd64",
		"android-14-arm64":         "android-aosp-14-arm64",
		"android-15":               "android-aosp-15-amd64",
		"android-15-arm64":         "android-aosp-15-arm64",
		"android-16":               "android-aosp-16-amd64",
		"android-16-arm64":         "android-aosp-16-arm64",
		"android-17":               "android-aosp-17-amd64",
		"android-17-arm64":         "android-aosp-17-arm64",
		"android-aosp":             "android-aosp-17-amd64",
		"android-aosp-arm64":       "android-aosp-17-arm64",
		"android-arm64":            "android-aosp-17-arm64",
		"aix":                      "aix-7.3-ppc64",
	}
	for alias, wantID := range aliasChecks {
		b := r.Lookup(alias)
		if b == nil || b.Spec().ID() != wantID {
			t.Errorf("Lookup(%q) = %v, want %q", alias, b, wantID)
		}
	}

	// Verify filtering by arch.
	if got := r.Matching(image.Filter{OS: "linux", Distro: "ubuntu", Arch: "arm64"}); len(got) != 3 {
		t.Fatalf("Matching(linux/ubuntu/arm64) = %d, want 3", len(got))
	}

	cfg, err := (ostopia.Config{
		OutputRoot: filepath.Join(t.TempDir(), "output"),
		CacheRoot:  filepath.Join(t.TempDir(), "cache"),
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range wantIDs {
		builder := r.Lookup(id)
		if builder == nil {
			t.Fatalf("missing builder %q", id)
		}
		if _, err := image.ParseSpec(id); err != nil {
			t.Errorf("ParseSpec(%q): %v", id, err)
		}
		b := buildy.New()
		if err := builder.Register(b, cfg); err != nil {
			t.Fatalf("builder %q Register: %v", id, err)
		}
		for _, target := range []string{"build", "push"} {
			if b.Lookup(target) == nil {
				t.Errorf("builder %q missing standard target %q", id, target)
			}
		}
		var buf bytes.Buffer
		if err := b.PrintGraph(&buf, []string{"push"}, true); err != nil {
			t.Errorf("builder %q PrintGraph(push): %v", id, err)
		}
	}
}
