// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"testing"

	"github.com/tailscale/ostopia/guests/all"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
)

func TestBuildWebCatalogFilteringAndEmulation(t *testing.T) {
	reg := all.NewRegistry(nil)

	// Simulate an Apple Silicon (arm64) Mac host where arm64 is native (HVF)
	// and all other architectures require TCG emulation.
	arm64Items := buildWebCatalog(reg, "", oci.DefaultRepoPrefix, image.VersionStable, true, "arm64", func(arch string) bool {
		return arch != "arm64"
	})
	byID := make(map[string]webCatalogItem, len(arm64Items))
	for _, it := range arm64Items {
		byID[it.ID] = it
	}

	// Ubuntu 26.04 has a native arm64 image, so amd64 must be hidden, while
	// exotic s390x must still be shown and marked emulated.
	if it, ok := byID["linux-ubuntu-26.04-arm64"]; !ok || it.Emulated {
		t.Errorf("expected native linux-ubuntu-26.04-arm64, got ok=%v emulated=%v", ok, it.Emulated)
	}
	if _, ok := byID["linux-ubuntu-26.04-amd64"]; ok {
		t.Errorf("expected foreign paired linux-ubuntu-26.04-amd64 to be filtered out on arm64 host")
	}
	if it, ok := byID["linux-ubuntu-26.04-s390x"]; !ok || !it.Emulated || it.HasDisplay {
		t.Errorf("expected emulated linux-ubuntu-26.04-s390x (no display), got %+v (ok=%v)", it, ok)
	}

	// Plan 9 386 and amd64-only OSes (like Haiku) have no arm64 variant, so
	// they must be shown, marked emulated, and flagged as desktop.
	if it, ok := byID["plan9-9legacy-386"]; !ok || !it.Emulated || !it.Desktop {
		t.Errorf("expected emulated desktop plan9-9legacy-386, got %+v (ok=%v)", it, ok)
	}
	if it, ok := byID["plan9-9front-arm64"]; !ok || it.Emulated || it.Desktop {
		t.Errorf("expected native non-desktop plan9-9front-arm64, got %+v (ok=%v)", it, ok)
	}
	if _, ok := byID["plan9-9front-amd64"]; ok {
		t.Errorf("expected foreign paired plan9-9front-amd64 to be filtered out on arm64 host")
	}
	if it, ok := byID["haiku-r1beta6-amd64"]; !ok || !it.Emulated || !it.Desktop {
		t.Errorf("expected emulated desktop haiku-r1beta6-amd64, got %+v (ok=%v)", it, ok)
	}

	// Desktop variants must have Desktop=true and HasDisplay=true, and hide amd64 on arm64 host.
	if it, ok := byID["linux-debian-desktop-13-arm64"]; !ok || !it.Desktop || it.Emulated || !it.HasDisplay {
		t.Errorf("expected native desktop linux-debian-desktop-13-arm64, got %+v (ok=%v)", it, ok)
	}
	if _, ok := byID["linux-debian-desktop-13-amd64"]; ok {
		t.Errorf("expected foreign paired linux-debian-desktop-13-amd64 to be filtered out on arm64 host")
	}

	// Proprietary images (Windows, AIX) without local builds must be omitted.
	if _, ok := byID["windows-server-2025-amd64"]; ok {
		t.Errorf("expected proprietary windows-server-2025-amd64 without local build to be omitted")
	}
	if _, ok := byID["aix-7.3-ppc64"]; ok {
		t.Errorf("expected caller-supplied aix-7.3-ppc64 without local build to be omitted")
	}

	// On an amd64 host, amd64 must be kept and arm64 hidden where both exist.
	amd64Items := buildWebCatalog(reg, "", oci.DefaultRepoPrefix, image.VersionStable, true, "amd64", func(arch string) bool {
		return arch != "amd64" && arch != "386"
	})
	amdByID := make(map[string]webCatalogItem, len(amd64Items))
	for _, it := range amd64Items {
		amdByID[it.ID] = it
	}
	if it, ok := amdByID["linux-ubuntu-26.04-amd64"]; !ok || it.Emulated {
		t.Errorf("expected native linux-ubuntu-26.04-amd64 on amd64 host, got %+v (ok=%v)", it, ok)
	}
	if _, ok := amdByID["linux-ubuntu-26.04-arm64"]; ok {
		t.Errorf("expected foreign paired linux-ubuntu-26.04-arm64 to be filtered out on amd64 host")
	}
}

func TestResolveWebOCIRefFallbackToUnstable(t *testing.T) {
	spec := image.Spec{OS: "linux", Distro: "ubuntu-desktop", Version: "26.10", Arch: "arm64"}
	stableRef := "ghcr.io/tailscale/ostopia/ubuntu-desktop:26.10-arm64"
	unstableRef := "ghcr.io/tailscale/ostopia/ubuntu-desktop:26.10-unstable-arm64"

	// Prefers stable when present.
	got, ch, err := resolveWebOCIRef(context.Background(), oci.DefaultRepoPrefix, spec, image.VersionStable, func(_ context.Context, ref string) (bool, error) {
		return ref == stableRef || ref == unstableRef, nil
	})
	if err != nil || got != stableRef || ch != image.ChannelStable {
		t.Fatalf("stable present: got (%q, %q, %v), want (%q, stable, nil)", got, ch, err, stableRef)
	}

	// Falls back to unstable when stable is missing.
	got, ch, err = resolveWebOCIRef(context.Background(), oci.DefaultRepoPrefix, spec, image.VersionStable, func(_ context.Context, ref string) (bool, error) {
		return ref == unstableRef, nil
	})
	if err != nil || got != unstableRef || ch != image.ChannelUnstable {
		t.Fatalf("unstable fallback: got (%q, %q, %v), want (%q, unstable, nil)", got, ch, err, unstableRef)
	}

	// Returns an error when neither exists.
	if _, _, err := resolveWebOCIRef(context.Background(), oci.DefaultRepoPrefix, spec, image.VersionStable, func(_ context.Context, _ string) (bool, error) {
		return false, nil
	}); err == nil {
		t.Fatalf("expected error when neither stable nor unstable exists")
	}
}
