// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package windows

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/tailscale/ostopia"
)

func TestRenderAutounattend(t *testing.T) {
	for ver, dir := range virtioOSDir {
		t.Run(ver, func(t *testing.T) {
			got, err := RenderAutounattend(dir)
			if err != nil {
				t.Fatal(err)
			}
			dec := xml.NewDecoder(bytes.NewReader(got))
			for {
				_, err := dec.Token()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("output is not well-formed XML: %v", err)
				}
			}
			s := string(got)
			if strings.Contains(s, virtioOSPlaceholder) {
				t.Errorf("output still contains %s", virtioOSPlaceholder)
			}
			for _, drv := range []string{"vioscsi", "NetKVM", "viostor", "Balloon", "vioserial"} {
				if want := `E:\` + drv + `\` + dir + `\amd64`; !strings.Contains(s, want) {
					t.Errorf("output lacks driver path %s", want)
				}
			}
		})
	}
}

func TestRenderAutounattendARM64(t *testing.T) {
	for _, tc := range []struct {
		name, wimIndex, productKey string
	}{
		{"Windows 11 Pro (client ISO)", "3", genericWinProKey},
		{"Windows 11 IoT Enterprise LTSC 2024 Eval", "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RenderAutounattendARM64("w11", tc.wimIndex, tc.productKey)
			if err != nil {
				t.Fatal(err)
			}
			dec := xml.NewDecoder(bytes.NewReader(got))
			for {
				_, err := dec.Token()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("output is not well-formed XML: %v", err)
				}
			}
			s := string(got)
			for _, ph := range []string{virtioOSPlaceholder, wimIndexPlaceholder, productKeyPlaceholder} {
				if strings.Contains(s, ph) {
					t.Errorf("output still contains %s", ph)
				}
			}
			if !strings.Contains(s, "<Value>"+tc.wimIndex+"</Value>") {
				t.Errorf("output lacks WIM index %s", tc.wimIndex)
			}
			if tc.productKey != "" && !strings.Contains(s, "<Key>"+tc.productKey+"</Key>") {
				t.Errorf("output lacks product key %s", tc.productKey)
			}
			for _, drive := range []string{"D:", "E:"} {
				for _, drv := range []string{"viostor", "NetKVM", "vioscsi", "Balloon", "viorng", "vioserial", "viogpudo", "vioinput"} {
					if want := drive + `\` + drv + `\w11\ARM64`; !strings.Contains(s, want) {
						t.Errorf("output lacks ARM64 driver path %s", want)
					}
				}
			}
			if !strings.Contains(s, `processorArchitecture="arm64"`) {
				t.Errorf("output lacks arm64 processorArchitecture")
			}
			if strings.Contains(s, `processorArchitecture="amd64"`) {
				t.Errorf("output contains amd64 processorArchitecture")
			}
			if !strings.Contains(s, "BypassTPMCheck") || !strings.Contains(s, "BypassSecureBootCheck") {
				t.Errorf("output lacks LabConfig hardware requirement bypasses")
			}
		})
	}
}

func TestRenderAutounattendWin10(t *testing.T) {
	got, err := RenderAutounattendWin10("w10", "6", genericWinProKey)
	if err != nil {
		t.Fatal(err)
	}
	dec := xml.NewDecoder(bytes.NewReader(got))
	for {
		_, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("output is not well-formed XML: %v", err)
		}
	}
	s := string(got)
	for _, ph := range []string{virtioOSPlaceholder, wimIndexPlaceholder, productKeyPlaceholder} {
		if strings.Contains(s, ph) {
			t.Errorf("output still contains %s", ph)
		}
	}
	if !strings.Contains(s, "<Value>6</Value>") {
		t.Errorf("output lacks WIM index 6")
	}
	if !strings.Contains(s, "<Key>"+genericWinProKey+"</Key>") {
		t.Errorf("output lacks Windows 10 Pro key")
	}
	for _, drv := range []string{"viostor", "NetKVM", "vioscsi", "vioinput", "viogpudo"} {
		if want := `E:\` + drv + `\w10\amd64`; !strings.Contains(s, want) {
			t.Errorf("output lacks driver path %s", want)
		}
	}
	if !strings.Contains(s, "BypassTPMCheck") || !strings.Contains(s, "BypassNRO") {
		t.Errorf("output lacks Windows 11 LabConfig/BypassNRO bypasses")
	}

	got11, err := RenderAutounattendWin10("w11", "6", genericWinProKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got11), `E:\viostor\w11\amd64`) {
		t.Errorf("w11 output lacks w11 viostor driver path")
	}
}

func TestParseNitroAndManifest(t *testing.T) {
	cases := []struct {
		extra   map[string]string
		want    bool
		wantErr bool
	}{
		{extra: nil, want: false},
		{extra: map[string]string{"nitro": "0"}, want: false},
		{extra: map[string]string{"nitro": "false"}, want: false},
		{extra: map[string]string{"nitro": "1"}, want: true},
		{extra: map[string]string{"nitro": "true"}, want: true},
		{extra: map[string]string{"nitro": "invalid"}, wantErr: true},
	}
	for _, tc := range cases {
		got, err := parseNitro(ostopia.Config{Extra: tc.extra})
		if (err != nil) != tc.wantErr {
			t.Errorf("parseNitro(%v) err=%v, wantErr=%v", tc.extra, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("parseNitro(%v) = %v, want %v", tc.extra, got, tc.want)
		}
	}

	b := New2022().(*builder)
	if ms := b.manifestSpec(false); ms.SnapshotFile != "vm-state.bin" {
		t.Errorf("manifestSpec(false).SnapshotFile = %q, want vm-state.bin", ms.SnapshotFile)
	}
	if ms := b.manifestSpec(true); ms.SnapshotFile != "" {
		t.Errorf("manifestSpec(true).SnapshotFile = %q, want empty", ms.SnapshotFile)
	}
}
