// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package tailcatimg

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tailcat"
	"github.com/tailscale/tb/guestbd"
	"golang.org/x/sync/singleflight"
)

// OpenOptions configures [Open] and [OpenHTTP].
type OpenOptions struct {
	// CacheDir, if non-empty, enables persistent on-disk caching of boot files,
	// boot-extents.tar.zst, and faulted logical disk blocks under
	// <CacheDir>/tailcat/<image-key>/ so subsequent boots reuse cached data
	// without re-downloading over tailcat.
	CacheDir string

	// Logf receives optional diagnostic messages. If nil, logging is suppressed.
	Logf func(format string, args ...any)
}

// ClientStats is a point-in-time snapshot of a [RemoteImage]'s fetch and cache
// activity.
type ClientStats struct {
	BlockSize             int64
	RangeFetches          int64
	PendingFetches        int64
	ZeroFetches           int64
	CacheHits             int64
	WireBytes             int64
	RawBytes              int64
	BootExtentsBytesRead  int64
	BootExtentsTotalBytes int64
	BootExtentsFromCache  bool
	BootExtentsDone       bool
}

// RemoteImage is an open remote OStopia VM image backed by an HTTP server
// (typically reached over tailcat).
type RemoteImage struct {
	Ref   string
	Info  Info
	Spec  image.Spec
	Image *image.Image

	tc             *tailcat.Client
	hc             *http.Client
	tmpDir         string // ephemeral temp dir (only removed on Close when non-empty)
	blocks         *remoteBlockReader
	prefetch       *bootextents.Prefetch
	prefetchCancel context.CancelFunc
	logical        bootextents.SizeReaderAt

	beRead      atomic.Int64
	beFromCache atomic.Bool
	beDone      atomic.Bool
}

// Open connects to a [Server] identified by ref ("tailcat://<addr>",
// "tailcat:<addr>", or bare "tc..."), fetches its metadata and small boot
// files, starts background boot-extents prefetch if available, and returns a
// [RemoteImage] ready to boot via [RemoteImage.Source].
func Open(ctx context.Context, ref string, opts OpenOptions) (*RemoteImage, error) {
	addr, err := ParseRef(ref)
	if err != nil {
		return nil, err
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tc := tailcat.NewClient(addr)
	tc.Logf = logf

	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return tc.DialTCPPort(dctx, serverHTTPPort)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		MaxConnsPerHost:     16,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	hc := &http.Client{Transport: tr}
	ri, err := OpenHTTP(ctx, hc, "http://tailcat", opts)
	if err != nil {
		tr.CloseIdleConnections()
		_ = tc.Close()
		return nil, err
	}
	ri.Ref = ref
	ri.tc = tc
	return ri, nil
}

// OpenHTTP opens a remote OStopia image served by [Handler] at baseURL using
// hc. Callers typically use [Open] for tailcat transport; OpenHTTP is exported
// for direct HTTP transport and testing.
func OpenHTTP(ctx context.Context, hc *http.Client, baseURL string, opts OpenOptions) (*RemoteImage, error) {
	baseURL = trimTrailingSlash(baseURL)
	var info Info
	if err := fetchJSON(ctx, hc, baseURL+"/info", &info); err != nil {
		return nil, fmt.Errorf("tailcatimg: fetching /info: %w", err)
	}
	if info.LogicalSize <= 0 {
		return nil, fmt.Errorf("tailcatimg: server reported invalid logical_size %d", info.LogicalSize)
	}
	if info.BlockSize <= 0 {
		info.BlockSize = DefaultBlockSize
	}

	manifestCopy := info.Manifest
	spec := manifestCopy.Spec()
	if spec.ID() == "" && manifestCopy.ID != "" {
		if parsed, err := image.ParseSpec(manifestCopy.ID); err == nil {
			spec = parsed
		}
	}

	var (
		imgCacheDir string
		bootDir     string
		tmpDir      string
	)
	if opts.CacheDir != "" {
		imgCacheDir = filepath.Join(opts.CacheDir, "tailcat", imageCacheKey(spec, info))
		bootDir = filepath.Join(imgCacheDir, "files")
		if err := os.MkdirAll(bootDir, 0o755); err != nil {
			return nil, fmt.Errorf("tailcatimg: creating cache dir: %w", err)
		}
	} else {
		var err error
		tmpDir, err = os.MkdirTemp("", "ostopia-tailcat-*")
		if err != nil {
			return nil, err
		}
		bootDir = tmpDir
	}
	cleanupTmp := tmpDir != ""
	defer func() {
		if cleanupTmp && tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	img := &image.Image{
		Manifest: &manifestCopy,
	}
	for _, name := range info.BootFiles {
		dst := filepath.Join(bootDir, filepath.Base(name))
		if imgCacheDir == "" || !fileNonEmpty(dst) {
			if err := fetchFileAtomic(ctx, hc, baseURL+"/files/"+url.PathEscape(name), dst); err != nil {
				return nil, fmt.Errorf("tailcatimg: fetching boot file %s: %w", name, err)
			}
		}
		switch name {
		case manifestCopy.KernelFile:
			img.Kernel = dst
		case manifestCopy.EFIKernelFile:
			img.EFIKernel = dst
		case manifestCopy.InitrdFile:
			img.Initrd = dst
		}
	}

	rbr, err := newRemoteBlockReader(hc, baseURL, info.LogicalSize, info.BlockSize, imgCacheDir)
	if err != nil {
		return nil, err
	}
	ri := &RemoteImage{
		Ref:     baseURL,
		Info:    info,
		Spec:    spec,
		Image:   img,
		hc:      hc,
		tmpDir:  tmpDir,
		blocks:  rbr,
		logical: rbr,
	}

	if info.HasBootExtents {
		pfCtx, pfCancel := context.WithCancel(context.Background())
		ri.prefetchCancel = pfCancel
		beCachePath := ""
		if imgCacheDir != "" {
			beCachePath = filepath.Join(imgCacheDir, "boot-extents.tar.zst")
		}
		ri.prefetch = bootextents.StartPrefetch(func() (io.ReadCloser, error) {
			if beCachePath != "" && cachedFileMatchesSize(beCachePath, info.BootExtentsSize) {
				f, err := os.Open(beCachePath)
				if err == nil {
					ri.beFromCache.Store(true)
					return &countingReadCloser{
						rc: f,
						onRead: func(n int) {
							ri.beRead.Add(int64(n))
						},
						onClose: func() {
							ri.beDone.Store(true)
						},
					}, nil
				}
			}

			req, err := http.NewRequestWithContext(pfCtx, http.MethodGet, baseURL+"/boot-extents.tar.zst", nil)
			if err != nil {
				return nil, err
			}
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("GET /boot-extents.tar.zst: HTTP %s", resp.Status)
			}
			var tmpFile *os.File
			var tmpPath string
			if beCachePath != "" {
				if tf, err := os.CreateTemp(imgCacheDir, "boot-extents-*.tmp"); err == nil {
					tmpFile = tf
					tmpPath = tf.Name()
				}
			}
			return &cachingReadCloser{
				rc:      resp.Body,
				tmpFile: tmpFile,
				tmpPath: tmpPath,
				dstPath: beCachePath,
				wantLen: info.BootExtentsSize,
				onRead: func(n int) {
					ri.beRead.Add(int64(n))
				},
				onClose: func() {
					ri.beDone.Store(true)
				},
			}, nil
		}, bootextents.PrefetchOptions{
			Image: manifestCopy.Version,
		})
		diskName := manifestCopy.DiskFile
		if diskName == "" {
			diskName = "disk.qcow2"
		}
		ri.logical = ri.prefetch.Layer(diskName, rbr)
	}

	cleanupTmp = false
	return ri, nil
}

// ReadAt reads len(p) bytes from the logical disk at offset off, checking the
// boot-extents prefetcher first and faulting missing blocks from the server.
func (ri *RemoteImage) ReadAt(p []byte, off int64) (int, error) {
	return ri.logical.ReadAt(p, off)
}

// Size returns the logical disk size in bytes.
func (ri *RemoteImage) Size() int64 {
	return ri.logical.Size()
}

// Source returns a [guestbd.BaseImageSource] backed by ri whose Close is a
// no-op; the caller retains ownership of ri and must call [RemoteImage.Close].
func (ri *RemoteImage) Source() guestbd.BaseImageSource {
	return func() (guestbd.BaseImage, error) {
		return guestbd.NewBaseImage(ri, ri.Size()), nil
	}
}

// Stats returns a point-in-time snapshot of fetch and prefetch activity.
func (ri *RemoteImage) Stats() ClientStats {
	return ClientStats{
		BlockSize:             ri.blocks.blockSize,
		RangeFetches:          ri.blocks.rangeFetches.Load(),
		PendingFetches:        ri.blocks.pendingFetches.Load(),
		ZeroFetches:           ri.blocks.zeroFetches.Load(),
		CacheHits:             ri.blocks.cacheHits.Load(),
		WireBytes:             ri.blocks.wireBytes.Load(),
		RawBytes:              ri.blocks.rawBytes.Load(),
		BootExtentsBytesRead:  ri.beRead.Load(),
		BootExtentsTotalBytes: ri.Info.BootExtentsSize,
		BootExtentsFromCache:  ri.beFromCache.Load(),
		BootExtentsDone:       ri.beDone.Load(),
	}
}

// Close stops background prefetching, closes the block cache and tailcat client
// (if any), and removes the temporary boot files directory when uncached.
func (ri *RemoteImage) Close() error {
	if ri.prefetchCancel != nil {
		ri.prefetchCancel()
	}
	if tr, ok := ri.hc.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	var errs []error
	if ri.blocks != nil {
		if err := ri.blocks.close(); err != nil {
			errs = append(errs, err)
		}
	}
	if ri.tc != nil {
		if err := ri.tc.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if ri.tmpDir != "" {
		_ = os.RemoveAll(ri.tmpDir)
	}
	return errors.Join(errs...)
}

const (
	blockStateUncached byte = 0
	blockStateData     byte = 1
	blockStateZero     byte = 2

	bitmapHeaderSize = 24 // 8-byte magic + 8-byte logicalSize + 8-byte blockSize
)

var bitmapMagic = [8]byte{'O', 'S', 'T', 'T', 'C', 'B', 'M', '1'}

// remoteBlockReader faults aligned logical blocks from GET /disk and caches
// them either in a persistent sparse disk.cache + 2-bit disk.bitmap pair (when
// cacheDir is set) or in memory (when cacheDir is empty), with singleflight
// deduplication.
type remoteBlockReader struct {
	hc        *http.Client
	baseURL   string
	size      int64
	blockSize int64

	mu         sync.RWMutex
	memCache   map[int64][]byte // used only when diskFile == nil
	diskFile   *os.File         // sparse logical disk cache file
	bitmapFile *os.File         // persistent 2-bit-per-block state file
	bitmap     []byte           // in-memory copy of bitmap bytes (after header)
	sf         singleflight.Group

	decPool sync.Pool

	rangeFetches   atomic.Int64
	pendingFetches atomic.Int64
	zeroFetches    atomic.Int64
	cacheHits      atomic.Int64
	wireBytes      atomic.Int64
	rawBytes       atomic.Int64
}

func newRemoteBlockReader(hc *http.Client, baseURL string, size, blockSize int64, cacheDir string) (*remoteBlockReader, error) {
	r := &remoteBlockReader{
		hc:        hc,
		baseURL:   baseURL,
		size:      size,
		blockSize: blockSize,
	}
	r.decPool.New = func() any {
		dec, _ := zstd.NewReader(nil)
		return dec
	}
	if cacheDir == "" {
		r.memCache = make(map[int64][]byte)
		return r, nil
	}
	if err := r.openDiskCache(cacheDir); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *remoteBlockReader) openDiskCache(cacheDir string) error {
	numBlocks := (r.size + r.blockSize - 1) / r.blockSize
	bmBytes := int((numBlocks*2 + 7) / 8)
	wantBMSize := int64(bitmapHeaderSize + bmBytes)

	diskPath := filepath.Join(cacheDir, "disk.cache")
	bmPath := filepath.Join(cacheDir, "disk.bitmap")

	df, err := os.OpenFile(diskPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("tailcatimg: opening disk cache: %w", err)
	}
	bf, err := os.OpenFile(bmPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		_ = df.Close()
		return fmt.Errorf("tailcatimg: opening bitmap cache: %w", err)
	}

	valid := false
	if st, err := bf.Stat(); err == nil && st.Size() == wantBMSize {
		if dst, err := df.Stat(); err == nil && dst.Size() == r.size {
			var hdr [bitmapHeaderSize]byte
			if _, err := bf.ReadAt(hdr[:], 0); err == nil &&
				string(hdr[:8]) == string(bitmapMagic[:]) &&
				int64(binary.LittleEndian.Uint64(hdr[8:16])) == r.size &&
				int64(binary.LittleEndian.Uint64(hdr[16:24])) == r.blockSize {
				bm := make([]byte, bmBytes)
				if _, err := bf.ReadAt(bm, bitmapHeaderSize); err == nil {
					r.bitmap = bm
					valid = true
				}
			}
		}
	}

	if !valid {
		if err := df.Truncate(0); err != nil {
			_ = df.Close()
			_ = bf.Close()
			return err
		}
		if err := df.Truncate(r.size); err != nil {
			_ = df.Close()
			_ = bf.Close()
			return err
		}
		r.bitmap = make([]byte, bmBytes)
		var hdr [bitmapHeaderSize]byte
		copy(hdr[:8], bitmapMagic[:])
		binary.LittleEndian.PutUint64(hdr[8:16], uint64(r.size))
		binary.LittleEndian.PutUint64(hdr[16:24], uint64(r.blockSize))
		if err := bf.Truncate(0); err != nil {
			_ = df.Close()
			_ = bf.Close()
			return err
		}
		if _, err := bf.WriteAt(hdr[:], 0); err != nil {
			_ = df.Close()
			_ = bf.Close()
			return err
		}
		if err := bf.Truncate(wantBMSize); err != nil {
			_ = df.Close()
			_ = bf.Close()
			return err
		}
	}

	r.diskFile = df
	r.bitmapFile = bf
	return nil
}

func (r *remoteBlockReader) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	if r.bitmapFile != nil {
		if err := r.bitmapFile.Close(); err != nil {
			errs = append(errs, err)
		}
		r.bitmapFile = nil
	}
	if r.diskFile != nil {
		if err := r.diskFile.Close(); err != nil {
			errs = append(errs, err)
		}
		r.diskFile = nil
	}
	return errors.Join(errs...)
}

func (r *remoteBlockReader) bitmapStateLocked(blkIdx int64) byte {
	byteIdx := blkIdx / 4
	shift := uint((blkIdx % 4) * 2)
	return (r.bitmap[byteIdx] >> shift) & 0x3
}

func (r *remoteBlockReader) setBitmapStateLocked(blkIdx int64, state byte) error {
	byteIdx := blkIdx / 4
	shift := uint((blkIdx % 4) * 2)
	b := (r.bitmap[byteIdx] &^ (0x3 << shift)) | ((state & 0x3) << shift)
	r.bitmap[byteIdx] = b
	if r.bitmapFile != nil {
		var one [1]byte
		one[0] = b
		if _, err := r.bitmapFile.WriteAt(one[:], bitmapHeaderSize+byteIdx); err != nil {
			return err
		}
	}
	return nil
}

func (r *remoteBlockReader) Size() int64 { return r.size }

func (r *remoteBlockReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("tailcatimg: negative ReadAt offset")
	}
	if off >= r.size {
		return 0, io.EOF
	}
	eof := false
	want := p
	if int64(len(want)) > r.size-off {
		want = p[:r.size-off]
		eof = true
	}

	total := 0
	for total < len(want) {
		curOff := off + int64(total)
		blkIdx := curOff / r.blockSize
		inBlk := int(curOff % r.blockSize)
		blkLen := r.blockLen(blkIdx)
		n := min(len(want)-total, blkLen-inBlk)

		if err := r.readInto(want[total:total+n], blkIdx, inBlk); err != nil {
			return total, err
		}
		total += n
	}
	if eof {
		return total, io.EOF
	}
	return total, nil
}

func (r *remoteBlockReader) blockLen(blkIdx int64) int {
	off := blkIdx * r.blockSize
	rem := r.size - off
	if rem > r.blockSize {
		return int(r.blockSize)
	}
	return int(rem)
}

func (r *remoteBlockReader) readInto(dst []byte, blkIdx int64, inBlk int) error {
	if r.diskFile == nil {
		blk, err := r.getMemBlock(blkIdx)
		if err != nil {
			return err
		}
		if blk == nil {
			clear(dst)
		} else {
			copy(dst, blk[inBlk:inBlk+len(dst)])
		}
		return nil
	}

	// Fast path: check persistent bitmap under read lock.
	r.mu.RLock()
	st := r.bitmapStateLocked(blkIdx)
	df := r.diskFile
	r.mu.RUnlock()
	switch st {
	case blockStateZero:
		r.cacheHits.Add(1)
		clear(dst)
		return nil
	case blockStateData:
		if df != nil {
			if _, err := df.ReadAt(dst, blkIdx*r.blockSize+int64(inBlk)); err == nil {
				r.cacheHits.Add(1)
				return nil
			}
		}
	}

	// Fault block with singleflight deduplication and persist to sparse disk.cache.
	key := strconv.FormatInt(blkIdx, 10)
	v, err, _ := r.sf.Do(key, func() (any, error) {
		r.mu.RLock()
		st := r.bitmapStateLocked(blkIdx)
		df := r.diskFile
		r.mu.RUnlock()
		if st == blockStateZero {
			return ([]byte)(nil), nil
		}
		if st == blockStateData && df != nil {
			buf := make([]byte, r.blockLen(blkIdx))
			if _, err := df.ReadAt(buf, blkIdx*r.blockSize); err == nil {
				return buf, nil
			}
		}

		data, err := r.fetchBlock(blkIdx)
		if err != nil {
			return nil, err
		}

		// Write data bytes before updating the bitmap so a crash can never leave
		// an unwritten block marked cached.
		if data != nil && df != nil {
			if _, err := df.WriteAt(data, blkIdx*r.blockSize); err != nil {
				return nil, fmt.Errorf("tailcatimg: writing cached block %d: %w", blkIdx, err)
			}
		}
		r.mu.Lock()
		if r.bitmapFile != nil {
			state := blockStateData
			if data == nil {
				state = blockStateZero
			}
			_ = r.setBitmapStateLocked(blkIdx, state)
		}
		r.mu.Unlock()
		return data, nil
	})
	if err != nil {
		return err
	}
	if v == nil {
		clear(dst)
		return nil
	}
	blk := v.([]byte)
	if blk == nil {
		clear(dst)
	} else {
		copy(dst, blk[inBlk:inBlk+len(dst)])
	}
	return nil
}

func (r *remoteBlockReader) getMemBlock(blkIdx int64) ([]byte, error) {
	r.mu.RLock()
	blk, ok := r.memCache[blkIdx]
	r.mu.RUnlock()
	if ok {
		r.cacheHits.Add(1)
		return blk, nil
	}

	key := strconv.FormatInt(blkIdx, 10)
	v, err, _ := r.sf.Do(key, func() (any, error) {
		r.mu.RLock()
		if cached, ok := r.memCache[blkIdx]; ok {
			r.mu.RUnlock()
			return cached, nil
		}
		r.mu.RUnlock()

		data, err := r.fetchBlock(blkIdx)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.memCache[blkIdx] = data
		r.mu.Unlock()
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	return v.([]byte), nil
}

func (r *remoteBlockReader) fetchBlock(blkIdx int64) ([]byte, error) {
	r.pendingFetches.Add(1)
	defer r.pendingFetches.Add(-1)

	off := blkIdx * r.blockSize
	wantLen := r.blockLen(blkIdx)
	u := fmt.Sprintf("%s/disk?off=%d&len=%d", r.baseURL, off, wantLen)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "zstd")

	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tailcatimg: fetching block %d: %w", blkIdx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("tailcatimg: block %d HTTP %s: %s", blkIdx, resp.Status, string(body))
	}

	r.rangeFetches.Add(1)
	r.rawBytes.Add(int64(wantLen))

	if resp.Header.Get("X-All-Zero") == "1" {
		_, _ = io.Copy(io.Discard, resp.Body)
		r.zeroFetches.Add(1)
		return nil, nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("tailcatimg: reading block %d body: %w", blkIdx, err)
	}
	r.wireBytes.Add(int64(len(body)))

	if resp.Header.Get("Content-Encoding") == "zstd" {
		dec := r.decPool.Get().(*zstd.Decoder)
		decoded, err := dec.DecodeAll(body, make([]byte, 0, wantLen))
		r.decPool.Put(dec)
		if err != nil {
			return nil, fmt.Errorf("tailcatimg: decoding zstd block %d: %w", blkIdx, err)
		}
		body = decoded
	}
	if len(body) != wantLen {
		return nil, fmt.Errorf("tailcatimg: short block %d: got %d bytes, want %d", blkIdx, len(body), wantLen)
	}
	return body, nil
}

func imageCacheKey(spec image.Spec, info Info) string {
	id := spec.ID()
	if id == "" {
		id = info.Manifest.ID
	}
	if id == "" {
		id = "image"
	}
	ver := info.Manifest.Version
	if ver == "" {
		ver = info.Manifest.BuildTime
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%s\n%d\n%d\n%d\n%d\n",
		id, ver, info.Manifest.BuildTime,
		info.LogicalSize, info.DiskFileSize, info.BlockSize, info.BootExtentsSize)
	sum := hex.EncodeToString(h.Sum(nil)[:8])
	safeID := sanitizePathToken(id)
	safeVer := sanitizePathToken(ver)
	if safeVer != "" {
		return safeID + "-" + safeVer + "-" + sum
	}
	return safeID + "-" + sum
}

func sanitizePathToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func fileNonEmpty(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Size() > 0
}

func cachedFileMatchesSize(path string, wantSize int64) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() <= 0 {
		return false
	}
	if wantSize > 0 && st.Size() != wantSize {
		return false
	}
	return true
}

func fetchJSON(ctx context.Context, hc *http.Client, u string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %s: %s", resp.Status, string(body))
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func fetchFileAtomic(ctx context.Context, hc *http.Client, u, dstPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".fetch-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, copyErr := io.Copy(tmp, resp.Body)
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func trimTrailingSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

type countingReadCloser struct {
	rc      io.ReadCloser
	onRead  func(int)
	onClose func()
	closed  atomic.Bool
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(n)
	}
	return n, err
}

func (c *countingReadCloser) Close() error {
	err := c.rc.Close()
	if c.closed.CompareAndSwap(false, true) && c.onClose != nil {
		c.onClose()
	}
	return err
}

// cachingReadCloser tees an HTTP stream to a temporary file while counting
// bytes read and atomically commits the file to dstPath when the stream reaches
// clean io.EOF with the expected length.
type cachingReadCloser struct {
	rc       io.ReadCloser
	tmpFile  *os.File
	tmpPath  string
	dstPath  string
	wantLen  int64
	written  int64
	sawEOF   bool
	writeErr error
	onRead   func(int)
	onClose  func()
	closed   atomic.Bool
}

func (c *cachingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		if c.onRead != nil {
			c.onRead(n)
		}
		if c.tmpFile != nil && c.writeErr == nil {
			if _, werr := c.tmpFile.Write(p[:n]); werr != nil {
				c.writeErr = werr
			} else {
				c.written += int64(n)
			}
		}
	}
	if errors.Is(err, io.EOF) {
		c.sawEOF = true
	}
	return n, err
}

func (c *cachingReadCloser) Close() error {
	err := c.rc.Close()
	if c.closed.CompareAndSwap(false, true) {
		if c.tmpFile != nil {
			closeErr := c.tmpFile.Close()
			if c.sawEOF && c.writeErr == nil && closeErr == nil &&
				(c.wantLen <= 0 || c.written == c.wantLen) {
				if rerr := os.Rename(c.tmpPath, c.dstPath); rerr != nil {
					_ = os.Remove(c.tmpPath)
				}
			} else {
				_ = os.Remove(c.tmpPath)
			}
		}
		if c.onClose != nil {
			c.onClose()
		}
	}
	return err
}
