// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package bootextents

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type diskRead struct {
	off int64
	len int64
}

// testDisk is a SizeReaderAt over data that counts its reads and can be
// made slow or failing.
type testDisk struct {
	data  []byte
	delay time.Duration
	err   error // if non-nil, what reads return
	reads atomic.Int64

	mu        sync.Mutex
	readSpans []diskRead // each ReadAt call recorded by offset and length
}

func (d *testDisk) Size() int64 { return int64(len(d.data)) }

func (d *testDisk) ReadAt(p []byte, off int64) (int, error) {
	d.reads.Add(1)
	d.mu.Lock()
	d.readSpans = append(d.readSpans, diskRead{off: off, len: int64(len(p))})
	d.mu.Unlock()
	time.Sleep(d.delay)
	if d.err != nil {
		return 0, d.err
	}
	if off >= int64(len(d.data)) {
		return 0, io.EOF
	}
	n := copy(p, d.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (d *testDisk) takeReadSpans() []diskRead {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.readSpans
	d.readSpans = nil
	return out
}

// testDiskName is the disk image file name in testFile's boot extents.
const testDiskName = "disk.qcow2"

// testExtents are testFile's extents.
var testExtents = []Extent{
	{10 * PageSize, 3 * PageSize},
	{0, PageSize},
	{13 * PageSize, 2 * PageSize}, // adjoins the first, as a separate extent
	{40 * PageSize, PageSize},
}

// testFile returns a disk of 64 pages and a boot extents file of
// testExtents of it, for image "img".
func testFile(t testing.TB) (*testDisk, []byte) {
	t.Helper()
	disk := &testDisk{data: make([]byte, 64*PageSize)}
	rand.Read(disk.data)
	return disk, writeFile(t, disk, Meta{Disk: testDiskName}, testExtents)
}

// writeFile returns a boot extents file of extents of disk, with m's OS,
// Image, and DiskSize defaulted.
func writeFile(t testing.TB, disk *testDisk, m Meta, extents []Extent) []byte {
	t.Helper()
	if m.OS == "" {
		m.OS = "linux"
	}
	if m.Image == "" {
		m.Image = "img"
	}
	if m.DiskSize == 0 {
		m.DiskSize = disk.Size()
	}
	var buf bytes.Buffer
	if err := Write(&buf, m, extents, bytes.NewReader(disk.data)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func opener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

func readCheck(t *testing.T, r SizeReaderAt, disk *testDisk, off int64, n int) {
	t.Helper()
	got := make([]byte, n)
	if m, err := r.ReadAt(got, off); m != n || (err != nil && err != io.EOF) {
		t.Fatalf("ReadAt(%d, %d) = %d, %v", n, off, m, err)
	}
	if !bytes.Equal(got, disk.data[off:off+int64(n)]) {
		t.Fatalf("ReadAt(%d, %d): contents differ", n, off)
	}
}

// diskReads returns how many reads disk gets while f runs.
func diskReads(disk *testDisk, f func()) int64 {
	before := disk.reads.Load()
	f()
	return disk.reads.Load() - before
}

func TestPrefetchHits(t *testing.T) {
	disk, file := testFile(t)
	pf := StartPrefetch(opener(file), PrefetchOptions{Image: "img"})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	r := pf.Layer(testDiskName, disk)

	if n := diskReads(disk, func() {
		readCheck(t, r, disk, 0, PageSize)
		readCheck(t, r, disk, 10*PageSize, 2*PageSize)
		readCheck(t, r, disk, 12*PageSize+100, 2*PageSize) // unaligned, across two extents
		readCheck(t, r, disk, 40*PageSize+7, 10)
	}); n != 0 {
		t.Errorf("%d disk reads for prefetched pages; want 0", n)
	}

	// Unprefetched pages come from the disk.
	if n := diskReads(disk, func() {
		readCheck(t, r, disk, 20*PageSize, PageSize)
		// Only the first 100 bytes of page 14 were consumed above, so the rest
		// of page 14 is still in memory while page 15 comes from disk.
		readCheck(t, r, disk, 14*PageSize+100, 2*PageSize-100)
	}); n != 2 {
		t.Errorf("%d disk reads; want 2", n)
	}
}

func TestPrefetchTrimSplitAndDrop(t *testing.T) {
	disk, file := testFile(t)
	pf := StartPrefetch(opener(file), PrefetchOptions{})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	r := pf.Layer(testDiskName, disk)

	// Reading the middle page of the 3-page extent (pages 10..12) splits it
	// into two extents (page 10 and page 12) and drops page 11 immediately.
	if n := diskReads(disk, func() { readCheck(t, r, disk, 11*PageSize, PageSize) }); n != 0 {
		t.Fatalf("initial read of page 11 caused %d disk reads; want 0", n)
	}
	if n := diskReads(disk, func() { readCheck(t, r, disk, 11*PageSize, PageSize) }); n != 1 {
		t.Fatalf("re-read of consumed page 11 caused %d disk reads; want 1", n)
	}

	// Both remaining pieces (page 10 and page 12) still hit memory.
	if n := diskReads(disk, func() {
		readCheck(t, r, disk, 10*PageSize, PageSize/2) // prefix trim
		readCheck(t, r, disk, 10*PageSize+PageSize/2, PageSize/2)
		readCheck(t, r, disk, 12*PageSize+PageSize/2, PageSize/2) // suffix trim
		readCheck(t, r, disk, 12*PageSize, PageSize/2)
	}); n != 0 {
		t.Fatalf("reads of split pieces caused %d disk reads; want 0", n)
	}

	// Re-reading the whole original extent now goes to disk in one read.
	disk.takeReadSpans()
	readCheck(t, r, disk, 10*PageSize, 3*PageSize)
	got := disk.takeReadSpans()
	want := []diskRead{{off: 10 * PageSize, len: 3 * PageSize}}
	if !slices.Equal(got, want) {
		t.Fatalf("disk spans after drop = %+v, want %+v", got, want)
	}
}

func TestPrefetchPartialOverlap(t *testing.T) {
	disk, file := testFile(t)
	pf := StartPrefetch(opener(file), PrefetchOptions{Image: "img"})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	r := pf.Layer(testDiskName, disk)

	// Read pages 0..11: page 0 and pages 10..11 are prefetched, while pages 1..9
	// are not and must be fetched in one coalesced disk read.
	readCheck(t, r, disk, 0, 12*PageSize)
	got := disk.takeReadSpans()
	want := []diskRead{{off: 1 * PageSize, len: 9 * PageSize}}
	if !slices.Equal(got, want) {
		t.Fatalf("disk spans for pages 0..11 = %+v, want %+v", got, want)
	}
	if !pf.active.Load() {
		t.Fatal("active is false while unread extents remain")
	}

	// Unaligned read across pages 12..15: pages 12, 13, 14 are prefetched across
	// two adjoining extents, while page 15 (minus 100 bytes) comes from disk.
	readCheck(t, r, disk, 12*PageSize+100, 4*PageSize-200)
	got = disk.takeReadSpans()
	want = []diskRead{{off: 15 * PageSize, len: PageSize - 100}}
	if !slices.Equal(got, want) {
		t.Fatalf("disk spans for unaligned pages 12..15 = %+v, want %+v", got, want)
	}

	// First 100 bytes of page 12 were not read yet; reading them hits memory.
	if n := diskReads(disk, func() { readCheck(t, r, disk, 12*PageSize, 100) }); n != 0 {
		t.Fatalf("unread prefix of page 12 caused %d disk reads; want 0", n)
	}
	if !pf.active.Load() {
		t.Fatal("active is false while page 40 is still unread")
	}

	// Read pages 39..41: page 40 is prefetched, flanked by two unprefetched pages.
	readCheck(t, r, disk, 39*PageSize, 3*PageSize)
	got = disk.takeReadSpans()
	want = []diskRead{
		{off: 39 * PageSize, len: PageSize},
		{off: 41 * PageSize, len: PageSize},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("disk spans for pages 39..41 = %+v, want %+v", got, want)
	}

	// All extents have now been consumed, so the lock-free fast path is active.
	if pf.active.Load() {
		t.Fatal("active is true after consuming all extents")
	}
	readCheck(t, r, disk, 0, 64*PageSize)
	got = disk.takeReadSpans()
	want = []diskRead{{off: 0, len: 64 * PageSize}}
	if !slices.Equal(got, want) {
		t.Fatalf("disk spans after exhaustion = %+v, want %+v", got, want)
	}
}

func TestPrefetchPartialPastEOF(t *testing.T) {
	disk := &testDisk{data: make([]byte, 3*PageSize+100)}
	rand.Read(disk.data)
	file := writeFile(t, disk, Meta{Disk: testDiskName}, []Extent{{2 * PageSize, PageSize + 100}})
	pf := StartPrefetch(opener(file), PrefetchOptions{})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	r := pf.Layer(testDiskName, disk)

	buf := make([]byte, 3*PageSize)
	n, err := r.ReadAt(buf, PageSize)
	wantN := 2*PageSize + 100
	if n != wantN || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt past EOF = %d, %v; want %d, io.EOF", n, err, wantN)
	}
	if !bytes.Equal(buf[:n], disk.data[PageSize:]) {
		t.Fatal("ReadAt past EOF content mismatch")
	}
	got := disk.takeReadSpans()
	want := []diskRead{{off: PageSize, len: PageSize}}
	if !slices.Equal(got, want) {
		t.Fatalf("disk spans = %+v, want %+v", got, want)
	}
}

func TestPrefetchPartialDiskErrorPreservesExtents(t *testing.T) {
	disk, file := testFile(t)
	pf := StartPrefetch(opener(file), PrefetchOptions{})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	diskErr := errors.New("disk read failed")
	disk.err = diskErr
	r := pf.Layer(testDiskName, disk)

	// Read pages 9..10: page 9 fails on disk, page 10 is prefetched.
	// Page 10 must remain in memory for retry since the read failed.
	buf := make([]byte, 2*PageSize)
	n, err := r.ReadAt(buf, 9*PageSize)
	if n != 0 || !errors.Is(err, diskErr) {
		t.Fatalf("ReadAt = %d, %v; want 0, %v", n, err, diskErr)
	}

	disk.err = nil
	if n := diskReads(disk, func() { readCheck(t, r, disk, 10*PageSize, PageSize) }); n != 0 {
		t.Fatalf("retry of page 10 after failed gap read caused %d disk reads; want 0", n)
	}
}

func TestPrefetchReadsWhileLoading(t *testing.T) {
	disk, file := testFile(t)
	gate := make(chan struct{})
	pf := StartPrefetch(func() (io.ReadCloser, error) {
		<-gate
		return io.NopCloser(bytes.NewReader(file)), nil
	}, PrefetchOptions{})
	r := pf.Layer(testDiskName, disk)

	// Before loading finishes, reads go directly to disk without leaking goroutines.
	before := runtime.NumGoroutine()
	if n := diskReads(disk, func() {
		for i := range 20 {
			readCheck(t, r, disk, int64(i%64)*PageSize, PageSize)
		}
	}); n != 20 {
		t.Fatalf("%d disk reads while loading; want 20", n)
	}
	if got := runtime.NumGoroutine(); got > before+2 {
		t.Fatalf("%d goroutines after reads while loading; started with %d", got, before)
	}

	// Once loading finishes, prefetched extents serve from memory.
	close(gate)
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	if n := diskReads(disk, func() { readCheck(t, r, disk, 10*PageSize, 3*PageSize) }); n != 0 {
		t.Fatalf("%d disk reads after load; want 0", n)
	}
}

func TestPrefetchStreamingPartialPopulation(t *testing.T) {
	// Use incompressible extents larger than zstd's 128 KiB block size so
	// extent 0 arrives and serves hits while extents 1 and 2 are still blocked
	// in the tar stream.
	disk := &testDisk{data: make([]byte, 300*PageSize)}
	rand.Read(disk.data)
	extents := []Extent{
		{0, 64 * PageSize},
		{100 * PageSize, 64 * PageSize},
		{200 * PageSize, 64 * PageSize},
	}
	file := writeFile(t, disk, Meta{Disk: testDiskName}, extents)

	// Feed enough of the compressed stream for meta.json, extents.csv, and
	// extent 0 to decode, then hold back the rest until gate closes.
	split := len(file) / 2
	gate := make(chan struct{})
	pr, pw := io.Pipe()
	go func() {
		pw.Write(file[:split])
		<-gate
		pw.Write(file[split:])
		pw.Close()
	}()

	pf := StartPrefetch(func() (io.ReadCloser, error) { return pr, nil }, PrefetchOptions{})
	r := pf.Layer(testDiskName, disk)

	// Wait until extent 0 has been populated while extent 2 is still nil.
	deadline := time.Now().Add(5 * time.Second)
	for {
		pf.mu.RLock()
		ready := len(pf.extents) == 3 && pf.extents[0].data != nil && pf.extents[2].data == nil
		pf.mu.RUnlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("timed out waiting for extent 0 to populate")
		}
		time.Sleep(time.Millisecond)
	}

	// Extent 0 hits memory immediately even though the tar stream is still blocked.
	if n := diskReads(disk, func() { readCheck(t, r, disk, 0, 64*PageSize) }); n != 0 {
		close(gate)
		t.Fatalf("extent 0 caused %d disk reads while stream was mid-flight; want 0", n)
	}

	// Reading the first 2 pages of unarrived extent 1 goes straight to disk
	// without blocking on gate, and trims those 2 pages from the placeholder.
	if n := diskReads(disk, func() { readCheck(t, r, disk, 100*PageSize, 2*PageSize) }); n != 1 {
		close(gate)
		t.Fatalf("partial read of unarrived extent 1 caused %d disk reads; want 1", n)
	}

	// Reading all of unarrived extent 2 goes straight to disk and deletes its
	// placeholder so the tar reader discards it when it arrives.
	if n := diskReads(disk, func() { readCheck(t, r, disk, 200*PageSize, 64*PageSize) }); n != 1 {
		close(gate)
		t.Fatalf("full read of unarrived extent 2 caused %d disk reads; want 1", n)
	}

	// Release the rest of the stream and wait for it to finish.
	close(gate)
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}

	// Extent 2 was already consumed before arrival, so it must not remain in memory.
	if pf.hasOverlap(200*PageSize, 264*PageSize) {
		t.Fatal("extent 2 was retained in memory even though guest read it before arrival")
	}

	// The remaining 62 pages of extent 1 arrived and must hit memory with 0 disk reads.
	if n := diskReads(disk, func() { readCheck(t, r, disk, 102*PageSize, 62*PageSize) }); n != 0 {
		t.Fatalf("remaining pages of extent 1 caused %d disk reads; want 0", n)
	}
	if pf.active.Load() {
		t.Fatal("active is true after all extents were consumed")
	}
}

func TestPrefetchConcurrentReads(t *testing.T) {
	disk, file := testFile(t)
	pf := StartPrefetch(opener(file), PrefetchOptions{})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	r := pf.Layer(testDiskName, disk)

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 64 {
				off := int64((i+g)%64) * PageSize
				n := min(3*PageSize, int(disk.Size()-off))
				readCheck(t, r, disk, off, n)
			}
		})
	}
	wg.Wait()
	if pf.active.Load() {
		t.Fatal("active is true after reading entire disk")
	}
}

func TestPrefetchStreamFails(t *testing.T) {
	disk, file := testFile(t)
	pr, pw := io.Pipe()
	go func() {
		pw.Write(file[:len(file)/2])
		time.Sleep(20 * time.Millisecond)
		pw.CloseWithError(errors.New("connection reset"))
	}()
	pf := StartPrefetch(func() (io.ReadCloser, error) { return pr, nil }, PrefetchOptions{})
	r := pf.Layer(testDiskName, disk)
	for _, off := range []int64{0, 10 * PageSize, 13 * PageSize, 40 * PageSize} {
		readCheck(t, r, disk, off, PageSize)
	}
	if pf.Err() == nil {
		t.Error("no error from a failed stream")
	}
	if pf.active.Load() {
		t.Error("active is true after failed stream")
	}
	readCheck(t, r, disk, 40*PageSize, PageSize)
}

func TestPrefetchIgnored(t *testing.T) {
	// ignored checks that the boot extents in file are ignored, with an
	// error from the stream containing want if non-empty.
	ignored := func(t *testing.T, disk *testDisk, name string, file []byte, opts PrefetchOptions, want string) {
		t.Helper()
		pf := StartPrefetch(opener(file), opts)
		err := pf.Err()
		if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("err = %v; want one containing %q", err, want)
		}
		if n := diskReads(disk, func() { readCheck(t, pf.Layer(name, disk), disk, 0, PageSize) }); n != 1 {
			t.Error("read didn't go to the disk")
		}
	}
	t.Run("other-image", func(t *testing.T) {
		disk, file := testFile(t)
		ignored(t, disk, testDiskName, file, PrefetchOptions{Image: "other"}, "image")
	})
	t.Run("other-disk-name", func(t *testing.T) {
		disk, file := testFile(t)
		pf := StartPrefetch(opener(file), PrefetchOptions{})
		if err := pf.Err(); err != nil {
			t.Fatal(err)
		}
		ly := pf.Layer("vm-state-overlay.qcow2", disk).(*layer)
		if n := diskReads(disk, func() { readCheck(t, ly, disk, 0, PageSize) }); n != 1 {
			t.Error("read didn't go to the disk")
		}
		if !ly.bypass.Load() {
			t.Error("bypass not set for mismatched disk name")
		}
	})
	t.Run("other-size", func(t *testing.T) {
		disk, file := testFile(t)
		bigger := &testDisk{data: append(bytes.Clone(disk.data), make([]byte, PageSize)...)}
		ignored(t, bigger, testDiskName, file, PrefetchOptions{}, "")
	})
	t.Run("no-disk-name", func(t *testing.T) {
		disk, _ := testFile(t)
		ignored(t, disk, testDiskName, writeFile(t, disk, Meta{}, testExtents), PrefetchOptions{}, "name")
	})
	t.Run("unaligned", func(t *testing.T) {
		disk, _ := testFile(t)
		file := writeFile(t, disk, Meta{Disk: testDiskName}, []Extent{{1000, PageSize}})
		ignored(t, disk, testDiskName, file, PrefetchOptions{}, "malformed")
	})
	t.Run("partial-page", func(t *testing.T) {
		disk, _ := testFile(t)
		file := writeFile(t, disk, Meta{Disk: testDiskName}, []Extent{{0, 100}})
		ignored(t, disk, testDiskName, file, PrefetchOptions{}, "malformed")
	})
	t.Run("duplicate-page", func(t *testing.T) {
		disk, _ := testFile(t)
		file := writeFile(t, disk, Meta{Disk: testDiskName}, []Extent{{0, 2 * PageSize}, {PageSize, PageSize}})
		ignored(t, disk, testDiskName, file, PrefetchOptions{}, "twice")
	})
	t.Run("too-big", func(t *testing.T) {
		defer func(old int64) { maxPrefetchBytes = old }(maxPrefetchBytes)
		maxPrefetchBytes = 2 * PageSize // the file has 7 pages
		disk, file := testFile(t)
		ignored(t, disk, testDiskName, file, PrefetchOptions{}, "limit")
	})
	t.Run("empty-extents", func(t *testing.T) {
		disk, _ := testFile(t)
		file := writeFile(t, disk, Meta{Disk: testDiskName}, nil)
		pf := StartPrefetch(opener(file), PrefetchOptions{})
		if err := pf.Err(); err != nil {
			t.Fatal(err)
		}
		if pf.active.Load() {
			t.Fatal("active is true for empty extents")
		}
	})
	t.Run("open-fails", func(t *testing.T) {
		disk, _ := testFile(t)
		pf := StartPrefetch(func() (io.ReadCloser, error) { return nil, errors.New("no such file") }, PrefetchOptions{})
		readCheck(t, pf.Layer(testDiskName, disk), disk, 0, PageSize)
		if pf.Err() == nil {
			t.Fatal("expected error from open failure")
		}
		if pf.active.Load() {
			t.Fatal("active is true after failed open")
		}
	})
}

// TestPrefetchFinalPartialPage checks that an extent ending within a page
// at the end of a disk whose size isn't a multiple of PageSize is served.
func TestPrefetchFinalPartialPage(t *testing.T) {
	disk := &testDisk{data: make([]byte, 3*PageSize+100)}
	rand.Read(disk.data)
	file := writeFile(t, disk, Meta{Disk: testDiskName}, []Extent{{2 * PageSize, PageSize + 100}})
	pf := StartPrefetch(opener(file), PrefetchOptions{})
	if err := pf.Err(); err != nil {
		t.Fatal(err)
	}
	r := pf.Layer(testDiskName, disk)
	if n := diskReads(disk, func() { readCheck(t, r, disk, 3*PageSize, 100) }); n != 0 {
		t.Errorf("%d disk reads; want 0", n)
	}
}

func TestCheckExtents(t *testing.T) {
	const disk = 10*PageSize + 100 // not a multiple of PageSize
	tests := []struct {
		name    string
		extents []Extent
		wantErr string
	}{
		{"ok", []Extent{{0, PageSize}, {4 * PageSize, 2 * PageSize}}, ""},
		{"final-partial-page", []Extent{{9 * PageSize, PageSize + 100}}, ""},
		{"unaligned-offset", []Extent{{100, PageSize}}, "malformed"},
		{"partial-page-not-at-end", []Extent{{0, PageSize + 1}}, "malformed"},
		{"past-end", []Extent{{10 * PageSize, PageSize}}, "malformed"},
		{"negative-offset", []Extent{{-PageSize, PageSize}}, "malformed"},
		{"zero-length", []Extent{{0, 0}}, "malformed"},
		{"negative-length", []Extent{{PageSize, -PageSize}}, "malformed"},
		{"offset-overflow", []Extent{{math.MaxInt64 &^ (PageSize - 1), PageSize}}, "malformed"},
		{"duplicate-page", []Extent{{0, 2 * PageSize}, {PageSize, PageSize}}, "twice"},
		{"too-big", []Extent{{0, 10 * PageSize}}, "limit"},
	}
	defer func(old int64) { maxPrefetchBytes = old }(maxPrefetchBytes)
	maxPrefetchBytes = 9 * PageSize
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkExtents(tt.extents, disk)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v; want one containing %q", err, tt.wantErr)
			}
		})
	}
}

type nopDisk struct{ size int64 }

func (d nopDisk) Size() int64                             { return d.size }
func (d nopDisk) ReadAt(p []byte, off int64) (int, error) { return len(p), nil }

func BenchmarkLayerRead(b *testing.B) {
	// Build a disk with 1,000 non-overlapping extents (similar to Linux boot extents).
	const numExtents = 1000
	disk := &testDisk{data: make([]byte, (numExtents*4+128)*PageSize)}
	extents := make([]Extent, numExtents)
	for i := range numExtents {
		extents[i] = Extent{Off: int64(i*4) * PageSize, Len: PageSize}
	}
	file := writeFile(b, disk, Meta{Disk: testDiskName}, extents)

	b.Run("miss_with_1000_extents_remaining", func(b *testing.B) {
		pf := StartPrefetch(opener(file), PrefetchOptions{})
		if err := pf.Err(); err != nil {
			b.Fatal(err)
		}
		r := pf.Layer(testDiskName, disk)
		r.(*layer).disk = nopDisk{size: int64(len(disk.data))}
		buf := make([]byte, 64*PageSize) // 256 KiB read past all extents
		missOff := int64(numExtents*4) * PageSize
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := r.ReadAt(buf, missOff); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("after_all_consumed", func(b *testing.B) {
		smallFile := writeFile(b, disk, Meta{Disk: testDiskName}, []Extent{{0, PageSize}})
		pf := StartPrefetch(opener(smallFile), PrefetchOptions{})
		if err := pf.Err(); err != nil {
			b.Fatal(err)
		}
		r := pf.Layer(testDiskName, disk)
		buf := make([]byte, 64*PageSize)
		if _, err := r.ReadAt(buf[:PageSize], 0); err != nil {
			b.Fatal(err)
		}
		if pf.active.Load() {
			b.Fatal("expected active to be false")
		}
		r.(*layer).disk = nopDisk{size: int64(len(disk.data))}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := r.ReadAt(buf, 0); err != nil {
				b.Fatal(err)
			}
		}
	})
}
