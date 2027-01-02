// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import "testing"

func TestParseRAMMB(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", 0, false},
		{"4096", 4096, false},
		{"8192M", 8192, false},
		{"8192MiB", 8192, false},
		{"8192MB", 8192, false},
		{"16G", 16384, false},
		{"16g", 16384, false},
		{"16GiB", 16384, false},
		{"16GB", 16384, false},
		{"0", 0, true},
		{"-4G", 0, true},
		{"bogus", 0, true},
	}
	for _, tc := range cases {
		got, err := parseRAMMB(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseRAMMB(%q) err = %v, wantErr = %v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("parseRAMMB(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
