// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/tailcatimg"
	"github.com/tailscale/ostopia/vmboot"
)

func TestSanitizeConsoleLine(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"\x1bcLoading kernel...", "Loading kernel..."},
		{"/\b-\b\\\b|\bBooting [/boot/kernel/kernel]...", "Booting [/boot/kernel/kernel]..."},
		{"\x1b[1mQEMU Starting\x1b[0m\x1b[?25h", "QEMU Starting"},
		{"spinner1\rspinner2\rStarting sshd.", "Starting sshd."},
		{"\x00\x07\x0c   ", ""},
	}
	for _, tc := range cases {
		if got := sanitizeConsoleLine(tc.in); got != tc.want {
			t.Errorf("sanitizeConsoleLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBootProgressDrawAndErase(t *testing.T) {
	var buf bytes.Buffer
	bp := &bootProgress{
		w:         &buf,
		widthFn:   func() int { return 80 },
		tty:       true,
		startTime: time.Now(),
		label:     "freebsd-15.2-amd64",
		backend:   vmboot.BackendQEMU,
		phase:     "waiting for SSH...",
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	close(bp.doneCh)

	bp.appendConsoleLocked("line 1\nline 2\nline 3\n")
	bp.drawLocked()

	first := buf.String()
	if !strings.Contains(first, "freebsd-15.2-amd64 [qemu]") {
		t.Fatalf("missing header in frame:\n%s", first)
	}
	if !strings.Contains(first, "| line 3") {
		t.Fatalf("missing console line in frame:\n%s", first)
	}
	if bp.rendered != 4 {
		t.Fatalf("rendered = %d, want 4", bp.rendered)
	}

	// Second draw must move cursor up 4 lines first.
	buf.Reset()
	bp.appendConsoleLocked("line 4\n")
	bp.drawLocked()
	if !strings.HasPrefix(buf.String(), "\x1b[4A\r") {
		t.Fatalf("expected cursor-up 4 prefix, got %q", buf.String())
	}
	if bp.rendered != 5 {
		t.Fatalf("rendered = %d, want 5", bp.rendered)
	}

	// Finish(true) must move up 5 lines and erase to end of screen.
	buf.Reset()
	bp.Finish(true)
	if got := buf.String(); got != "\x1b[5A\r\x1b[J" {
		t.Fatalf("Finish(true) wrote %q, want %q", got, "\x1b[5A\r\x1b[J")
	}
}

func TestFormatOCIStatsLine(t *testing.T) {
	st := oci.LazyDiskStats{
		BlockSize:             256 << 10,
		RangeFetches:          3,
		PendingFetches:        1,
		CacheHits:             42,
		BytesFetched:          768 << 10,
		BootExtentsBytesRead:  10 << 20,
		BootExtentsTotalBytes: 18 << 20,
	}
	got := formatOCIStatsLine(st)
	want := "oci: boot-extents [██████░░░░░░] 55% (10.0/18.0 MiB) | blocks: 3 fetched (768 KiB), 1 pending, 42 hits (10.5 MiB)"
	if got != want {
		t.Fatalf("formatOCIStatsLine = %q, want %q", got, want)
	}

	st.BootExtentsBytesRead = 18 << 20
	st.BootExtentsDone = true
	gotSum := formatOCISummary(st)
	wantSum := "oci: boot-extents 18.0 MiB downloaded, blocks: 3 fetched/768 KiB, 42 hits/10.5 MiB"
	if gotSum != wantSum {
		t.Fatalf("formatOCISummary = %q, want %q", gotSum, wantSum)
	}
}

func TestFormatTailcatStatsLine(t *testing.T) {
	st := tailcatimg.ClientStats{
		BlockSize:             256 << 10,
		RangeFetches:          4,
		PendingFetches:        2,
		CacheHits:             80,
		WireBytes:             512 << 10,
		BootExtentsBytesRead:  50 << 20,
		BootExtentsTotalBytes: 100 << 20,
	}
	got := formatTailcatStatsLine(st)
	want := "tailcat: boot-extents [██████░░░░░░] 50% (50.0/100.0 MiB) | blocks: 4 fetched (512 KiB wire), 2 pending, 80 hits (20.0 MiB)"
	if got != want {
		t.Fatalf("formatTailcatStatsLine = %q, want %q", got, want)
	}

	st.BootExtentsBytesRead = 100 << 20
	st.BootExtentsFromCache = true
	st.BootExtentsDone = true
	gotCached := formatTailcatStatsLine(st)
	if !strings.Contains(gotCached, "[████████████] 100% (100.0/100.0 MiB cached)") {
		t.Fatalf("cached formatTailcatStatsLine = %q", gotCached)
	}

	gotSum := formatTailcatSummary(st)
	wantSum := "tailcat: boot-extents 100.0 MiB cached, blocks: 4 fetched/512 KiB wire, 80 hits/20.0 MiB"
	if gotSum != wantSum {
		t.Fatalf("formatTailcatSummary = %q, want %q", gotSum, wantSum)
	}
}

func TestFaultProgressTransientLine(t *testing.T) {
	var buf bytes.Buffer
	fp := &faultProgress{
		w:       &buf,
		widthFn: func() int { return 100 },
		tty:     true,
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	close(fp.doneCh)

	// Simulate an active line followed by idle timeout and Stop cleanup.
	fp.visible = true
	fp.Stop()
	if got := buf.String(); got != "\r\x1b[K" {
		t.Fatalf("Stop() wrote %q, want %q", got, "\r\x1b[K")
	}
	if fp.visible {
		t.Fatal("expected visible=false after Stop")
	}
}
