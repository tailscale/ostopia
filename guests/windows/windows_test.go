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
