// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tailscale/ostopia/vmboot"
)

func TestFormatTable(t *testing.T) {
	var buf bytes.Buffer
	FormatTable(&buf, []Result{{
		ImageID: "hurd-debian-2025-amd64",
		Backend: vmboot.BackendQEMU,
		Status:  StatusPass,
		Uname:   "GNU-Mach 1.8",
	}})
	if !strings.Contains(buf.String(), "hurd-debian-2025-amd64") || !strings.Contains(buf.String(), "PASS") {
		t.Fatalf("unexpected table:\n%s", buf.String())
	}
}
