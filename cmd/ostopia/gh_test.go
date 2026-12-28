// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tailscale/ostopia/guests/all"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
)

func TestSelectPublicGHCRSpecsExcludesProprietary(t *testing.T) {
	reg := all.NewRegistry(nil)
	specs := selectPublicGHCRSpecs(reg, image.Filter{})
	for _, s := range specs {
		if s.OS == "windows" || s.OS == "aix" {
			t.Errorf("proprietary/caller-supplied image %s should be excluded", s.ID())
		}
	}
	if len(specs) == 0 {
		t.Fatal("expected non-empty public GHCR spec list")
	}
}

func TestFindMissingGHCRBuilds(t *testing.T) {
	specs := []image.Spec{
		{OS: "linux", Distro: "alpine", Version: "3.25", Arch: "amd64"},
		{OS: "linux", Distro: "alpine", Version: "3.25", Arch: "arm64"},
		{OS: "linux", Distro: "ubuntu-desktop", Version: "26.10", Arch: "arm64"},
	}

	// Simulate: alpine amd64 has stable, alpine arm64 has unstable, ubuntu-desktop has neither.
	existing := map[string]bool{
		"ghcr.io/tailscale/ostopia/alpine:3.25-amd64":          true,
		"ghcr.io/tailscale/ostopia/alpine:3.25-unstable-arm64": true,
	}
	missing, present, err := findMissingGHCRBuilds(context.Background(), specs, oci.DefaultRepoPrefix, func(ctx context.Context, ref string) (bool, error) {
		return existing[ref], nil
	})
	if err != nil {
		t.Fatalf("findMissingGHCRBuilds: %v", err)
	}

	wantMissing := []string{"linux-ubuntu-desktop-26.10-arm64"}
	var gotMissing []string
	for _, s := range missing {
		gotMissing = append(gotMissing, s.ID())
	}
	if !slices.Equal(gotMissing, wantMissing) {
		t.Errorf("missing = %v, want %v", gotMissing, wantMissing)
	}

	wantPresent := []string{"linux-alpine-3.25-amd64", "linux-alpine-3.25-arm64"}
	var gotPresent []string
	for _, s := range present {
		gotPresent = append(gotPresent, s.ID())
	}
	if !slices.Equal(gotPresent, wantPresent) {
		t.Errorf("present = %v, want %v", gotPresent, wantPresent)
	}
}

// TestWorkflowImageChoicesMatchRegistry verifies that both workflow_dispatch
// image choice lists stay in sync with the registered public GHCR images.
func TestWorkflowImageChoicesMatchRegistry(t *testing.T) {
	reg := all.NewRegistry(nil)
	specs := selectPublicGHCRSpecs(reg, image.Filter{})
	want := make([]string, len(specs))
	for i, s := range specs {
		want[i] = s.ID()
	}
	slices.Sort(want)

	for _, wf := range []struct {
		file     string
		allowAll bool
	}{
		{"build-image.yml", false},
		{"promote-image.yml", true},
	} {
		path := filepath.Join("..", "..", ".github", "workflows", wf.file)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		got := parseWorkflowImageOptions(string(b))
		if wf.allowAll {
			got = slices.DeleteFunc(got, func(s string) bool { return s == "all" })
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			var missing, extra []string
			for _, id := range want {
				if !slices.Contains(got, id) {
					missing = append(missing, id)
				}
			}
			for _, id := range got {
				if !slices.Contains(want, id) {
					extra = append(extra, id)
				}
			}
			t.Errorf("%s image options out of sync with public GHCR registry: missing=%v extra=%v", wf.file, missing, extra)
		}
	}
}

// parseWorkflowImageOptions extracts the list items under inputs.image.options
// from a GitHub Actions workflow YAML file.
func parseWorkflowImageOptions(yaml string) []string {
	var out []string
	inImage := false
	inOptions := false
	for line := range strings.SplitSeq(yaml, "\n") {
		if strings.HasPrefix(line, "      image:") {
			inImage = true
			continue
		}
		if inImage && !inOptions {
			if strings.HasPrefix(line, "        options:") {
				inOptions = true
				continue
			}
			if len(line) > 0 && !strings.HasPrefix(line, "        ") {
				inImage = false
			}
			continue
		}
		if inOptions {
			if rest, ok := strings.CutPrefix(line, "          - "); ok {
				out = append(out, strings.TrimSpace(rest))
			} else if strings.TrimSpace(line) != "" {
				break
			}
		}
	}
	return out
}
