// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package qemubuild

import (
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"
)

func TestParsePPM(t *testing.T) {
	raw := []byte("P6\n# comment\n2 1\n255\n\x01\x02\x03\xff\x80\x00")
	img, err := ParsePPM(raw)
	if err != nil {
		t.Fatalf("ParsePPM: %v", err)
	}
	if img.W != 2 || img.H != 1 {
		t.Fatalf("got %dx%d, want 2x1", img.W, img.H)
	}
	if got := img.At(0, 0); got != (RGB{1, 2, 3}) {
		t.Fatalf("(0,0) = %+v", got)
	}
	if got := img.At(1, 0); got != (RGB{255, 128, 0}) {
		t.Fatalf("(1,0) = %+v", got)
	}
	if !img.At(1, 0).Near(RGB{250, 125, 5}, 5) {
		t.Fatal("expected Near to be true within tolerance")
	}
}

func TestSerialConsoleExpect(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	sc := NewSerialConsole(c1, nil)
	go func() {
		_, _ = io.WriteString(c2, "booting kernel...\nlogin: ")
		buf := make([]byte, 32)
		n, _ := c2.Read(buf)
		if string(buf[:n]) == "root\n" {
			_, _ = io.WriteString(c2, "# ")
		}
	}()

	if _, err := sc.Expect("login:", 2*time.Second); err != nil {
		t.Fatalf("Expect login: %v", err)
	}
	if err := sc.SendLine("root"); err != nil {
		t.Fatalf("SendLine: %v", err)
	}
	if _, err := sc.Expect("# ", 2*time.Second); err != nil {
		t.Fatalf("Expect prompt: %v", err)
	}
}

func TestFreeTCPPortAndEphemeralKey(t *testing.T) {
	p, err := FreeTCPPort()
	if err != nil || p <= 0 {
		t.Fatalf("FreeTCPPort = (%d, %v)", p, err)
	}
	signer, pub, err := EphemeralSSHKey()
	if err != nil || signer == nil || pub == "" {
		t.Fatalf("EphemeralSSHKey = (%v, %q, %v)", signer, pub, err)
	}
}

func TestLineLogWriter(t *testing.T) {
	var got []string
	lw := &lineLogWriter{
		logf: func(format string, args ...any) {
			got = append(got, fmt.Sprintf(format, args...))
		},
	}
	_, _ = io.WriteString(lw, "first ")
	if len(got) != 0 {
		t.Fatalf("flushed partial line too early: %v", got)
	}
	_, _ = io.WriteString(lw, "line\r\nsecond\ntrailing")
	wantBeforeFlush := []string{"    first line", "    second"}
	if !slices.Equal(got, wantBeforeFlush) {
		t.Fatalf("before flush = %q, want %q", got, wantBeforeFlush)
	}
	lw.Flush()
	wantAfterFlush := []string{"    first line", "    second", "    trailing"}
	if !slices.Equal(got, wantAfterFlush) {
		t.Fatalf("after flush = %q, want %q", got, wantAfterFlush)
	}
}
