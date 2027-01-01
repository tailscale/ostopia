// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package macos

import (
	"testing"

	"github.com/tailscale/tb/tartoci"
)

func TestRewriteDiskFormatRaw(t *testing.T) {
	in := []byte(`{"diskFormat":"asif","arch":"arm64","os":"darwin","cpuCount":4,"memorySize":8589934592,"version":1}`)
	out, err := rewriteDiskFormatRaw(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := tartoci.ParseConfig(out)
	if err != nil {
		t.Fatalf("ParseConfig(rewritten): %v", err)
	}
	if cfg.DiskFormat != "raw" {
		t.Errorf("DiskFormat = %q, want raw", cfg.DiskFormat)
	}
	if cfg.OS != "darwin" || cfg.Arch != "arm64" || cfg.CPUCount != 4 || cfg.MemorySize != 8589934592 {
		t.Errorf("unexpected parsed config fields: %+v", cfg)
	}
}

func TestASIFProgressRoundTrip(t *testing.T) {
	digest := "sha256:c0d35e8553bbf76548ee27eaf7399b87520ce9774c21d1872cfac3c41dee79f6"
	want := map[int]bool{0: true, 7: true, 75: true}
	raw := formatASIFProgress(digest, want)

	got, ok := parseASIFProgress(raw, digest)
	if !ok {
		t.Fatal("parseASIFProgress returned ok=false")
	}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing chunk %d", k)
		}
	}
	if _, ok := parseASIFProgress(raw, "sha256:other"); ok {
		t.Error("parseASIFProgress accepted mismatched digest")
	}
}
