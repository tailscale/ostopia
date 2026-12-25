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
