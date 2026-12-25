// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strings"
	"testing"
)

func makeTestCPIO(entries []struct{ name, body string }) []byte {
	var b bytes.Buffer
	writeEntry := func(name, body string) {
		nameNul := name + "\x00"
		fmt.Fprintf(&b, "%s%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
			cpioNewcMagic,
			1, 0o100755, 0, 0, 1, 0,
			len(body),
			0, 0, 0, 0,
			len(nameNul),
			0,
		)
		b.WriteString(nameNul)
		writePad4(&b, cpioHeaderSize+len(nameNul))
		b.WriteString(body)
		writePad4(&b, len(body))
	}
	for _, e := range entries {
		writeEntry(e.name, e.body)
	}
	writeEntry(cpioTrailerName, "")
	return b.Bytes()
}

func parseTestCPIO(t *testing.T, data []byte) map[string]string {
	t.Helper()
	got := make(map[string]string)
	off := 0
	for {
		if off+cpioHeaderSize > len(data) {
			t.Fatalf("truncated header at %d", off)
		}
		hdr := data[off : off+cpioHeaderSize]
		fsize, err := parseCPIOHex(hdr[54:62])
		if err != nil {
			t.Fatal(err)
		}
		nsize, err := parseCPIOHex(hdr[94:102])
		if err != nil {
			t.Fatal(err)
		}
		nameStart := off + cpioHeaderSize
		name := strings.TrimSuffix(string(data[nameStart:nameStart+nsize]), "\x00")
		dataStart := align4(nameStart + nsize)
		body := string(data[dataStart : dataStart+fsize])
		off = align4(dataStart + fsize)
		if name == cpioTrailerName {
			break
		}
		got[name] = body
	}
	return got
}

func TestPatchInitrdBytes(t *testing.T) {
	cpioData := makeTestCPIO([]struct{ name, body string }{
		{"init", "#!/bin/sh\nif [ ! \"$ROOT\" ] || ! try_mount ro \"$ROOT\" /mnt; then\n\ttrue\nfi\n\texec ${SWITCH:-switch_root} $MODE_BASE /init\n"},
		{"scripts/2-mount", "\t\t\t[ -f $_img ] && mount $_img /android\n"},
		{"other", "unchanged"},
	})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(cpioData)
	_ = zw.Close()
	// Append NUL block padding as OTA payload extraction produces.
	gz.Write(make([]byte, 512))

	patchedGZ, err := patchInitrdBytes(gz.Bytes())
	if err != nil {
		t.Fatalf("patchInitrdBytes: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(patchedGZ))
	if err != nil {
		t.Fatal(err)
	}
	outCPIO, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	_ = zr.Close()

	files := parseTestCPIO(t, outCPIO)
	if files["other"] != "unchanged" {
		t.Errorf("other = %q; want unchanged", files["other"])
	}
	if n := strings.Count(files["init"], "read_ahead_kb"); n != 2 {
		t.Errorf("init has %d read_ahead_kb hooks; want 2\n%s", n, files["init"])
	}
	if n := strings.Count(files["scripts/2-mount"], "read_ahead_kb"); n != 1 {
		t.Errorf("scripts/2-mount has %d read_ahead_kb hooks; want 1\n%s", n, files["scripts/2-mount"])
	}
}
