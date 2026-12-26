// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package oci

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/bradfitz/qcow2"
	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/image"
)

func TestRefsForSpec(t *testing.T) {
	cases := []struct {
		spec   image.Spec
		ver    string
		ch     image.Channel
		index  string
		arch   string
		immut  string
	}{
		{
			spec:  image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"},
			ver:   "2026-12-25T202717Z-c0412f0abc",
			ch:    image.ChannelStable,
			index: "ghcr.io/tailscale/ostopia/ubuntu:24.04",
			arch:  "ghcr.io/tailscale/ostopia/ubuntu:24.04-amd64",
			immut: "ghcr.io/tailscale/ostopia/ubuntu:24.04-2026-12-25T202717Z-c0412f0abc-amd64",
		},
		{
			spec:  image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "arm64"},
			ver:   "2026-12-25T202717Z-c0412f0abc-unstable",
			ch:    image.ChannelUnstable,
			index: "ghcr.io/tailscale/ostopia/ubuntu:24.04-unstable",
			arch:  "ghcr.io/tailscale/ostopia/ubuntu:24.04-unstable-arm64",
			immut: "ghcr.io/tailscale/ostopia/ubuntu:24.04-2026-12-25T202717Z-c0412f0abc-unstable-arm64",
		},
		{
			spec:  image.Spec{OS: "freebsd", Version: "15.0", Arch: "amd64"},
			ver:   "2026-12-25T000000Z-1111111111",
			ch:    image.ChannelStable,
			index: "ghcr.io/tailscale/ostopia/freebsd:15.0",
			arch:  "ghcr.io/tailscale/ostopia/freebsd:15.0-amd64",
			immut: "ghcr.io/tailscale/ostopia/freebsd:15.0-2026-12-25T000000Z-1111111111-amd64",
		},
		{
			spec:  image.Spec{OS: "plan9", Distro: "9front", Arch: "amd64"},
			ver:   "2026-12-25T000000Z-2222222222",
			ch:    image.ChannelStable,
			index: "ghcr.io/tailscale/ostopia/plan9-9front:latest",
			arch:  "ghcr.io/tailscale/ostopia/plan9-9front:latest-amd64",
			immut: "ghcr.io/tailscale/ostopia/plan9-9front:2026-12-25T000000Z-2222222222-amd64",
		},
		{
			spec:  image.Spec{OS: "hurd", Distro: "debian", Version: "2025", Arch: "amd64"},
			ver:   "2026-12-25T000000Z-3333333333",
			ch:    image.ChannelStable,
			index: "ghcr.io/tailscale/ostopia/hurd:2025",
			arch:  "ghcr.io/tailscale/ostopia/hurd:2025-amd64",
			immut: "ghcr.io/tailscale/ostopia/hurd:2025-2026-12-25T000000Z-3333333333-amd64",
		},
	}

	for _, tc := range cases {
		got, err := RefsForSpec("", tc.spec, tc.ver, tc.ch)
		if err != nil {
			t.Fatalf("RefsForSpec(%s): %v", tc.spec, err)
		}
		if got.Index.String() != tc.index {
			t.Errorf("%s Index = %q, want %q", tc.spec, got.Index, tc.index)
		}
		if got.Arch.String() != tc.arch {
			t.Errorf("%s Arch = %q, want %q", tc.spec, got.Arch, tc.arch)
		}
		if got.Immutable.String() != tc.immut {
			t.Errorf("%s Immutable = %q, want %q", tc.spec, got.Immutable, tc.immut)
		}
	}
}

func TestPushPullMultiArchAndVerifiedLazyDisk(t *testing.T) {
	reg := newFakeRegistry(t)
	defer reg.Close()

	cli := &Client{
		HTTPClient:   reg.srv.Client(),
		Auth:         Auth{Username: "ci", Password: "secret"},
		InsecureHTTP: true,
	}
	repoPrefix := reg.host + "/tailscale/ostopia"

	// Build a real synthetic QCOW2 v3 image (4 allocated 64 KiB clusters = 256 KiB virtual disk).
	logicalDisk, qcowBytes := makeSyntheticQCOW2(t, 4)

	mkImgDir := func(spec image.Spec, ver string, includeBootExtents bool) string {
		dir := filepath.Join(t.TempDir(), ver)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), qcowBytes, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "kernel"), []byte("fake-kernel-"+spec.Arch), 0644); err != nil {
			t.Fatal(err)
		}
		m := image.Manifest{
			Schema:     1,
			ID:         spec.ID(),
			OS:         spec.OS,
			Distro:     spec.Distro,
			OSVersion:  spec.Version,
			Arch:       spec.Arch,
			DiskFile:   "disk.qcow2",
			KernelFile: "kernel",
			Channel:    image.ChannelStable,
			Version:    ver,
			GitHash:    "deadbeef12",
		}
		if includeBootExtents {
			// Record logical cluster 0 (pages 0..15) as boot extents.
			var be bytes.Buffer
			err := bootextents.Write(&be, bootextents.Meta{
				OS:       spec.OS,
				Image:    ver,
				Disk:     "disk.qcow2",
				DiskSize: int64(len(logicalDisk)),
			}, []bootextents.Extent{{Off: 0, Len: 64 << 10}}, bytes.NewReader(logicalDisk))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, bootextents.FileName), be.Bytes(), 0644); err != nil {
				t.Fatal(err)
			}
			m.BootExtentsFile = bootextents.FileName
		}
		if err := m.WriteFile(filepath.Join(dir, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	ctx := context.Background()
	amd64Spec := image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}
	arm64Spec := image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "arm64"}
	amd64Dir := mkImgDir(amd64Spec, "2026-12-26T000000Z-aaaaaaaaaa", true)
	arm64Dir := mkImgDir(arm64Spec, "2026-12-26T000001Z-bbbbbbbbbb", false)

	// Push amd64 then arm64 using small chunk (128 KiB) and block (64 KiB) sizes
	// to exercise multi-chunk + multi-block Range verification.
	resAMD64, err := cli.PushDir(ctx, amd64Dir, PushOptions{
		RepoPrefix: repoPrefix,
		ChunkSize:  128 << 10,
		BlockSize:  64 << 10,
	})
	if err != nil {
		t.Fatalf("PushDir(amd64): %v", err)
	}
	if resAMD64.NumChunks < 2 {
		t.Fatalf("expected >= 2 chunks, got %d", resAMD64.NumChunks)
	}
	if resAMD64.VirtualSize != int64(len(logicalDisk)) {
		t.Fatalf("VirtualSize = %d, want %d", resAMD64.VirtualSize, len(logicalDisk))
	}

	if _, err := cli.PushDir(ctx, arm64Dir, PushOptions{
		RepoPrefix: repoPrefix,
		ChunkSize:  128 << 10,
		BlockSize:  64 << 10,
	}); err != nil {
		t.Fatalf("PushDir(arm64): %v", err)
	}

	// Open multi-arch index selecting arm64, then amd64.
	openedARM64, err := cli.Open(ctx, resAMD64.Refs.Index.String(), OpenOptions{Arch: "arm64"})
	if err != nil {
		t.Fatalf("Open(arm64): %v", err)
	}
	if openedARM64.Manifest.Arch != "arm64" {
		t.Fatalf("got arch %q, want arm64", openedARM64.Manifest.Arch)
	}

	openedAMD64, err := cli.Open(ctx, resAMD64.Refs.Index.String(), OpenOptions{Arch: "amd64"})
	if err != nil {
		t.Fatalf("Open(amd64): %v", err)
	}
	if openedAMD64.BootExtents == nil || openedAMD64.BlockHashes == nil {
		t.Fatalf("expected BootExtents and BlockHashes descriptors on amd64 image")
	}

	// Full pull round-trip verification.
	pullDir := filepath.Join(t.TempDir(), openedAMD64.Manifest.Version)
	pulled, err := openedAMD64.PullToDir(ctx, pullDir, PullOptions{})
	if err != nil {
		t.Fatalf("PullToDir: %v", err)
	}
	gotDisk, err := os.ReadFile(pulled.Disk)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDisk, qcowBytes) {
		t.Fatalf("pulled disk differs from original")
	}

	// Lazy verified disk + bootextents prefetch + local sparse cache test.
	cacheDir := t.TempDir()
	lazy, err := openedAMD64.OpenLazyDisk(ctx, cacheDir)
	if err != nil {
		t.Fatalf("OpenLazyDisk: %v", err)
	}
	// Wait for boot-extents stream to populate RAM.
	if err := lazy.Prefetch().Err(); err != nil {
		t.Fatalf("bootextents prefetch: %v", err)
	}

	// Reading cluster 0 (in bootextents) must incur zero additional Range fetches.
	fetchesBefore := lazy.PhysicalReader().RangeFetches.Load()
	buf0 := make([]byte, 64<<10)
	if n, err := lazy.ReadAt(buf0, 0); err != nil || n != len(buf0) {
		t.Fatalf("lazy ReadAt(cluster 0) = (%d, %v)", n, err)
	}
	if !bytes.Equal(buf0, logicalDisk[:64<<10]) {
		t.Fatalf("cluster 0 contents mismatch")
	}
	if got := lazy.PhysicalReader().RangeFetches.Load(); got != fetchesBefore {
		t.Fatalf("boot-extents read caused %d Range fetches, want 0", got-fetchesBefore)
	}

	// Reading cluster 3 (not in bootextents) must fault in verified blocks via Range.
	buf3 := make([]byte, 64<<10)
	if n, err := lazy.ReadAt(buf3, 3*(64<<10)); err != nil || n != len(buf3) {
		t.Fatalf("lazy ReadAt(cluster 3) = (%d, %v)", n, err)
	}
	if !bytes.Equal(buf3, logicalDisk[3*(64<<10):4*(64<<10)]) {
		t.Fatalf("cluster 3 contents mismatch")
	}
	if lazy.PhysicalReader().RangeFetches.Load() <= fetchesBefore {
		t.Fatalf("expected Range fetch for uncached cluster 3")
	}
	if err := lazy.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open with the same cacheDir: reading cluster 0 (from cached
	// boot-extents.tar.zst) and cluster 3 (from cached sparse disk.qcow2) must
	// hit local disk cache with zero HTTP requests to the registry/CDN.
	reqsBefore := reg.requestCount()
	lazy2, err := openedAMD64.OpenLazyDisk(ctx, cacheDir)
	if err != nil {
		t.Fatalf("second OpenLazyDisk: %v", err)
	}
	defer lazy2.Close()
	if err := lazy2.Prefetch().Err(); err != nil {
		t.Fatalf("second bootextents prefetch: %v", err)
	}
	if n, err := lazy2.ReadAt(buf0, 0); err != nil || n != len(buf0) {
		t.Fatalf("cached ReadAt(cluster 0) = (%d, %v)", n, err)
	}
	if !bytes.Equal(buf0, logicalDisk[:64<<10]) {
		t.Fatalf("cached cluster 0 contents mismatch")
	}
	if n, err := lazy2.ReadAt(buf3, 3*(64<<10)); err != nil || n != len(buf3) {
		t.Fatalf("cached ReadAt(cluster 3) = (%d, %v)", n, err)
	}
	if got := lazy2.PhysicalReader().RangeFetches.Load(); got != 0 {
		t.Fatalf("re-opened cached read did %d Range fetches, want 0", got)
	}
	if gotReqs := reg.requestCount() - reqsBefore; gotReqs != 0 {
		t.Fatalf("warm OpenLazyDisk made %d HTTP requests, want 0", gotReqs)
	}

	// Tamper with a chunk blob on the CDN and verify client-side SHA-256 check
	// rejects the Range read immediately.
	lastChunk := openedAMD64.Chunks[len(openedAMD64.Chunks)-1]
	reg.corruptBlob(lastChunk.Digest)

	freshCache := t.TempDir()
	phys, err := openedAMD64.OpenVerifiedRangeReader(ctx, freshCache)
	if err != nil {
		t.Fatalf("OpenVerifiedRangeReader: %v", err)
	}
	defer phys.Close()
	probe := make([]byte, 16)
	if _, err := phys.ReadAt(probe, lastChunk.Offset); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch on corrupted Range read, got %v", err)
	}
}

func TestZstdCompressedQCOW2LazyRead(t *testing.T) {
	qemuImg, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img not on PATH")
	}

	tmp := t.TempDir()
	rawPath := filepath.Join(tmp, "raw.img")
	qcowPath := filepath.Join(tmp, "disk.qcow2")

	// Create a 2 MiB raw image with compressible + random regions + a hole.
	logical := make([]byte, 2<<20)
	copy(logical[0:], bytes.Repeat([]byte("ostopia-oci-zstd-cluster-data!"), 2000))
	rng := rand.New(rand.NewPCG(7, 13))
	for i := 1 << 20; i < (1<<20)+(128<<10); i++ {
		logical[i] = byte(rng.Uint32())
	}
	if err := os.WriteFile(rawPath, logical, 0644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(qemuImg, "convert", "-f", "raw", "-O", "qcow2", "-c", "-o", "compression_type=zstd", rawPath, qcowPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "zstd") || strings.Contains(string(out), "compression-type") {
			t.Skip("qemu-img lacks zstd support")
		}
		t.Fatalf("qemu-img convert: %v (%s)", err, out)
	}

	ver := "2026-12-26T000000Z-1234567890"
	imgDir := filepath.Join(tmp, ver)
	if err := os.MkdirAll(imgDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(qcowPath, filepath.Join(imgDir, "disk.qcow2")); err != nil {
		t.Fatal(err)
	}
	m := image.Manifest{
		Schema: 1, ID: "freebsd-15.0-amd64", OS: "freebsd", OSVersion: "15.0", Arch: "amd64",
		DiskFile: "disk.qcow2", Channel: image.ChannelStable, Version: ver,
	}
	if err := m.WriteFile(filepath.Join(imgDir, "manifest.json")); err != nil {
		t.Fatal(err)
	}

	reg := newFakeRegistry(t)
	defer reg.Close()
	cli := &Client{HTTPClient: reg.srv.Client(), InsecureHTTP: true}
	ctx := context.Background()

	res, err := cli.PushDir(ctx, imgDir, PushOptions{
		RepoPrefix: reg.host + "/tailscale/ostopia",
		ChunkSize:  64 << 10,
		BlockSize:  32 << 10,
	})
	if err != nil {
		t.Fatalf("PushDir: %v", err)
	}
	if res.VirtualSize != int64(len(logical)) {
		t.Fatalf("VirtualSize = %d, want %d", res.VirtualSize, len(logical))
	}

	opened, err := cli.Open(ctx, res.Refs.Index.String(), OpenOptions{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	lazy, err := opened.OpenLazyDisk(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenLazyDisk: %v", err)
	}
	defer lazy.Close()

	got := make([]byte, len(logical))
	if n, err := lazy.ReadAt(got, 0); err != nil || n != len(logical) {
		t.Fatalf("lazy.ReadAt = (%d, %v)", n, err)
	}
	if !bytes.Equal(got, logical) {
		t.Fatal("zstd-compressed QCOW2 lazy read mismatch")
	}
}

func TestPushAndPullFile(t *testing.T) {
	reg := newFakeRegistry(t)
	defer reg.Close()

	cli := &Client{
		HTTPClient:   reg.srv.Client(),
		Auth:         Auth{Username: "ci", Password: "secret"},
		InsecureHTTP: true,
	}

	tmp := t.TempDir()
	srcPath := filepath.Join(tmp, "sample.zip")
	payload := make([]byte, (3<<16)+12345) // ~208 KiB across 4 chunks of 64 KiB
	rng := rand.New(rand.NewPCG(11, 22))
	for i := range payload {
		payload[i] = byte(rng.Uint32())
	}
	if err := os.WriteFile(srcPath, payload, 0644); err != nil {
		t.Fatal(err)
	}

	ref := reg.host + "/tailscale/ostopia/upstream-mirrors:sample-test"
	ctx := context.Background()
	res, err := cli.PushFile(ctx, srcPath, ref, PushFileOptions{ChunkSize: 64 << 10})
	if err != nil {
		t.Fatalf("PushFile: %v", err)
	}
	if res.NumChunks != 4 || res.FileSize != int64(len(payload)) {
		t.Fatalf("unexpected PushFileResult: %+v", res)
	}

	dstPath := filepath.Join(tmp, "pulled.zip")
	if err := cli.PullFile(ctx, ref, dstPath, PullFileOptions{
		WantSHA256: strings.TrimPrefix(res.FileSHA256, "sha256:"),
	}); err != nil {
		t.Fatalf("PullFile: %v", err)
	}
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("pulled file contents differ from source")
	}
}

func TestPromoteUnstableToStable(t *testing.T) {
	reg := newFakeRegistry(t)
	defer reg.Close()

	cli := &Client{
		HTTPClient:   reg.srv.Client(),
		Auth:         Auth{Username: "ci", Password: "secret"},
		InsecureHTTP: true,
	}
	repoPrefix := reg.host + "/tailscale/ostopia"
	ctx := context.Background()

	logicalDisk, qcowBytes := makeSyntheticQCOW2(t, 4)
	spec := image.Spec{OS: "freebsd", Version: "15.2", Arch: "amd64"}
	unstableVer := "2026-12-26T045307Z-6e5e58067a-unstable"
	dir := filepath.Join(t.TempDir(), unstableVer)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disk.qcow2"), qcowBytes, 0644); err != nil {
		t.Fatal(err)
	}
	var be bytes.Buffer
	if err := bootextents.Write(&be, bootextents.Meta{
		OS:       spec.OS,
		Image:    unstableVer,
		Disk:     "disk.qcow2",
		DiskSize: int64(len(logicalDisk)),
	}, []bootextents.Extent{{Off: 0, Len: 64 << 10}}, bytes.NewReader(logicalDisk)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, bootextents.FileName), be.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	m := image.Manifest{
		Schema:          1,
		ID:              spec.ID(),
		OS:              spec.OS,
		OSVersion:       spec.Version,
		Arch:            spec.Arch,
		DiskFile:        "disk.qcow2",
		BootExtentsFile: bootextents.FileName,
		Channel:         image.ChannelUnstable,
		Version:         unstableVer,
		GitHash:         "6e5e58067a",
	}
	if err := m.WriteFile(filepath.Join(dir, "manifest.json")); err != nil {
		t.Fatal(err)
	}

	pushed, err := cli.PushDir(ctx, dir, PushOptions{
		RepoPrefix: repoPrefix,
		ChunkSize:  128 << 10,
		BlockSize:  64 << 10,
	})
	if err != nil {
		t.Fatalf("PushDir(unstable): %v", err)
	}

	promoted, err := cli.Promote(ctx, spec, PromoteOptions{RepoPrefix: repoPrefix})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if wantVer := "2026-12-26T045307Z-6e5e58067a"; promoted.Version != wantVer {
		t.Fatalf("promoted Version = %q, want %q", promoted.Version, wantVer)
	}
	if wantIdx := repoPrefix + "/freebsd:15.2"; promoted.Refs.Index.String() != wantIdx {
		t.Fatalf("promoted Index = %q, want %q", promoted.Refs.Index, wantIdx)
	}
	if wantArch := repoPrefix + "/freebsd:15.2-amd64"; promoted.Refs.Arch.String() != wantArch {
		t.Fatalf("promoted Arch = %q, want %q", promoted.Refs.Arch, wantArch)
	}

	// Open the promoted stable index and verify metadata + layer reuse + bootextents prefetch.
	stableImg, err := cli.Open(ctx, promoted.Refs.Index.String(), OpenOptions{Arch: "amd64"})
	if err != nil {
		t.Fatalf("Open(stable): %v", err)
	}
	if stableImg.Manifest.Channel != image.ChannelStable {
		t.Fatalf("stable Manifest.Channel = %q, want stable", stableImg.Manifest.Channel)
	}
	if stableImg.Manifest.Version != "2026-12-26T045307Z-6e5e58067a" {
		t.Fatalf("stable Manifest.Version = %q", stableImg.Manifest.Version)
	}
	if stableImg.OCIManifest.Annotations[AnnotChannel] != "stable" {
		t.Fatalf("stable annotation channel = %q", stableImg.OCIManifest.Annotations[AnnotChannel])
	}
	if len(stableImg.Chunks) != pushed.NumChunks {
		t.Fatalf("stable chunks = %d, want %d", len(stableImg.Chunks), pushed.NumChunks)
	}

	// Verify boot-extents still prefetches cleanly after stripping "-unstable" from manifest.Version.
	lazy, err := stableImg.OpenLazyDisk(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("OpenLazyDisk(stable): %v", err)
	}
	defer lazy.Close()
	if err := lazy.Prefetch().Err(); err != nil {
		t.Fatalf("promoted bootextents prefetch failed: %v", err)
	}
	before := lazy.PhysicalReader().RangeFetches.Load()
	buf := make([]byte, 64<<10)
	if n, err := lazy.ReadAt(buf, 0); err != nil || n != len(buf) {
		t.Fatalf("ReadAt(0) = (%d, %v)", n, err)
	}
	if !bytes.Equal(buf, logicalDisk[:64<<10]) {
		t.Fatal("promoted cluster 0 content mismatch")
	}
	if got := lazy.PhysicalReader().RangeFetches.Load() - before; got != 0 {
		t.Fatalf("promoted bootextents hit caused %d Range fetches, want 0", got)
	}
}

// makeSyntheticQCOW2 constructs a minimal valid uncompressed QCOW2 v3 image
// with numClusters allocated 64 KiB clusters of deterministic random bytes,
// verified with bradfitz/qcow2.Open.
func makeSyntheticQCOW2(t *testing.T, numClusters int) (logical, raw []byte) {
	t.Helper()
	const clusterBits = 16
	const clusterSize = 1 << clusterBits // 64 KiB

	// Layout:
	//   cluster 0: header (104 bytes)
	//   cluster 1: L1 table (1 entry -> cluster 2)
	//   cluster 2: L2 table (numClusters entries -> clusters 3..3+numClusters-1)
	//   clusters 3..: data clusters
	totalClusters := 3 + numClusters
	raw = make([]byte, totalClusters*clusterSize)
	logical = make([]byte, numClusters*clusterSize)

	rng := rand.New(rand.NewPCG(12345, 67890))
	for i := range logical {
		logical[i] = byte(rng.Uint32())
	}

	// Header.
	binary.BigEndian.PutUint32(raw[0:4], 0x514649fb)                         // magic
	binary.BigEndian.PutUint32(raw[4:8], 3)                                  // version 3
	binary.BigEndian.PutUint32(raw[20:24], clusterBits)                      // cluster_bits
	binary.BigEndian.PutUint64(raw[24:32], uint64(len(logical)))             // virtual size
	binary.BigEndian.PutUint32(raw[36:40], 1)                                // l1_size
	binary.BigEndian.PutUint64(raw[40:48], uint64(1*clusterSize))            // l1_table_offset
	binary.BigEndian.PutUint32(raw[96:100], 4)                               // refcount_order (16-bit)
	binary.BigEndian.PutUint32(raw[100:104], 104)                            // header_length

	// L1 table entry 0 -> L2 at cluster 2.
	binary.BigEndian.PutUint64(raw[1*clusterSize:1*clusterSize+8], (1<<63)|uint64(2*clusterSize))

	// L2 table entries -> data clusters 3..
	for i := range numClusters {
		off := uint64((3 + i) * clusterSize)
		binary.BigEndian.PutUint64(raw[2*clusterSize+i*8:2*clusterSize+i*8+8], (1<<63)|off)
		copy(raw[off:off+clusterSize], logical[i*clusterSize:(i+1)*clusterSize])
	}

	// Sanity-check with bradfitz/qcow2.
	q, err := qcow2.Open(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("makeSyntheticQCOW2: qcow2.Open: %v", err)
	}
	check := make([]byte, len(logical))
	if _, err := q.ReadAt(check, 0); err != nil || !bytes.Equal(check, logical) {
		t.Fatalf("makeSyntheticQCOW2 verification failed: err=%v", err)
	}
	return logical, raw
}

// fakeRegistry is a minimal in-memory OCI Distribution v2 server with Bearer
// token auth and 307 CDN redirects for blobs.
type fakeRegistry struct {
	srv  *httptest.Server
	host string

	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string]storedManifest
	nextUp    int
	reqs      int
}

type storedManifest struct {
	mediaType string
	raw       []byte
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	fr := &fakeRegistry{
		blobs:     make(map[string][]byte),
		manifests: make(map[string]storedManifest),
	}
	fr.srv = httptest.NewServer(http.HandlerFunc(fr.handle))
	fr.host = strings.TrimPrefix(fr.srv.URL, "http://")
	return fr
}

func (fr *fakeRegistry) Close() { fr.srv.Close() }

func (fr *fakeRegistry) requestCount() int {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	return fr.reqs
}

func (fr *fakeRegistry) corruptBlob(digest string) {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	if b, ok := fr.blobs[digest]; ok && len(b) > 0 {
		b[0] ^= 0xff
	}
}

func (fr *fakeRegistry) handle(w http.ResponseWriter, r *http.Request) {
	fr.mu.Lock()
	fr.reqs++
	fr.mu.Unlock()
	if r.URL.Path == "/token" {
		scope := r.URL.Query().Get("scope")
		tok := "pull-token"
		if strings.Contains(scope, "push") {
			tok = "push-token"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"token": tok})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/cdn/") {
		digest := strings.TrimPrefix(r.URL.Path, "/cdn/")
		fr.mu.Lock()
		data, ok := fr.blobs[digest]
		if ok {
			data = bytes.Clone(data)
		}
		fr.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveBytesWithRange(w, r, data)
		return
	}

	auth := r.Header.Get("Authorization")
	isWrite := r.Method == "POST" || r.Method == "PUT"
	if auth == "" {
		wantScope := "repository:repo:pull"
		if isWrite {
			wantScope = "repository:repo:pull,push"
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="fake",scope="%s"`, fr.srv.URL, wantScope))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if isWrite && auth != "Bearer push-token" {
		// Mirror GHCR's exact behavior: a pull-only JWT on a write returns 403.
		http.Error(w, `{"errors":[{"code":"DENIED","message":"permission_denied: The token provided does not match expected scopes."}]}`, http.StatusForbidden)
		return
	}
	if auth != "Bearer pull-token" && auth != "Bearer push-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Routes under /v2/<repo>/...
	rest := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(rest, "/blobs/uploads/"):
		switch r.Method {
		case "POST":
			fr.mu.Lock()
			fr.nextUp++
			id := fr.nextUp
			fr.mu.Unlock()
			w.Header().Set("Location", fmt.Sprintf("/v2/%s%d", rest, id))
			w.WriteHeader(http.StatusAccepted)
		case "PUT":
			dig := r.URL.Query().Get("digest")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if got := sha256Digest(data); got != dig {
				http.Error(w, "digest mismatch", http.StatusBadRequest)
				return
			}
			fr.mu.Lock()
			fr.blobs[dig] = data
			fr.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		}
	case strings.Contains(rest, "/blobs/"):
		_, dig, _ := strings.Cut(rest, "/blobs/")
		fr.mu.Lock()
		data, ok := fr.blobs[dig]
		fr.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == "HEAD" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			return
		}
		// Redirect GET to /cdn/<digest> just like GHCR does.
		http.Redirect(w, r, fr.srv.URL+"/cdn/"+dig, http.StatusTemporaryRedirect)
	case strings.Contains(rest, "/manifests/"):
		repo, ref, _ := strings.Cut(rest, "/manifests/")
		key := repo + "|" + ref
		switch r.Method {
		case "PUT":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mt := r.Header.Get("Content-Type")
			dig := sha256Digest(raw)
			fr.mu.Lock()
			fr.manifests[key] = storedManifest{mediaType: mt, raw: raw}
			fr.manifests[repo+"|"+dig] = storedManifest{mediaType: mt, raw: raw}
			fr.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case "GET":
			fr.mu.Lock()
			sm, ok := fr.manifests[key]
			fr.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", sm.mediaType)
			_, _ = w.Write(sm.raw)
		}
	default:
		http.NotFound(w, r)
	}
}

func serveBytesWithRange(w http.ResponseWriter, r *http.Request, data []byte) {
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		spec := strings.TrimPrefix(rng, "bytes=")
		startStr, endStr, ok := strings.Cut(spec, "-")
		if ok {
			start, err1 := strconv.ParseInt(startStr, 10, 64)
			end, err2 := strconv.ParseInt(endStr, 10, 64)
			if err1 == nil && err2 == nil && start >= 0 && end >= start && end < int64(len(data)) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start : end+1])
				return
			}
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
