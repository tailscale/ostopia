// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package hurd

import (
	"strings"
	"testing"
)

func TestPatchGrubCfg(t *testing.T) {
	in := `
set timeout=5
menuentry 'Debian GNU/Hurd' {
	multiboot	/boot/gnumach-1.8-amd64-up.gz root=part:1:device:wd0
}
`
	got := patchGrubCfg(in)
	if !strings.Contains(got, "set timeout=0") {
		t.Errorf("expected timeout=0 in:\n%s", got)
	}
	if !strings.Contains(got, "root=part:1:device:wd0 console=com0") {
		t.Errorf("expected console=com0 appended in:\n%s", got)
	}
	// Patching twice must be idempotent.
	if got2 := patchGrubCfg(got); got2 != got {
		t.Errorf("patchGrubCfg not idempotent:\n%s\nvs\n%s", got2, got)
	}
}
