// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckReadmeCounts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "README.md")

	good := "OStopia currently includes definitions for 69 guest images, 52 of which are pre-built."
	if err := os.WriteFile(path, []byte(good), 0644); err != nil {
		t.Fatal(err)
	}
	if err := checkReadmeCounts(path, stats{Registered: 69, Published: 52}); err != nil {
		t.Errorf("checkReadmeCounts on correct README: %v", err)
	}

	if err := checkReadmeCounts(path, stats{Registered: 72, Published: 45}); err == nil {
		t.Error("checkReadmeCounts on stale counts: want error, got nil")
	}

	noSentence := "Nothing about images here."
	if err := os.WriteFile(path, []byte(noSentence), 0644); err != nil {
		t.Fatal(err)
	}
	if err := checkReadmeCounts(path, stats{Registered: 69, Published: 52}); err == nil {
		t.Error("checkReadmeCounts without count sentence: want error, got nil")
	}
}
