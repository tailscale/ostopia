// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ostopia

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
)

type stubBuilder struct {
	spec    image.Spec
	aliases []string
}

func (s stubBuilder) Spec() image.Spec                     { return s.spec }
func (s stubBuilder) Aliases() []string                    { return s.aliases }
func (s stubBuilder) Desc() string                         { return s.spec.ID() }
func (s stubBuilder) Register(*buildy.Build, Config) error { return nil }

func TestRegistryAliasesAndFilter(t *testing.T) {
	r := NewRegistry()
	r.Register(stubBuilder{
		spec:    image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"},
		aliases: []string{"ubuntu", "ubuntu-24.04"},
	})
	r.Register(stubBuilder{
		spec: image.Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "arm64"},
	})
	r.Register(stubBuilder{
		spec:    image.Spec{OS: "freebsd", Version: "15.0", Arch: "amd64"},
		aliases: []string{"freebsd"},
	})

	if b := r.Lookup("ubuntu"); b == nil || b.Spec().ID() != "linux-ubuntu-24.04-amd64" {
		t.Fatalf("Lookup(ubuntu) = %v", b)
	}
	if b := r.Lookup("linux-ubuntu-26.04-arm64"); b == nil {
		t.Fatal("Lookup canonical ID failed")
	}
	if got := r.Matching(image.Filter{OS: "linux", Arch: "arm64"}); len(got) != 1 {
		t.Fatalf("Matching(linux/arm64) = %d, want 1", len(got))
	}
}

func TestRegistryLookupForArch(t *testing.T) {
	r := NewRegistry()
	r.Register(stubBuilder{
		spec:    image.Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "amd64"},
		aliases: []string{"ubuntu", "ubuntu-26.04", "ubuntu-amd64"},
	})
	r.Register(stubBuilder{
		spec:    image.Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "arm64"},
		aliases: []string{"ubuntu-arm64"},
	})
	r.Register(stubBuilder{
		spec:    image.Spec{OS: "windows", Distro: "client", Version: "11", Arch: "arm64"},
		aliases: []string{"windows-11"},
	})
	r.Register(stubBuilder{
		spec: image.Spec{OS: "windows", Distro: "client", Version: "11", Arch: "amd64"},
	})
	r.Register(stubBuilder{
		spec:    image.Spec{OS: "haiku", Version: "r1beta6", Arch: "amd64"},
		aliases: []string{"haiku"},
	})

	cases := []struct {
		name string
		arch string
		want string
	}{
		{"ubuntu", "arm64", "linux-ubuntu-26.04-arm64"},
		{"ubuntu", "amd64", "linux-ubuntu-26.04-amd64"},
		{"ubuntu-26.04", "arm64", "linux-ubuntu-26.04-arm64"},
		{"ubuntu-amd64", "arm64", "linux-ubuntu-26.04-amd64"},
		{"ubuntu-arm64", "amd64", "linux-ubuntu-26.04-arm64"},
		{"linux-ubuntu-26.04-amd64", "arm64", "linux-ubuntu-26.04-amd64"},
		{"windows-11", "arm64", "windows-client-11-arm64"},
		{"windows-11", "amd64", "windows-client-11-amd64"},
		{"haiku", "arm64", "haiku-r1beta6-amd64"},
	}
	for _, tc := range cases {
		got := r.LookupForArch(tc.name, tc.arch)
		if got == nil || got.Spec().ID() != tc.want {
			t.Errorf("LookupForArch(%q, %q) = %v, want %q", tc.name, tc.arch, got, tc.want)
		}
	}
}

func TestDownloadHTTPAndGzipVerify(t *testing.T) {
	wantBody := []byte("ostopia image payload")
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(wantBody)
	_ = zw.Close()
	raw := gz.Bytes()
	sum := sha256.Sum256(raw)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	dst := filepath.Join(t.TempDir(), "base.img")
	cfg, err := (Config{OutputRoot: t.TempDir(), CacheRoot: t.TempDir()}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	err = Download(context.Background(), cfg, DownloadSpec{
		Dest:       dst,
		URL:        srv.URL + "/base.img.gz",
		SHA256:     hex.EncodeToString(sum[:]),
		Decompress: CompressGzip,
	}, func(string, ...any) {})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, wantBody) {
		t.Fatalf("got %q (%v), want %q", got, err, wantBody)
	}
}

func TestMintVersionDirAndResolve(t *testing.T) {
	outRoot := t.TempDir()
	spec := image.Spec{OS: "linux", Distro: "alpine", Version: "3.25", Arch: "amd64"}
	cfg, err := (Config{
		OutputRoot: outRoot,
		CacheRoot:  t.TempDir(),
		Channel:    image.ChannelUnstable,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}

	vd, err := MintVersionDir(cfg, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vd.Dir, "disk.qcow2"), []byte("qcow2"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteManifest(vd, ManifestSpec{
		Spec:       spec,
		Hypervisor: image.HypervisorQEMU,
		DiskFile:   "disk.qcow2",
	}); err != nil {
		t.Fatal(err)
	}

	img, err := image.ResolveVersion(outRoot, spec, image.VersionUnstable)
	if err != nil {
		t.Fatalf("ResolveVersion: %v", err)
	}
	if img.Manifest.ID != spec.ID() || img.Manifest.Version != vd.Version {
		t.Fatalf("resolved manifest = %+v", img.Manifest)
	}
}

func TestCompareImageID(t *testing.T) {
	in := []string{
		"android-aosp-14-amd64",
		"android-aosp-8.1-arm64",
		"android-aosp-8.1-amd64",
		"android-aosp-11-amd64",
		"android-aosp-12-amd64",
		"android-aosp-13-amd64",
		"linux-rocky-10-amd64",
		"linux-rocky-8-amd64",
		"linux-rocky-9-amd64",
		"linux-ubuntu-24.04-amd64",
		"linux-ubuntu-26.10-amd64",
		"linux-ubuntu-26.04-amd64",
	}
	want := []string{
		"android-aosp-8.1-amd64",
		"android-aosp-8.1-arm64",
		"android-aosp-11-amd64",
		"android-aosp-12-amd64",
		"android-aosp-13-amd64",
		"android-aosp-14-amd64",
		"linux-rocky-8-amd64",
		"linux-rocky-9-amd64",
		"linux-rocky-10-amd64",
		"linux-ubuntu-24.04-amd64",
		"linux-ubuntu-26.04-amd64",
		"linux-ubuntu-26.10-amd64",
	}
	slices.SortFunc(in, CompareImageID)
	if !slices.Equal(in, want) {
		t.Fatalf("sorted =\n%v\nwant =\n%v", in, want)
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = CompareImageID("android-aosp-8.1-arm64", "android-aosp-14-amd64")
	})
	if allocs != 0 {
		t.Fatalf("CompareImageID allocated %v times, want 0", allocs)
	}
}

