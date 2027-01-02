// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package tailcatimg

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/image"
)

func TestHandlerAndClientBootExtentsAndFaults(t *testing.T) {
	dir := t.TempDir()
	verDir := filepath.Join(dir, "2026-12-31T000000Z-1234567890")
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a 1 MiB synthetic raw disk:
	// - [0, 64 KiB): boot-extent data (repeating pattern)
	// - [256 KiB, 512 KiB): non-boot-extent data (compressible pattern)
	// - [512 KiB, 768 KiB): all zeros (should elide over wire via X-All-Zero)
	const diskSize = 1 << 20
	disk := make([]byte, diskSize)
	for i := 0; i < 64<<10; i++ {
		disk[i] = byte((i*7 + 3) & 0xff)
	}
	for i := 256 << 10; i < 512<<10; i++ {
		disk[i] = byte('A' + (i/4096)%26)
	}
	diskPath := filepath.Join(verDir, "disk.raw")
	if err := os.WriteFile(diskPath, disk, 0o644); err != nil {
		t.Fatal(err)
	}
	kernelData := []byte("fake-kernel-image")
	if err := os.WriteFile(filepath.Join(verDir, "kernel"), kernelData, 0o644); err != nil {
		t.Fatal(err)
	}

	// Record a boot-extents.tar.zst covering [0, 64 KiB).
	bePath := filepath.Join(verDir, "boot-extents.tar.zst")
	beFile, err := os.Create(bePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := bootextents.Write(beFile, bootextents.Meta{
		OS:       "linux",
		Image:    "2026-12-31T000000Z-1234567890",
		Disk:     "disk.raw",
		DiskSize: diskSize,
	}, []bootextents.Extent{{Off: 0, Len: 64 << 10}}, bytes.NewReader(disk)); err != nil {
		t.Fatal(err)
	}
	if err := beFile.Close(); err != nil {
		t.Fatal(err)
	}

	mf := image.Manifest{
		Schema:          1,
		ID:              "linux-alpine-3.25-amd64",
		OS:              "linux",
		Distro:          "alpine",
		OSVersion:       "3.25",
		Arch:            "amd64",
		Hypervisor:      image.HypervisorQEMU,
		DiskFile:        "disk.raw",
		KernelFile:      "kernel",
		BootExtentsFile: "boot-extents.tar.zst",
		Version:         "2026-12-31T000000Z-1234567890",
	}
	mfBytes, err := json.MarshalIndent(&mf, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "manifest.json"), mfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	h, err := NewHandler(verDir, ServeOptions{BlockSize: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	srv := httptest.NewServer(h)
	defer srv.Close()

	ri, err := OpenHTTP(context.Background(), srv.Client(), srv.URL, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ri.Close()

	if ri.Spec.ID() != "linux-alpine-3.25-amd64" {
		t.Fatalf("Spec.ID() = %q, want linux-alpine-3.25-amd64", ri.Spec.ID())
	}
	gotKernel, err := os.ReadFile(ri.Image.Kernel)
	if err != nil || !bytes.Equal(gotKernel, kernelData) {
		t.Fatalf("fetched kernel = %q (%v), want %q", gotKernel, err, kernelData)
	}

	// Wait briefly for the tiny boot-extents.tar.zst background prefetch to finish.
	deadline := time.Now().Add(5 * time.Second)
	for !ri.Stats().BootExtentsDone && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Reading from [0, 64 KiB) must be satisfied from boot-extents with 0 /disk fetches.
	got := make([]byte, 64<<10)
	if _, err := ri.ReadAt(got, 0); err != nil {
		t.Fatalf("ReadAt boot extent: %v", err)
	}
	if !bytes.Equal(got, disk[:64<<10]) {
		t.Fatal("boot extent data mismatch")
	}
	if st := ri.Stats(); st.RangeFetches != 0 {
		t.Fatalf("RangeFetches after boot-extent read = %d, want 0", st.RangeFetches)
	}

	// 2. Reading from [256 KiB, 512 KiB) must fault 1 compressed block over /disk.
	got2 := make([]byte, 256<<10)
	if _, err := ri.ReadAt(got2, 256<<10); err != nil {
		t.Fatalf("ReadAt non-boot block: %v", err)
	}
	if !bytes.Equal(got2, disk[256<<10:512<<10]) {
		t.Fatal("non-boot block data mismatch")
	}
	st := ri.Stats()
	if st.RangeFetches != 1 {
		t.Fatalf("RangeFetches = %d, want 1", st.RangeFetches)
	}
	if st.WireBytes >= st.RawBytes {
		t.Fatalf("expected zstd compression: wire=%d raw=%d", st.WireBytes, st.RawBytes)
	}

	// 3. Re-reading from [256 KiB, 512 KiB) must hit the local block cache.
	if _, err := ri.ReadAt(got2[:4096], 256<<10); err != nil {
		t.Fatalf("cached ReadAt: %v", err)
	}
	if ri.Stats().CacheHits < 1 || ri.Stats().RangeFetches != 1 {
		t.Fatalf("expected cache hit with no extra fetch: %+v", ri.Stats())
	}

	// 4. Reading an all-zero block [512 KiB, 768 KiB) must elide payload bytes via X-All-Zero.
	wireBefore := ri.Stats().WireBytes
	got3 := make([]byte, 256<<10)
	for i := range got3 {
		got3[i] = 0xff
	}
	if _, err := ri.ReadAt(got3, 512<<10); err != nil {
		t.Fatalf("ReadAt zero block: %v", err)
	}
	if !isAllZero(got3) {
		t.Fatal("expected all-zero block")
	}
	if st := ri.Stats(); st.ZeroFetches != 1 || st.WireBytes != wireBefore {
		t.Fatalf("expected zero-elided fetch: before=%d stats=%+v", wireBefore, st)
	}

	// 5. Verify BaseImageSource opens cleanly for guestbd.
	bi, err := ri.Source()()
	if err != nil {
		t.Fatalf("Source(): %v", err)
	}
	if bi.Size() != diskSize {
		t.Fatalf("BaseImage.Size() = %d, want %d", bi.Size(), diskSize)
	}
	_ = bi.Close()
}

func TestPersistentDiskAndBootExtentsCache(t *testing.T) {
	dir := t.TempDir()
	cacheDir := t.TempDir()
	verDir := filepath.Join(dir, "2027-01-01T000000Z-abcdef1234")
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const diskSize = 1 << 20
	disk := make([]byte, diskSize)
	for i := 0; i < 64<<10; i++ {
		disk[i] = byte((i*13 + 5) & 0xff)
	}
	for i := 256 << 10; i < 512<<10; i++ {
		disk[i] = byte('a' + (i/4096)%26)
	}
	if err := os.WriteFile(filepath.Join(verDir, "disk.raw"), disk, 0o644); err != nil {
		t.Fatal(err)
	}
	kernelData := []byte("cached-kernel-bytes")
	if err := os.WriteFile(filepath.Join(verDir, "kernel"), kernelData, 0o644); err != nil {
		t.Fatal(err)
	}

	beFile, err := os.Create(filepath.Join(verDir, "boot-extents.tar.zst"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bootextents.Write(beFile, bootextents.Meta{
		OS:       "linux",
		Image:    "2027-01-01T000000Z-abcdef1234",
		Disk:     "disk.raw",
		DiskSize: diskSize,
	}, []bootextents.Extent{{Off: 0, Len: 64 << 10}}, bytes.NewReader(disk)); err != nil {
		t.Fatal(err)
	}
	if err := beFile.Close(); err != nil {
		t.Fatal(err)
	}

	mf := image.Manifest{
		Schema:          1,
		ID:              "windows-client-11-arm64",
		OS:              "windows",
		Distro:          "client",
		OSVersion:       "11",
		Arch:            "arm64",
		Hypervisor:      image.HypervisorQEMU,
		DiskFile:        "disk.raw",
		KernelFile:      "kernel",
		BootExtentsFile: "boot-extents.tar.zst",
		Version:         "2027-01-01T000000Z-abcdef1234",
	}
	mfBytes, err := json.MarshalIndent(&mf, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "manifest.json"), mfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	h, err := NewHandler(verDir, ServeOptions{BlockSize: 256 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	var diskReqs, beReqs, fileReqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/disk":
			diskReqs.Add(1)
		case "/boot-extents.tar.zst":
			beReqs.Add(1)
		default:
			if len(r.URL.Path) >= 7 && r.URL.Path[:7] == "/files/" {
				fileReqs.Add(1)
			}
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	// Cold run: populates persistent boot files, boot-extents, data block, and zero block.
	ri1, err := OpenHTTP(context.Background(), srv.Client(), srv.URL, OpenOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !ri1.Stats().BootExtentsDone && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ri1.Stats().BootExtentsFromCache {
		t.Fatal("cold run unexpectedly reported BootExtentsFromCache=true")
	}

	buf := make([]byte, 256<<10)
	if _, err := ri1.ReadAt(buf, 256<<10); err != nil {
		t.Fatalf("cold data block read: %v", err)
	}
	if !bytes.Equal(buf, disk[256<<10:512<<10]) {
		t.Fatal("cold data block mismatch")
	}
	zbuf := make([]byte, 256<<10)
	if _, err := ri1.ReadAt(zbuf, 512<<10); err != nil {
		t.Fatalf("cold zero block read: %v", err)
	}
	if !isAllZero(zbuf) {
		t.Fatal("cold zero block mismatch")
	}
	if err := ri1.Close(); err != nil {
		t.Fatalf("ri1.Close: %v", err)
	}
	if diskReqs.Load() != 2 || beReqs.Load() != 1 || fileReqs.Load() != 1 {
		t.Fatalf("cold HTTP counts: disk=%d be=%d files=%d, want 2/1/1", diskReqs.Load(), beReqs.Load(), fileReqs.Load())
	}

	// Warm run: must hit on-disk cache for boot files, boot-extents, data block, and zero block with 0 extra HTTP requests.
	diskReqs.Store(0)
	beReqs.Store(0)
	fileReqs.Store(0)

	ri2, err := OpenHTTP(context.Background(), srv.Client(), srv.URL, OpenOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer ri2.Close()

	gotKernel, err := os.ReadFile(ri2.Image.Kernel)
	if err != nil || !bytes.Equal(gotKernel, kernelData) {
		t.Fatalf("warm cached kernel = %q (%v), want %q", gotKernel, err, kernelData)
	}

	deadline = time.Now().Add(5 * time.Second)
	for !ri2.Stats().BootExtentsDone && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !ri2.Stats().BootExtentsFromCache {
		t.Fatalf("warm run expected BootExtentsFromCache=true, got stats %+v", ri2.Stats())
	}

	gotBE := make([]byte, 64<<10)
	if _, err := ri2.ReadAt(gotBE, 0); err != nil || !bytes.Equal(gotBE, disk[:64<<10]) {
		t.Fatalf("warm boot-extent read mismatch: err=%v", err)
	}
	gotData := make([]byte, 256<<10)
	if _, err := ri2.ReadAt(gotData, 256<<10); err != nil || !bytes.Equal(gotData, disk[256<<10:512<<10]) {
		t.Fatalf("warm cached data block mismatch: err=%v", err)
	}
	for i := range zbuf {
		zbuf[i] = 0xaa
	}
	if _, err := ri2.ReadAt(zbuf, 512<<10); err != nil || !isAllZero(zbuf) {
		t.Fatalf("warm cached zero block mismatch: err=%v", err)
	}

	st2 := ri2.Stats()
	if diskReqs.Load() != 0 || beReqs.Load() != 0 || fileReqs.Load() != 0 {
		t.Fatalf("warm run unexpectedly hit server: disk=%d be=%d files=%d", diskReqs.Load(), beReqs.Load(), fileReqs.Load())
	}
	if st2.RangeFetches != 0 || st2.WireBytes != 0 || st2.CacheHits < 2 {
		t.Fatalf("warm stats = %+v, want RangeFetches=0 WireBytes=0 CacheHits>=2", st2)
	}
}
