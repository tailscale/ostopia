// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package image

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestSpecIDAndParse(t *testing.T) {
	cases := []struct {
		id   string
		want Spec
	}{
		{"linux-ubuntu-24.04-amd64", Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}},
		{"linux-ubuntu-26.04-arm64", Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "arm64"}},
		{"linux-ubuntu-26.04-s390x", Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "s390x"}},
		{"windows-server-2025-amd64", Spec{OS: "windows", Distro: "server", Version: "2025", Arch: "amd64"}},
		{"freebsd-15.0-amd64", Spec{OS: "freebsd", Version: "15.0", Arch: "amd64"}},
		{"openbsd-8.0-arm64", Spec{OS: "openbsd", Version: "8.0", Arch: "arm64"}},
		{"plan9-9legacy-386", Spec{OS: "plan9", Distro: "9legacy", Arch: "386"}},
		{"plan9-9front-amd64", Spec{OS: "plan9", Distro: "9front", Arch: "amd64"}},
		{"haiku-r1beta6-amd64", Spec{OS: "haiku", Version: "r1beta6", Arch: "amd64"}},
		{"linux-arch-rolling-amd64", Spec{OS: "linux", Distro: "arch", Version: "rolling", Arch: "amd64"}},
	}
	for _, tc := range cases {
		if got := tc.want.ID(); got != tc.id {
			t.Errorf("%+v.ID() = %q, want %q", tc.want, got, tc.id)
		}
		parsed, err := ParseSpec(tc.id)
		if err != nil {
			t.Errorf("ParseSpec(%q): %v", tc.id, err)
			continue
		}
		if parsed != tc.want {
			t.Errorf("ParseSpec(%q) = %+v, want %+v", tc.id, parsed, tc.want)
		}
	}

	for _, bad := range []string{"", "linux", "linux-ubuntu-24.04-mips", "a-b-c-d-amd64"} {
		if _, err := ParseSpec(bad); err == nil {
			t.Errorf("ParseSpec(%q) succeeded, want error", bad)
		}
	}
}

func TestSpecMatches(t *testing.T) {
	s := Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "arm64"}
	if !s.Matches(Filter{OS: "linux", Arch: "arm64"}) {
		t.Fatal("expected match")
	}
	if s.Matches(Filter{OS: "linux", Arch: "amd64"}) {
		t.Fatal("expected arch mismatch")
	}
}

func TestResolveVersionLocalAndS3(t *testing.T) {
	root := t.TempDir()
	spec := Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}

	mkVer := func(ver string, m Manifest, files ...string) {
		t.Helper()
		dir := filepath.Join(root, spec.ID(), ver)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := m.WriteFile(filepath.Join(dir, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}

	mkVer("2026-12-01T000000Z-aaaaaaaaaa", Manifest{
		Schema: 1, ID: spec.ID(), OS: spec.OS, Distro: spec.Distro, OSVersion: spec.Version, Arch: spec.Arch,
		DiskFile: "disk.qcow2", KernelFile: "kernel", Channel: ChannelStable, Version: "2026-12-01T000000Z-aaaaaaaaaa",
	}, "disk.qcow2", "kernel")

	mkVer("2026-12-02T000000Z-bbbbbbbbbb-unstable", Manifest{
		Schema: 1, ID: spec.ID(), OS: spec.OS, Distro: spec.Distro, OSVersion: spec.Version, Arch: spec.Arch,
		DiskFile: "disk.qcow2", KernelFile: "kernel", EFIKernelFile: "kernel.efi", Channel: ChannelUnstable, Version: "2026-12-02T000000Z-bbbbbbbbbb-unstable",
	}, "disk.qcow2", "kernel", "kernel.efi")

	// Channel mismatch must be skipped.
	mkVer("2026-12-03T000000Z-cccccccccc", Manifest{
		Schema: 1, ID: spec.ID(), OS: spec.OS, DiskFile: "disk.qcow2", Channel: ChannelUnstable, Version: "2026-12-03T000000Z-cccccccccc",
	}, "disk.qcow2")

	img, err := ResolveVersion(root, spec, VersionStable)
	if err != nil {
		t.Fatalf("ResolveVersion(stable): %v", err)
	}
	if img.Manifest.Version != "2026-12-01T000000Z-aaaaaaaaaa" {
		t.Fatalf("got %q", img.Manifest.Version)
	}

	img, err = ResolveVersion(root, spec, VersionUnstable)
	if err != nil {
		t.Fatalf("ResolveVersion(unstable): %v", err)
	}
	if img.EFIKernel == "" {
		t.Fatal("expected EFIKernel")
	}

	if _, err := ResolveVersion(root, Spec{OS: "freebsd", Version: "15.0", Arch: "arm64"}, VersionStable); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("want ErrImageNotFound, got %v", err)
	}

	// Verify S3 resolver.
	fs3 := &fakeS3{objects: map[string][]byte{
		spec.ID() + "/2026-12-01T000000Z-1111111111/disk.qcow2": []byte("disk"),
		spec.ID() + "/2026-12-01T000000Z-1111111111/manifest.json": []byte(`{
			"schema": 1, "id": "linux-ubuntu-24.04-amd64", "os": "linux",
			"distro": "ubuntu", "os_version": "24.04", "arch": "amd64",
			"disk_file": "disk.qcow2", "channel": "stable",
			"version": "2026-12-01T000000Z-1111111111"
		}`),
	}}
	s3Img, err := ResolveVersionS3(context.Background(), fs3, "bucket", spec, VersionStable)
	if err != nil {
		t.Fatalf("ResolveVersionS3: %v", err)
	}
	if s3Img.Disk != spec.ID()+"/2026-12-01T000000Z-1111111111/disk.qcow2" {
		t.Fatalf("got S3 Disk = %q", s3Img.Disk)
	}
}

type fakeS3 struct {
	objects map[string][]byte
}

func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	prefix := aws.ToString(in.Prefix)
	delim := aws.ToString(in.Delimiter)
	out := &s3.ListObjectsV2Output{}
	seen := map[string]bool{}
	for k := range f.objects {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if delim != "" {
			if idx := strings.Index(rest, delim); idx >= 0 {
				cp := prefix + rest[:idx+len(delim)]
				if !seen[cp] {
					seen[cp] = true
					out.CommonPrefixes = append(out.CommonPrefixes, s3types.CommonPrefix{Prefix: aws.String(cp)})
				}
				continue
			}
		}
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
	}
	return out, nil
}

func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b, ok := f.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, os.ErrNotExist
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b))}, nil
}
