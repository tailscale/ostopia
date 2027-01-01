// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package tailcatimg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tailcat"
	"github.com/tailscale/tb/guestbd"
)

// ServeOptions configures [NewHandler] and [Serve].
type ServeOptions struct {
	// BlockSize is the advertised preferred block fetch size in bytes.
	// If zero, DefaultBlockSize (256 KiB) is used.
	BlockSize int64

	// Logf receives optional diagnostic messages. If nil, logging is suppressed.
	Logf func(format string, args ...any)
}

// ServerStats is a point-in-time snapshot of bytes and blocks served by a
// [Handler].
type ServerStats struct {
	BlocksServed      int64
	ZeroBlocksServed  int64
	RawBytesServed    int64
	WireBytesServed   int64
	BootExtentsServed int64
}

// Handler serves a local OStopia image directory over HTTP.
type Handler struct {
	imgDir          string
	info            Info
	base            guestbd.BaseImage
	bootExtentsPath string
	allowedFiles    map[string]string // filename -> absolute path
	mux             *http.ServeMux
	encPool         sync.Pool

	blocksServed      atomic.Int64
	zeroBlocksServed  atomic.Int64
	rawBytesServed    atomic.Int64
	wireBytesServed   atomic.Int64
	bootExtentsServed atomic.Int64
}

// NewHandler opens the OStopia image directory imgDir and returns an HTTP
// [Handler] that serves its metadata, small boot files, boot-extents.tar.zst,
// and on-demand logical disk blocks.
func NewHandler(imgDir string, opts ServeOptions) (*Handler, error) {
	img, err := image.LoadDir(imgDir)
	if err != nil {
		return nil, fmt.Errorf("tailcatimg: loading image dir %s: %w", imgDir, err)
	}
	diskStat, err := os.Stat(img.Disk)
	if err != nil {
		return nil, fmt.Errorf("tailcatimg: stat disk %s: %w", img.Disk, err)
	}
	src := guestbd.FileSource(img.Disk)
	base, err := src()
	if err != nil {
		return nil, fmt.Errorf("tailcatimg: opening base disk %s: %w", img.Disk, err)
	}

	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = DefaultBlockSize
	}

	allowed := make(map[string]string)
	var bootFiles []string
	addFile := func(p string) {
		if p == "" {
			return
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			name := filepath.Base(p)
			if _, exists := allowed[name]; !exists {
				allowed[name] = p
				bootFiles = append(bootFiles, name)
			}
		}
	}
	addFile(img.Kernel)
	addFile(img.EFIKernel)
	addFile(img.Initrd)

	var bePath string
	var beSize int64
	if img.BootExtents != "" {
		if st, err := os.Stat(img.BootExtents); err == nil && !st.IsDir() {
			bePath = img.BootExtents
			beSize = st.Size()
		}
	} else {
		candidate := filepath.Join(imgDir, "boot-extents.tar.zst")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			bePath = candidate
			beSize = st.Size()
		}
	}

	h := &Handler{
		imgDir: imgDir,
		info: Info{
			Manifest:        *img.Manifest,
			LogicalSize:     base.Size(),
			DiskFileSize:    diskStat.Size(),
			BlockSize:       blockSize,
			HasBootExtents:  bePath != "",
			BootExtentsSize: beSize,
			BootFiles:       bootFiles,
		},
		base:            base,
		bootExtentsPath: bePath,
		allowedFiles:    allowed,
	}
	h.encPool.New = func() any {
		enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
		return enc
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /info", h.handleInfo)
	mux.HandleFunc("GET /disk", h.handleDisk)
	mux.HandleFunc("GET /boot-extents.tar.zst", h.handleBootExtents)
	mux.HandleFunc("GET /files/{name}", h.handleFile)
	h.mux = mux
	return h, nil
}

// ServeHTTP implements [http.Handler].
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// Info returns the image metadata advertised by this handler.
func (h *Handler) Info() Info { return h.info }

// Stats returns a snapshot of server activity.
func (h *Handler) Stats() ServerStats {
	return ServerStats{
		BlocksServed:      h.blocksServed.Load(),
		ZeroBlocksServed:  h.zeroBlocksServed.Load(),
		RawBytesServed:    h.rawBytesServed.Load(),
		WireBytesServed:   h.wireBytesServed.Load(),
		BootExtentsServed: h.bootExtentsServed.Load(),
	}
}

// Close closes the underlying base disk image.
func (h *Handler) Close() error {
	if h.base != nil {
		return h.base.Close()
	}
	return nil
}

func (h *Handler) handleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(h.info)
}

func (h *Handler) handleFile(w http.ResponseWriter, r *http.Request) {
	name := path.Base(r.PathValue("name"))
	p, ok := h.allowedFiles[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, p)
}

func (h *Handler) handleBootExtents(w http.ResponseWriter, r *http.Request) {
	if h.bootExtentsPath == "" {
		http.NotFound(w, r)
		return
	}
	h.bootExtentsServed.Add(1)
	w.Header().Set("Content-Type", "application/zstd")
	http.ServeFile(w, r, h.bootExtentsPath)
}

func (h *Handler) handleDisk(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	off, err := strconv.ParseInt(q.Get("off"), 10, 64)
	if err != nil || off < 0 {
		http.Error(w, "invalid off parameter", http.StatusBadRequest)
		return
	}
	reqLen, err := strconv.ParseInt(q.Get("len"), 10, 64)
	if err != nil || reqLen <= 0 || reqLen > maxBlockReadBytes {
		http.Error(w, "invalid len parameter", http.StatusBadRequest)
		return
	}
	if off >= h.info.LogicalSize {
		http.Error(w, "offset past end of disk", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if off+reqLen > h.info.LogicalSize {
		reqLen = h.info.LogicalSize - off
	}

	buf := make([]byte, reqLen)
	n, err := h.base.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, fmt.Sprintf("read error: %v", err), http.StatusInternalServerError)
		return
	}
	buf = buf[:n]

	h.blocksServed.Add(1)
	h.rawBytesServed.Add(int64(len(buf)))

	if isAllZero(buf) {
		h.zeroBlocksServed.Add(1)
		w.Header().Set("X-All-Zero", "1")
		w.Header().Set("X-Raw-Length", strconv.Itoa(len(buf)))
		w.WriteHeader(http.StatusOK)
		return
	}

	w.Header().Set("X-Raw-Length", strconv.Itoa(len(buf)))
	if acceptsZstd(r.Header.Get("Accept-Encoding")) {
		enc := h.encPool.Get().(*zstd.Encoder)
		compressed := enc.EncodeAll(buf, nil)
		h.encPool.Put(enc)
		if len(compressed) < len(buf) {
			w.Header().Set("Content-Encoding", "zstd")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
			h.wireBytesServed.Add(int64(len(compressed)))
			_, _ = w.Write(compressed)
			return
		}
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(buf)))
	h.wireBytesServed.Add(int64(len(buf)))
	_, _ = w.Write(buf)
}

func isAllZero(b []byte) bool {
	var zero [4096]byte
	for len(b) > 0 {
		n := min(len(b), len(zero))
		if !bytes.Equal(b[:n], zero[:n]) {
			return false
		}
		b = b[n:]
	}
	return true
}

func acceptsZstd(header string) bool {
	for _, part := range strings.Split(header, ",") {
		tok := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if strings.EqualFold(tok, "zstd") {
			return true
		}
	}
	return false
}

// Server serves an OStopia image directory over an ephemeral [tailcat.Server].
type Server struct {
	tc   *tailcat.Server
	ln   net.Listener
	http *http.Server
	h    *Handler
	addr string
	done chan struct{}
}

// Serve opens imgDir and begins serving it over an ephemeral [tailcat.Server].
// The returned [Server.Addr] is a single tailcat capability string ("tc...")
// that remote hosts can pass directly to "ostopia boot" or "ostopia test".
func Serve(ctx context.Context, imgDir string, opts ServeOptions) (*Server, error) {
	h, err := NewHandler(imgDir, opts)
	if err != nil {
		return nil, err
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tc := &tailcat.Server{
		Logf: logf,
	}
	ln, err := tc.Listen(ctx, "tcp", fmt.Sprintf(":%d", serverHTTPPort))
	if err != nil {
		_ = tc.Close()
		_ = h.Close()
		return nil, fmt.Errorf("tailcatimg: listening on tailcat: %w", err)
	}
	addr := string(tc.TailcatAddr())
	hs := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = hs.Serve(ln)
	}()
	return &Server{
		tc:   tc,
		ln:   ln,
		http: hs,
		h:    h,
		addr: addr,
		done: done,
	}, nil
}

// Addr returns the tailcat capability address clients use to connect to this server.
func (s *Server) Addr() string { return s.addr }

// Handler returns the underlying HTTP [Handler] for inspecting info and stats.
func (s *Server) Handler() *Handler { return s.h }

// Close shuts down the HTTP server, tailcat listener, and underlying disk image.
func (s *Server) Close() error {
	_ = s.http.Close()
	_ = s.ln.Close()
	<-s.done
	err1 := s.tc.Close()
	err2 := s.h.Close()
	return errors.Join(err1, err2)
}
