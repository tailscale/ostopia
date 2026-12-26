// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package oci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bradfitz/qcow2"
	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/image"
)

// LazyDiskStats is a point-in-time snapshot of a [LazyDisk]'s OCI download,
// prefetch, and local cache activity.
type LazyDiskStats struct {
	BlockSize             int64
	RangeFetches          int64
	PendingFetches        int64
	CacheHits             int64
	BytesFetched          int64
	BootExtentsBytesRead  int64
	BootExtentsTotalBytes int64
	BootExtentsFromCache  bool
	BootExtentsDone       bool
}

// LazyDisk provides a verified, lazily-faulted logical disk view over an OCI
// VM image.
//
// Startup downloads only the compact blockhashes layer (and starts streaming
// boot-extents.tar.zst in the background if present). Logical reads hit the
// bootextents RAM prefetcher first, then decode QCOW2 clusters via
// [github.com/bradfitz/qcow2], faulting in physical disk.qcow2 blocks via HTTP
// Range against the 64 MiB OCI chunk blobs, verifying every block's SHA-256
// against the blockhashes layer, and caching verified blocks in a local sparse
// file under cacheDir.
type LazyDisk struct {
	img            *Image
	phys           *VerifiedRangeReader
	qcow           *qcow2.Image
	prefetch       *bootextents.Prefetch
	prefetchCancel context.CancelFunc
	logical        bootextents.SizeReaderAt

	beTotal     int64
	beRead      atomic.Int64
	beFromCache atomic.Bool
	beDone      atomic.Bool
}

// OpenLazyDisk opens img for immediate lazy booting, using cacheDir to persist
// verified physical blocks and the blockhashes index across boots.
func (img *Image) OpenLazyDisk(ctx context.Context, cacheDir string) (*LazyDisk, error) {
	if img.BlockHashes == nil || img.BlockSize <= 0 {
		return nil, errors.New("oci: image has no blockhashes layer; lazy verified reads require blockhashes")
	}

	phys, err := img.OpenVerifiedRangeReader(ctx, cacheDir)
	if err != nil {
		return nil, err
	}

	q, err := qcow2.Open(phys)
	if err != nil {
		phys.Close()
		return nil, fmt.Errorf("oci: opening qcow2 over verified range reader: %w", err)
	}

	ld := &LazyDisk{
		img:     img,
		phys:    phys,
		qcow:    q,
		logical: q,
	}
	if img.BootExtents != nil {
		beDesc := *img.BootExtents
		ld.beTotal = beDesc.Size
		beCachePath := filepath.Join(img.imageCacheDir(cacheDir), filepath.Base(bootextents.FileName))
		pfCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		ld.prefetchCancel = cancel
		ld.prefetch = bootextents.StartPrefetch(func() (io.ReadCloser, error) {
			return openCachedVerifiedBlobStream(pfCtx, img.rc, beDesc.Digest, beDesc.Size, beCachePath, &ld.beRead, &ld.beFromCache, &ld.beDone)
		}, bootextents.PrefetchOptions{})
		ld.logical = ld.prefetch.Layer(img.DiskFile, q)
	}
	return ld, nil
}

// Stats returns a snapshot of d's live block-fetch, cache, and boot-extents
// progress counters.
func (d *LazyDisk) Stats() LazyDiskStats {
	return LazyDiskStats{
		BlockSize:             d.phys.blockSize,
		RangeFetches:          d.phys.RangeFetches.Load(),
		PendingFetches:        d.phys.PendingFetches.Load(),
		CacheHits:             d.phys.CacheHits.Load(),
		BytesFetched:          d.phys.BytesFetched.Load(),
		BootExtentsBytesRead:  d.beRead.Load(),
		BootExtentsTotalBytes: d.beTotal,
		BootExtentsFromCache:  d.beFromCache.Load(),
		BootExtentsDone:       d.beDone.Load(),
	}
}

// Size returns the logical virtual disk size in bytes.
func (d *LazyDisk) Size() int64 { return d.logical.Size() }

// ReadAt reads logical virtual disk bytes at off.
func (d *LazyDisk) ReadAt(p []byte, off int64) (int, error) { return d.logical.ReadAt(p, off) }

// PhysicalReader returns the underlying verified physical disk.qcow2 reader.
func (d *LazyDisk) PhysicalReader() *VerifiedRangeReader { return d.phys }

// Prefetch returns the background boot-extents prefetcher, or nil if the image
// has no boot-extents layer.
func (d *LazyDisk) Prefetch() *bootextents.Prefetch { return d.prefetch }

// Close stops any active boot-extents prefetch, flushes cache metadata, and
// closes the local sparse cache file.
func (d *LazyDisk) Close() error {
	if d.prefetchCancel != nil {
		d.prefetchCancel()
	}
	return d.phys.Close()
}

// VerifiedRangeReader implements [io.ReaderAt] over the physical disk.qcow2
// byte stream of an OCI [Image], fetching missing blocks via HTTP Range,
// verifying every block's SHA-256 against the verified blockhashes layer, and
// persisting fetched blocks into a local sparse cache file + bitset.
type VerifiedRangeReader struct {
	img        *Image
	blockSize  int64
	numBlocks  int64
	hashes     []byte // packed numBlocks * 32 bytes
	cacheFile  *os.File
	bitsetPath string

	mu         sync.Mutex
	present    []byte // 1 bit per block
	dirtyCount int
	inflight   map[int64]*blockFetch

	RangeFetches   atomic.Int64
	PendingFetches atomic.Int64
	CacheHits      atomic.Int64
	BytesFetched   atomic.Int64
}

type blockFetch struct {
	done chan struct{}
	err  error
}

// imageCacheDir returns the per-manifest subdirectory under cacheDir.
func (img *Image) imageCacheDir(cacheDir string) string {
	key := strings.TrimPrefix(img.ManifestDigest, "sha256:")
	if len(key) > 16 {
		key = key[:16]
	}
	return filepath.Join(cacheDir, key)
}

// FetchBootFiles downloads and SHA-256-verifies only the small boot-critical
// files (kernel, kernel.efi, initrd) into cacheDir, reusing already-verified
// cached copies. It does not download any disk chunks.
func (img *Image) FetchBootFiles(ctx context.Context, cacheDir string) (*image.Image, error) {
	return img.FetchBootFilesProgress(ctx, cacheDir, nil)
}

// FetchBootFilesProgress behaves like [Image.FetchBootFiles] and invokes
// onProgress (if non-nil) as each uncached boot file streams from the registry.
func (img *Image) FetchBootFilesProgress(ctx context.Context, cacheDir string, onProgress func(name string, done, total int64)) (*image.Image, error) {
	dir := img.imageCacheDir(cacheDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	out := &image.Image{
		Manifest: img.Manifest,
	}
	fetchOne := func(desc *Descriptor, fallback string) (string, error) {
		if desc == nil {
			return "", nil
		}
		name := desc.Annotations[AnnotTitle]
		if name == "" {
			name = fallback
		}
		if name == "" {
			return "", fmt.Errorf("oci: boot layer %s has no filename", desc.Digest)
		}
		dst := filepath.Join(dir, filepath.Base(name))
		if _, err := loadVerifiedFile(dst, desc.Digest, desc.Size); err == nil {
			return dst, nil
		}
		if err := fetchVerifiedBlobToFileProgress(ctx, img.rc, desc.Digest, desc.Size, dst, func(done int64) {
			if onProgress != nil {
				onProgress(name, done, desc.Size)
			}
		}); err != nil {
			return "", fmt.Errorf("oci: fetching %s: %w", name, err)
		}
		return dst, nil
	}
	var err error
	if out.Kernel, err = fetchOne(img.Kernel, img.Manifest.KernelFile); err != nil {
		return nil, err
	}
	if out.EFIKernel, err = fetchOne(img.EFIKernel, img.Manifest.EFIKernelFile); err != nil {
		return nil, err
	}
	if out.Initrd, err = fetchOne(img.Initrd, img.Manifest.InitrdFile); err != nil {
		return nil, err
	}
	return out, nil
}

// OpenVerifiedRangeReader fetches (or loads from cacheDir) the verified
// blockhashes layer and returns a [VerifiedRangeReader] over the physical
// disk.qcow2 file.
func (img *Image) OpenVerifiedRangeReader(ctx context.Context, cacheDir string) (*VerifiedRangeReader, error) {
	if img.BlockHashes == nil || img.BlockSize <= 0 {
		return nil, errors.New("oci: image has no blockhashes layer")
	}

	dir := img.imageCacheDir(cacheDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}

	// Load or fetch the verified blockhashes index.
	bhPath := filepath.Join(dir, "blockhashes.bin")
	hashes, err := loadVerifiedFile(bhPath, img.BlockHashes.Digest, img.BlockHashes.Size)
	if err != nil {
		hashes, err = fetchVerifiedBlob(ctx, img.rc, img.BlockHashes.Digest, img.BlockHashes.Size)
		if err != nil {
			return nil, fmt.Errorf("oci: fetching blockhashes layer: %w", err)
		}
		_ = os.WriteFile(bhPath+".tmp", hashes, 0644)
		_ = os.Rename(bhPath+".tmp", bhPath)
	}

	numBlocks := (img.DiskSize + img.BlockSize - 1) / img.BlockSize
	if int64(len(hashes)) != numBlocks*sha256.Size {
		return nil, fmt.Errorf("oci: blockhashes length %d != want %d", len(hashes), numBlocks*sha256.Size)
	}

	cachePath := filepath.Join(dir, "disk.qcow2")
	f, err := os.OpenFile(cachePath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.Size() != img.DiskSize {
		if err := f.Truncate(img.DiskSize); err != nil {
			f.Close()
			return nil, err
		}
	}

	bitsetLen := int((numBlocks + 7) / 8)
	bitsetPath := filepath.Join(dir, "blocks.bitset")
	present := make([]byte, bitsetLen)
	if saved, err := os.ReadFile(bitsetPath); err == nil && len(saved) == bitsetLen {
		copy(present, saved)
	}

	return &VerifiedRangeReader{
		img:        img,
		blockSize:  img.BlockSize,
		numBlocks:  numBlocks,
		hashes:     hashes,
		cacheFile:  f,
		bitsetPath: bitsetPath,
		present:    present,
		inflight:   make(map[int64]*blockFetch),
	}, nil
}

// Size returns the physical disk.qcow2 size in bytes.
func (r *VerifiedRangeReader) Size() int64 { return r.img.DiskSize }

// ReadAt reads physical disk.qcow2 bytes starting at off, faulting in and
// SHA-256-verifying any uncached blocks on demand.
func (r *VerifiedRangeReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("oci: negative ReadAt offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.img.DiskSize {
		return 0, io.EOF
	}

	want := int(min(int64(len(p)), r.img.DiskSize-off))
	firstBlock := off / r.blockSize
	lastBlock := (off + int64(want) - 1) / r.blockSize

	for blk := firstBlock; blk <= lastBlock; blk++ {
		if err := r.ensureBlock(context.Background(), blk); err != nil {
			return 0, err
		}
	}

	n, err := r.cacheFile.ReadAt(p[:want], off)
	if err != nil && err != io.EOF {
		return n, err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *VerifiedRangeReader) ensureBlock(ctx context.Context, blk int64) error {
	r.mu.Lock()
	if r.hasBitLocked(blk) {
		r.mu.Unlock()
		r.CacheHits.Add(1)
		return nil
	}
	if f, ok := r.inflight[blk]; ok {
		r.mu.Unlock()
		<-f.done
		return f.err
	}
	f := &blockFetch{done: make(chan struct{})}
	r.inflight[blk] = f
	r.mu.Unlock()

	err := r.fetchAndVerifyBlock(ctx, blk)

	shouldFlush := false
	r.mu.Lock()
	if err == nil {
		r.setBitLocked(blk)
		r.dirtyCount++
		shouldFlush = r.dirtyCount >= 32
	}
	f.err = err
	delete(r.inflight, blk)
	close(f.done)
	r.mu.Unlock()
	if shouldFlush {
		_ = r.Flush()
	}
	return err
}

func (r *VerifiedRangeReader) fetchAndVerifyBlock(ctx context.Context, blk int64) error {
	physOff := blk * r.blockSize
	blkLen := min(r.blockSize, r.img.DiskSize-physOff)

	ch, err := r.chunkForOffset(physOff)
	if err != nil {
		return err
	}
	inChunkOff := physOff - ch.Offset
	if inChunkOff+blkLen > ch.Size {
		return fmt.Errorf("oci: block %d crosses chunk %d boundary", blk, ch.Index)
	}

	r.PendingFetches.Add(1)
	buf, err := r.img.rc.getBlobRange(ctx, ch.Digest, inChunkOff, blkLen)
	r.PendingFetches.Add(-1)
	if err != nil {
		return fmt.Errorf("oci: fetching block %d (chunk %d offset %d): %w", blk, ch.Index, inChunkOff, err)
	}
	r.RangeFetches.Add(1)
	r.BytesFetched.Add(int64(len(buf)))

	got := sha256.Sum256(buf)
	want := r.hashes[blk*sha256.Size : (blk+1)*sha256.Size]
	if !bytes.Equal(got[:], want) {
		return fmt.Errorf("oci: block %d SHA-256 mismatch: got %s, want %s",
			blk, hex.EncodeToString(got[:]), hex.EncodeToString(want))
	}

	if _, err := r.cacheFile.WriteAt(buf, physOff); err != nil {
		return fmt.Errorf("oci: caching block %d: %w", blk, err)
	}
	return nil
}

func (r *VerifiedRangeReader) chunkForOffset(off int64) (Chunk, error) {
	lo, hi := 0, len(r.img.Chunks)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if r.img.Chunks[mid].Offset+r.img.Chunks[mid].Size <= off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(r.img.Chunks) || off < r.img.Chunks[lo].Offset {
		return Chunk{}, fmt.Errorf("oci: offset %d out of range", off)
	}
	return r.img.Chunks[lo], nil
}

func (r *VerifiedRangeReader) hasBitLocked(blk int64) bool {
	return (r.present[blk/8] & (1 << (uint(blk) % 8))) != 0
}

func (r *VerifiedRangeReader) setBitLocked(blk int64) {
	r.present[blk/8] |= 1 << (uint(blk) % 8)
}

// Flush persists the local presence bitset atomically so subsequent opens reuse
// cached blocks.
func (r *VerifiedRangeReader) Flush() error {
	r.mu.Lock()
	if r.dirtyCount == 0 {
		r.mu.Unlock()
		return nil
	}
	snap := bytes.Clone(r.present)
	r.dirtyCount = 0
	r.mu.Unlock()

	tmp := r.bitsetPath + ".tmp"
	if err := os.WriteFile(tmp, snap, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, r.bitsetPath)
}

// Close flushes the presence bitset and closes the local sparse cache file.
func (r *VerifiedRangeReader) Close() error {
	ferr := r.Flush()
	cerr := r.cacheFile.Close()
	if ferr != nil {
		return ferr
	}
	return cerr
}

func loadVerifiedFile(p, wantDigest string, wantSize int64) ([]byte, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	if int64(len(b)) != wantSize {
		return nil, fmt.Errorf("size %d != want %d", len(b), wantSize)
	}
	if got := sha256Digest(b); got != wantDigest {
		return nil, fmt.Errorf("digest %s != want %s", got, wantDigest)
	}
	return b, nil
}

// openCachedVerifiedBlobStream opens cachePath when already present on disk
// (verifying its SHA-256 and size as it streams), or otherwise streams digest
// from rc while tee-writing to a temp file and atomically renaming it into
// cachePath once the SHA-256 and size verify on EOF.
func openCachedVerifiedBlobStream(
	ctx context.Context,
	rc *repoClient,
	digest string,
	wantSize int64,
	cachePath string,
	readCounter *atomic.Int64,
	fromCache *atomic.Bool,
	doneFlag *atomic.Bool,
) (io.ReadCloser, error) {
	if st, err := os.Stat(cachePath); err == nil && st.Size() == wantSize {
		if f, err := os.Open(cachePath); err == nil {
			if fromCache != nil {
				fromCache.Store(true)
			}
			return &verifyingReadCloser{
				rc:          f,
				h:           sha256.New(),
				wantDig:     digest,
				wantSize:    wantSize,
				cachePath:   cachePath,
				readCounter: readCounter,
				doneFlag:    doneFlag,
			}, nil
		}
	}

	body, err := rc.getBlob(ctx, digest)
	if err != nil {
		return nil, err
	}
	var tmpFile *os.File
	var tmpPath string
	if cachePath != "" {
		if f, err := os.CreateTemp(filepath.Dir(cachePath), ".boot-extents-*.tmp"); err == nil {
			tmpFile = f
			tmpPath = f.Name()
		}
	}
	return &verifyingReadCloser{
		rc:          body,
		h:           sha256.New(),
		wantDig:     digest,
		wantSize:    wantSize,
		cacheFile:   tmpFile,
		tmpPath:     tmpPath,
		cachePath:   cachePath,
		readCounter: readCounter,
		doneFlag:    doneFlag,
	}, nil
}

type verifyingReadCloser struct {
	rc          io.ReadCloser
	h           hash.Hash
	wantDig     string
	wantSize    int64
	readN       int64
	done        bool
	err         error
	cacheFile   *os.File
	tmpPath     string
	cachePath   string
	readCounter *atomic.Int64
	doneFlag    *atomic.Bool
}

func (v *verifyingReadCloser) Read(p []byte) (int, error) {
	if v.done {
		return 0, v.err
	}
	n, err := v.rc.Read(p)
	if n > 0 {
		v.readN += int64(n)
		if v.readCounter != nil {
			v.readCounter.Store(v.readN)
		}
		_, _ = v.h.Write(p[:n])
		if v.cacheFile != nil {
			if _, werr := v.cacheFile.Write(p[:n]); werr != nil {
				v.discardCache()
			}
		}
	}
	if err == io.EOF {
		v.done = true
		if v.readN != v.wantSize {
			v.discardOrEvictCache()
			v.err = fmt.Errorf("oci: stream size %d != want %d", v.readN, v.wantSize)
			return n, v.err
		}
		if got := "sha256:" + hex.EncodeToString(v.h.Sum(nil)); got != v.wantDig {
			v.discardOrEvictCache()
			v.err = fmt.Errorf("oci: stream digest mismatch: got %s, want %s", got, v.wantDig)
			return n, v.err
		}
		v.commitCache()
		if v.doneFlag != nil {
			v.doneFlag.Store(true)
		}
		v.err = io.EOF
	} else if err != nil {
		v.discardCache()
	}
	return n, err
}

func (v *verifyingReadCloser) commitCache() {
	if v.cacheFile == nil {
		return
	}
	f := v.cacheFile
	v.cacheFile = nil
	if err := f.Close(); err != nil {
		_ = os.Remove(v.tmpPath)
		return
	}
	if err := os.Rename(v.tmpPath, v.cachePath); err != nil {
		_ = os.Remove(v.tmpPath)
	}
}

func (v *verifyingReadCloser) discardOrEvictCache() {
	if v.cacheFile != nil {
		v.discardCache()
		return
	}
	if v.cachePath != "" {
		_ = os.Remove(v.cachePath)
	}
}

func (v *verifyingReadCloser) discardCache() {
	if v.cacheFile == nil {
		return
	}
	_ = v.cacheFile.Close()
	v.cacheFile = nil
	_ = os.Remove(v.tmpPath)
}

func (v *verifyingReadCloser) Close() error {
	// If the caller stopped reading at exact EOF of the compressed stream
	// (e.g. zstd frame end) without issuing one extra Read for io.EOF, verify
	// and commit the cached file if we received every expected byte.
	if !v.done && v.readN == v.wantSize {
		if got := "sha256:" + hex.EncodeToString(v.h.Sum(nil)); got == v.wantDig {
			v.commitCache()
			if v.doneFlag != nil {
				v.doneFlag.Store(true)
			}
		}
	}
	v.discardCache()
	return v.rc.Close()
}
