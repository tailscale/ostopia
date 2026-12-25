// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package images3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/tailscale/ostopia/image"
)

func TestResolveVersion(t *testing.T) {
	spec := image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}
	fs3 := &fakeS3{objects: map[string][]byte{
		spec.ID() + "/2026-12-01T000000Z-1111111111/disk.qcow2": []byte("disk"),
		spec.ID() + "/2026-12-01T000000Z-1111111111/manifest.json": []byte(`{
			"schema": 1, "id": "linux-ubuntu-24.04-amd64", "os": "linux",
			"distro": "ubuntu", "os_version": "24.04", "arch": "amd64",
			"disk_file": "disk.qcow2", "channel": "stable",
			"version": "2026-12-01T000000Z-1111111111"
		}`),
	}}
	s3Img, err := ResolveVersion(context.Background(), fs3, "bucket", spec, image.VersionStable)
	if err != nil {
		t.Fatalf("ResolveVersion: %v", err)
	}
	if s3Img.Disk != spec.ID()+"/2026-12-01T000000Z-1111111111/disk.qcow2" {
		t.Fatalf("got S3 Disk = %q", s3Img.Disk)
	}

	if _, err := ResolveVersion(context.Background(), fs3, "bucket", spec, image.VersionUnstable); !errors.Is(err, image.ErrImageNotFound) {
		t.Fatalf("want ErrImageNotFound, got %v", err)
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
