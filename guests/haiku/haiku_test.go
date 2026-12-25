// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package haiku

import (
	"testing"

	"github.com/tailscale/ostopia/qemubuild"
)

func TestParsePPM(t *testing.T) {
	raw := []byte("P6\n# QEMU screendump\n2 1\n255\n\x33\x66\x98\xff\x00\x80")
	img, err := qemubuild.ParsePPM(raw)
	if err != nil {
		t.Fatalf("ParsePPM: %v", err)
	}
	if img.W != 2 || img.H != 1 {
		t.Fatalf("size = %dx%d; want 2x1", img.W, img.H)
	}
	if got, want := img.At(0, 0), haikuBlue; got != want {
		t.Errorf("At(0,0) = %v; want %v", got, want)
	}
	if got, want := img.At(1, 0), (qemubuild.RGB{R: 255, G: 0, B: 128}); got != want {
		t.Errorf("At(1,0) = %v; want %v", got, want)
	}
	if _, err := qemubuild.ParsePPM([]byte("P3\n1 1\n255\n0 0 0")); err == nil {
		t.Error("expected error for P3 magic")
	}
	if _, err := qemubuild.ParsePPM([]byte("P6\n2 2\n255\n\x00\x00\x00")); err == nil {
		t.Error("expected error for truncated pixel data")
	}
}
