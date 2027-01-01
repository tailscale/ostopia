// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package tailcatimg

import (
	"context"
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
	// Logf receives optional diagnostic messages. If nil, logging is suppressed.
	Logf func(format string, args ...any)
}

// ClientStats is a point-in-time snapshot of a [RemoteImage]'s fetch and cache
// activity.
type ClientStats struct {
	BlockSize             int64
	RangeFetches          int64
	ZeroFetches           int64
	CacheHits             int64
	WireBytes             int64
	RawBytes              int64
	BootExtentsBytesRead  int64
	BootExtentsTotalBytes int64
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
	tmpDir         string
	blocks         *remoteBlockReader
	prefetch       *bootextents.Prefetch
	prefetchCancel context.CancelFunc
	logical        bootextents.SizeReaderAt

	beRead atomic.Int64
	beDone atomic.Bool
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

	tmpDir, err := os.MkdirTemp("", "ostopia-tailcat-*")
	if err != nil {
		return nil, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	manifestCopy := info.Manifest
	img := &image.Image{
		Manifest: &manifestCopy,
	}
	for _, name := range info.BootFiles {
		dst := filepath.Join(tmpDir, filepath.Base(name))
		if err := fetchFile(ctx, hc, baseURL+"/files/"+url.PathEscape(name), dst); err != nil {
			return nil, fmt.Errorf("tailcatimg: fetching boot file %s: %w", name, err)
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

	spec := manifestCopy.Spec()
	if spec.ID() == "" && manifestCopy.ID != "" {
		if parsed, err := image.ParseSpec(manifestCopy.ID); err == nil {
			spec = parsed
		}
	}

	rbr := newRemoteBlockReader(hc, baseURL, info.LogicalSize, info.BlockSize)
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
		ri.prefetch = bootextents.StartPrefetch(func() (io.ReadCloser, error) {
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
			return &countingReadCloser{
				rc: resp.Body,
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
		ZeroFetches:           ri.blocks.zeroFetches.Load(),
		CacheHits:             ri.blocks.cacheHits.Load(),
		WireBytes:             ri.blocks.wireBytes.Load(),
		RawBytes:              ri.blocks.rawBytes.Load(),
		BootExtentsBytesRead:  ri.beRead.Load(),
		BootExtentsTotalBytes: ri.Info.BootExtentsSize,
		BootExtentsDone:       ri.beDone.Load(),
	}
}

// Close stops background prefetching, closes the tailcat client (if any), and
// removes the temporary boot files directory.
func (ri *RemoteImage) Close() error {
	if ri.prefetchCancel != nil {
		ri.prefetchCancel()
	}
	if tr, ok := ri.hc.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	var err error
	if ri.tc != nil {
		err = ri.tc.Close()
	}
	if ri.tmpDir != "" {
		_ = os.RemoveAll(ri.tmpDir)
	}
	return err
}

// remoteBlockReader faults aligned logical blocks from GET /disk and caches
// them in memory with singleflight deduplication.
type remoteBlockReader struct {
	hc        *http.Client
	baseURL   string
	size      int64
	blockSize int64

	mu    sync.RWMutex
	cache map[int64][]byte // blockIdx -> data (nil slice entry = all-zero block)
	sf    singleflight.Group

	decPool sync.Pool

	rangeFetches atomic.Int64
	zeroFetches  atomic.Int64
	cacheHits    atomic.Int64
	wireBytes    atomic.Int64
	rawBytes     atomic.Int64
}

func newRemoteBlockReader(hc *http.Client, baseURL string, size, blockSize int64) *remoteBlockReader {
	r := &remoteBlockReader{
		hc:        hc,
		baseURL:   baseURL,
		size:      size,
		blockSize: blockSize,
		cache:     make(map[int64][]byte),
	}
	r.decPool.New = func() any {
		dec, _ := zstd.NewReader(nil)
		return dec
	}
	return r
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

		blk, err := r.getBlock(blkIdx)
		if err != nil {
			return total, err
		}
		blkLen := r.blockLen(blkIdx)
		avail := blkLen - inBlk
		n := min(len(want)-total, avail)
		if blk == nil {
			clear(want[total : total+n])
		} else {
			copy(want[total:total+n], blk[inBlk:inBlk+n])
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

func (r *remoteBlockReader) getBlock(blkIdx int64) ([]byte, error) {
	r.mu.RLock()
	blk, ok := r.cache[blkIdx]
	r.mu.RUnlock()
	if ok {
		r.cacheHits.Add(1)
		return blk, nil
	}

	key := strconv.FormatInt(blkIdx, 10)
	v, err, _ := r.sf.Do(key, func() (any, error) {
		r.mu.RLock()
		if cached, ok := r.cache[blkIdx]; ok {
			r.mu.RUnlock()
			return cached, nil
		}
		r.mu.RUnlock()

		data, err := r.fetchBlock(blkIdx)
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.cache[blkIdx] = data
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

func fetchFile(ctx context.Context, hc *http.Client, u, dstPath string) error {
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
	f, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	return errors.Join(copyErr, closeErr)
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
