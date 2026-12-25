// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package bootextents records which parts of a CI guest's disk image the
// guest reads while booting, and reads and writes the file holding them
// along with their contents.
//
// The file, named [FileName] next to an image's disk, is a zstd-compressed
// tar archive. Its first entry is meta.json, holding a [Meta]. The second is
// extents.csv, with an "offset,length" header line and then one line per
// extent of the guest's logical disk, in the order the guest first read
// them. The rest are the extents' contents, one entry per extent in the same
// order, each named "data/" followed by its offset in decimal.
//
// The extents come from the guest's reads of its image through guestbd,
// which serves the guest's own writes itself, so pages the guest writes
// before reading them aren't included.
package bootextents

import (
	"archive/tar"
	"bufio"
	"bytes"
	jsonv1 "encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// FileName is the name of the boot extents file next to an image's disk.
const FileName = "boot-extents.tar.zst"

// FormatVersion is the version of the file format, in [Meta.FormatVersion].
const FormatVersion = 1

// PageSize is the granularity, in bytes, at which reads are recorded.
// Extents' offsets and lengths are multiples of it, except that the final
// extent of an image whose size isn't a multiple of it may be short.
const PageSize = 4 << 10

// Extent is a range of bytes of a guest's logical disk.
type Extent struct {
	Off int64 // the offset in bytes
	Len int64 // the length in bytes
}

// Meta is the contents of a boot extents file's meta.json.
type Meta struct {
	FormatVersion int       `json:"format_version"`       // always FormatVersion
	OS            string    `json:"os"`                   // the guest OS, such as "freebsd"
	Image         string    `json:"image,omitzero"`       // the image's version directory name, such as "2026-12-01T183510Z-c39e3676b3"
	Disk          string    `json:"disk,omitzero"`        // the file name of the disk image the extents are of, such as "disk.qcow2", or for Windows snapshot restores "vm-state-overlay.qcow2"
	PageSize      int       `json:"page_size"`            // always PageSize
	DiskSize      int64     `json:"disk_size"`            // the guest's logical disk size in bytes
	Extents       int       `json:"extents"`              // the number of extents
	Bytes         int64     `json:"bytes"`                // the sum of the extents' lengths
	BootMillis    int64     `json:"boot_millis,omitzero"` // the time from starting the VM to a working SSH shell
	Created       time.Time `json:"created"`
}

// Recorder records the order in which a guest first reads each page of
// its disk. It is safe for concurrent use.
type Recorder struct {
	mu      sync.Mutex
	seen    map[int64]bool // by page number
	extents []Extent       // first-read pages, coalesced in order
}

// NewRecorder returns a new, empty Recorder.
func NewRecorder() *Recorder {
	return &Recorder{seen: make(map[int64]bool)}
}

// Read records that the guest read n bytes at off.
func (r *Recorder) Read(off, n int64) {
	if n <= 0 || off < 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for p := off / PageSize; p*PageSize < off+n; p++ {
		if r.seen[p] {
			continue
		}
		r.seen[p] = true
		start := p * PageSize
		if len(r.extents) > 0 {
			if last := &r.extents[len(r.extents)-1]; last.Off+last.Len == start {
				last.Len += PageSize
				continue
			}
		}
		r.extents = append(r.extents, Extent{start, PageSize})
	}
}

// Extents returns the extents of the pages read, coalesced and in the
// order first read.
func (r *Recorder) Extents() []Extent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Extent(nil), r.extents...)
}

// clip returns extents limited to a disk of size bytes, dropping any past
// its end.
func clip(extents []Extent, size int64) []Extent {
	var out []Extent
	for _, e := range extents {
		if e.Off >= size {
			continue
		}
		e.Len = min(e.Len, size-e.Off)
		out = append(out, e)
	}
	return out
}

// Write writes a boot extents file to w, with the given extents and their
// contents read from disk, the guest's logical disk of m.DiskSize bytes. It
// fills in m's FormatVersion, PageSize, Extents, and Bytes, and its Created
// time if zero.
func Write(w io.Writer, m Meta, extents []Extent, disk io.ReaderAt) error {
	extents = clip(extents, m.DiskSize)
	m.FormatVersion = FormatVersion
	m.PageSize = PageSize
	m.Extents = len(extents)
	m.Bytes = 0
	for _, e := range extents {
		m.Bytes += e.Len
	}
	if m.Created.IsZero() {
		m.Created = time.Now().UTC()
	}

	zw, err := zstd.NewWriter(w)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	addFile := func(name string, size int64) error {
		return tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     size,
			Mode:     0o644,
			ModTime:  m.Created,
			Format:   tar.FormatPAX,
		})
	}

	metaJSON, err := jsonv1.MarshalIndent(m, "", "\t")
	if err != nil {
		return err
	}
	metaJSON = append(metaJSON, '\n')
	if err := addFile("meta.json", int64(len(metaJSON))); err != nil {
		return err
	}
	if _, err := tw.Write(metaJSON); err != nil {
		return err
	}

	var csv bytes.Buffer
	csv.WriteString("offset,length\n")
	for _, e := range extents {
		fmt.Fprintf(&csv, "%d,%d\n", e.Off, e.Len)
	}
	if err := addFile("extents.csv", int64(csv.Len())); err != nil {
		return err
	}
	if _, err := tw.Write(csv.Bytes()); err != nil {
		return err
	}

	buf := make([]byte, 1<<20)
	for _, e := range extents {
		if err := addFile(dataName(e.Off), e.Len); err != nil {
			return err
		}
		for off := e.Off; off < e.Off+e.Len; {
			chunk := buf[:min(int64(len(buf)), e.Off+e.Len-off)]
			if _, err := disk.ReadAt(chunk, off); err != nil && !(err == io.EOF && off+int64(len(chunk)) == m.DiskSize) {
				return fmt.Errorf("reading disk at %d: %w", off, err)
			}
			if _, err := tw.Write(chunk); err != nil {
				return err
			}
			off += int64(len(chunk))
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return zw.Close()
}

func dataName(off int64) string { return "data/" + strconv.FormatInt(off, 10) }

// Reader reads a boot extents file.
type Reader struct {
	Meta    Meta
	Extents []Extent

	zr   *zstd.Decoder
	tr   *tar.Reader
	next int // index into Extents of the next data entry
}

// NewReader reads the metadata and extents list of the boot extents file
// in r, leaving their contents to [Reader.Next].
func NewReader(r io.Reader) (*Reader, error) {
	zr, err := zstd.NewReader(r)
	if err != nil {
		return nil, err
	}
	br := &Reader{zr: zr, tr: tar.NewReader(zr)}
	if err := br.readHeader(); err != nil {
		zr.Close()
		return nil, err
	}
	return br, nil
}

func (r *Reader) entry(name string) (*tar.Header, error) {
	h, err := r.tr.Next()
	if err == io.EOF {
		return nil, fmt.Errorf("bootextents: missing %s", name)
	}
	if err != nil {
		return nil, err
	}
	if h.Name != name {
		return nil, fmt.Errorf("bootextents: got entry %q, want %q", h.Name, name)
	}
	return h, nil
}

func (r *Reader) readHeader() error {
	if _, err := r.entry("meta.json"); err != nil {
		return err
	}
	if err := jsonv1.NewDecoder(r.tr).Decode(&r.Meta); err != nil {
		return fmt.Errorf("bootextents: decoding meta.json: %w", err)
	}
	if r.Meta.FormatVersion != FormatVersion {
		return fmt.Errorf("bootextents: unsupported format version %d", r.Meta.FormatVersion)
	}

	if _, err := r.entry("extents.csv"); err != nil {
		return err
	}
	sc := bufio.NewScanner(r.tr)
	if !sc.Scan() || sc.Text() != "offset,length" {
		return errors.New("bootextents: extents.csv lacks its header line")
	}
	for sc.Scan() {
		offStr, lenStr, ok := strings.Cut(sc.Text(), ",")
		off, err1 := strconv.ParseInt(offStr, 10, 64)
		n, err2 := strconv.ParseInt(lenStr, 10, 64)
		if !ok || err1 != nil || err2 != nil || off < 0 || n <= 0 {
			return fmt.Errorf("bootextents: bad extents.csv line %q", sc.Text())
		}
		r.Extents = append(r.Extents, Extent{off, n})
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if len(r.Extents) != r.Meta.Extents {
		return fmt.Errorf("bootextents: extents.csv has %d extents; meta.json says %d", len(r.Extents), r.Meta.Extents)
	}
	return nil
}

// Next returns the next extent and a reader of its contents, valid until
// the next call to Next. It returns io.EOF after the last extent.
func (r *Reader) Next() (Extent, io.Reader, error) {
	if r.next == len(r.Extents) {
		return Extent{}, nil, io.EOF
	}
	e := r.Extents[r.next]
	h, err := r.entry(dataName(e.Off))
	if err != nil {
		return Extent{}, nil, err
	}
	if h.Size != e.Len {
		return Extent{}, nil, fmt.Errorf("bootextents: %s has %d bytes; want %d", h.Name, h.Size, e.Len)
	}
	r.next++
	return e, r.tr, nil
}

// Close releases the Reader's resources.
func (r *Reader) Close() {
	r.zr.Close()
}
