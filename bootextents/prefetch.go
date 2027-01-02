// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package bootextents

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
)

// SizeReaderAt is an [io.ReaderAt] with a size, such as a disk image.
type SizeReaderAt interface {
	io.ReaderAt
	Size() int64
}

// loadedExtent is a value entry stored inline in Prefetch.extents.
// Both the slice and each loadedExtent header (off, len, and the data slice
// header) are guarded by Prefetch.mu: readers hold RLock and writers
// (populateExtent and consumeRangeLocked) hold Lock. Once populated, the
// backing bytes of data are immutable, so sub-slicing and reading them under
// RLock is safe without copying the backing array.
type loadedExtent struct {
	off  int64
	len  int64  // always > 0; equals int64(len(data)) once data != nil
	data []byte // nil until populated; header guarded by Prefetch.mu, bytes immutable once set
}

func (e loadedExtent) end() int64 { return e.off + e.len }

func (e loadedExtent) sub(start, end int64) loadedExtent {
	out := loadedExtent{off: start, len: end - start}
	if e.data != nil {
		out.data = e.data[start-e.off : end-e.off]
	}
	return out
}

// Prefetch streams a boot extents file into memory in the background so that a
// guest's reads of those extents are served from RAM rather than waiting on
// disk image storage. Its [Prefetch.Layer] puts it in front of the disk image.
// It is safe for concurrent use.
//
// Once the file's header (meta.json and extents.csv) is read, Prefetch
// publishes the sorted extent table immediately and populates each extent's
// bytes asynchronously as the tar stream delivers them. Reads never block
// waiting for an extent that has not arrived yet; they fall through to disk
// and remove that range from the table so the tar reader skips or discards it.
// Each byte range served from an extent is trimmed or split out of the table,
// and fully consumed extents are deleted so Go's GC reclaims their backing
// slices.
type Prefetch struct {
	// active is true while mu-protected extents is non-empty. Reads check
	// active without locking before the header arrives or once all extents
	// have been consumed.
	active atomic.Bool

	mu      sync.RWMutex
	meta    Meta
	extents []loadedExtent // sorted by off, non-overlapping

	done chan struct{} // closed when loading finishes, successfully or not
	err  error         // valid once done is closed
}

// PrefetchOptions are options for [StartPrefetch].
type PrefetchOptions struct {
	// Image, if non-empty, is the image version the file must be for, as
	// in [Meta.Image]. A file for another image is ignored.
	Image string
}

// MaxPrefetchBytes is the most extent data a Prefetch loads into memory. A
// boot extents file listing more is ignored, as it is likely from a bug in
// recording it, and loading it could exhaust memory. Windows 11 and macOS
// images can exceed 1 GiB of uncompressed boot extents (~1.3 GiB), so cap at
// 4 GiB.
const MaxPrefetchBytes = 4 << 30

// maxPrefetchBytes is the active limit, overridable by tests.
var maxPrefetchBytes int64 = MaxPrefetchBytes

// StartPrefetch starts streaming the boot extents file that open opens into
// memory, and returns at once.
func StartPrefetch(open func() (io.ReadCloser, error), opts PrefetchOptions) *Prefetch {
	pf := &Prefetch{
		done: make(chan struct{}),
	}
	go pf.load(open, opts)
	return pf
}

// checkExtents returns an error if extents isn't a list of page-aligned,
// non-overlapping extents of a disk of diskSize bytes, as Recorder makes,
// totalling at most maxPrefetchBytes. Only an extent ending at the end of the
// disk may end within a page.
func checkExtents(extents []Extent, diskSize int64) error {
	if diskSize < 0 {
		return fmt.Errorf("boot extents have negative disk size %d", diskSize)
	}
	var total int64
	for _, e := range extents {
		if e.Off < 0 || e.Len <= 0 || e.Off > diskSize || e.Len > diskSize-e.Off {
			return fmt.Errorf("boot extents have malformed extent {%d %d} for a %d-byte disk", e.Off, e.Len, diskSize)
		}
		end := e.Off + e.Len
		if e.Off%PageSize != 0 || (e.Len%PageSize != 0 && end != diskSize) {
			return fmt.Errorf("boot extents have malformed extent {%d %d} for a %d-byte disk", e.Off, e.Len, diskSize)
		}
		if e.Len > maxPrefetchBytes-total {
			return fmt.Errorf("boot extents exceed %d-byte limit", maxPrefetchBytes)
		}
		total += e.Len
	}
	sorted := slices.Clone(extents)
	slices.SortFunc(sorted, func(a, b Extent) int {
		return cmp.Compare(a.Off, b.Off)
	})
	for i := 1; i < len(sorted); i++ {
		if sorted[i].Off < sorted[i-1].Off+sorted[i-1].Len {
			return fmt.Errorf("boot extents list page %d twice", sorted[i].Off/PageSize)
		}
	}
	return nil
}

func (pf *Prefetch) load(open func() (io.ReadCloser, error), opts PrefetchOptions) {
	defer close(pf.done)

	rc, err := open()
	if err != nil {
		pf.err = err
		return
	}
	defer rc.Close()
	r, err := NewReader(rc)
	if err != nil {
		pf.err = err
		return
	}
	defer r.Close()
	if opts.Image != "" && r.Meta.Image != opts.Image {
		pf.err = fmt.Errorf("boot extents are for image %q, not %q", r.Meta.Image, opts.Image)
		return
	}
	if r.Meta.PageSize != PageSize {
		pf.err = fmt.Errorf("boot extents have page size %d, not %d", r.Meta.PageSize, PageSize)
		return
	}
	if r.Meta.Disk == "" {
		pf.err = errors.New("boot extents don't name their disk image file")
		return
	}
	if err := checkExtents(r.Extents, r.Meta.DiskSize); err != nil {
		pf.err = err
		return
	}
	if len(r.Extents) == 0 {
		return
	}

	// Publish the sorted extent table immediately so early extents can serve
	// hits as they stream in while later extents are still being read.
	loaded := make([]loadedExtent, len(r.Extents))
	for i, e := range r.Extents {
		loaded[i] = loadedExtent{off: e.Off, len: e.Len}
	}
	slices.SortFunc(loaded, func(a, b loadedExtent) int {
		return cmp.Compare(a.off, b.off)
	})

	pf.mu.Lock()
	pf.meta = r.Meta
	pf.extents = loaded
	pf.active.Store(true)
	pf.mu.Unlock()

	// Remove any unpopulated placeholders if the stream ends early on error.
	defer func() {
		pf.mu.Lock()
		pf.extents = slices.DeleteFunc(pf.extents, func(e loadedExtent) bool {
			return e.data == nil
		})
		if len(pf.extents) == 0 {
			pf.extents = nil
			pf.active.Store(false)
		}
		pf.mu.Unlock()
	}()

	for range r.Extents {
		e, data, err := r.Next()
		if err != nil {
			pf.err = err
			return
		}
		if !pf.hasOverlap(e.Off, e.Off+e.Len) {
			// The guest already read this extent from disk before it arrived.
			if _, err := io.Copy(io.Discard, data); err != nil {
				pf.err = err
				return
			}
			continue
		}
		buf := make([]byte, e.Len)
		if _, err := io.ReadFull(data, buf); err != nil {
			pf.err = err
			return
		}
		pf.populateExtent(e.Off, buf)
	}
}

// hasOverlap reports whether any remaining entry in pf.extents overlaps [off, end).
func (pf *Prefetch) hasOverlap(off, end int64) bool {
	pf.mu.RLock()
	defer pf.mu.RUnlock()
	idx := sort.Search(len(pf.extents), func(i int) bool {
		return pf.extents[i].end() > off
	})
	return idx < len(pf.extents) && pf.extents[idx].off < end
}

// populateExtent attaches buf (covering [off, off+len(buf))) to any matching
// unpopulated entries remaining in pf.extents.
func (pf *Prefetch) populateExtent(off int64, buf []byte) {
	end := off + int64(len(buf))
	pf.mu.Lock()
	defer pf.mu.Unlock()
	idx := sort.Search(len(pf.extents), func(i int) bool {
		return pf.extents[i].end() > off
	})
	for i := idx; i < len(pf.extents) && pf.extents[i].off < end; i++ {
		piece := pf.extents[i]
		pf.extents[i].data = buf[piece.off-off : piece.end()-off]
	}
}

// Err returns the error that ended loading early, or nil. It blocks until
// loading finishes.
func (pf *Prefetch) Err() error {
	<-pf.done
	return pf.err
}

// consumeRangeLocked removes the byte range [off, end) from pf.extents,
// trimming, splitting, or deleting overlapping extents as needed.
// pf.mu must be held for writing.
func (pf *Prefetch) consumeRangeLocked(off, end int64) {
	idx := sort.Search(len(pf.extents), func(i int) bool {
		return pf.extents[i].end() > off
	})
	delStart, delEnd := -1, -1
	for i := idx; i < len(pf.extents) && pf.extents[i].off < end; i++ {
		e := pf.extents[i]
		eEnd := e.end()
		switch {
		case off <= e.off && eEnd <= end:
			// Extent is fully covered; mark for deletion.
			if delStart < 0 {
				delStart = i
			}
			delEnd = i + 1
		case e.off < off && end < eEnd:
			// Read fell strictly inside one extent; split it into left and right pieces.
			pf.extents[i] = e.sub(e.off, off)
			pf.extents = slices.Insert(pf.extents, i+1, e.sub(end, eEnd))
			return
		case off <= e.off:
			// Prefix consumed; trim the front.
			pf.extents[i] = e.sub(end, eEnd)
		default:
			// Suffix consumed; trim the back.
			pf.extents[i] = e.sub(e.off, off)
		}
	}
	if delStart >= 0 {
		pf.extents = slices.Delete(pf.extents, delStart, delEnd)
	}
	if len(pf.extents) == 0 {
		pf.extents = nil
		pf.active.Store(false)
	}
}

// Layer returns disk with pf in front of it: once an extent's bytes have
// streamed into memory, reads overlapping it are served from memory (removing
// those ranges once read), while any unprefetched or not-yet-arrived gaps are
// read from disk as coalesced spans without waiting on the stream. Before the
// header arrives or after all extents are consumed, reads go straight to disk.
// disk must be the guest's logical disk that the boot extents were recorded
// from, and name its image file's name, such as "disk.qcow2"; if either
// doesn't match the boot extents' Meta, pf is ignored.
func (pf *Prefetch) Layer(name string, disk SizeReaderAt) SizeReaderAt {
	return &layer{pf: pf, name: name, disk: disk}
}

type layer struct {
	pf     *Prefetch
	name   string
	disk   SizeReaderAt
	bypass atomic.Bool // set once meta shows pf does not apply to this disk
}

func (ly *layer) Size() int64 { return ly.disk.Size() }

type diskGap struct {
	start int // start offset within p
	end   int // end offset within p (exclusive)
}

func (ly *layer) ReadAt(p []byte, off int64) (int, error) {
	pf := ly.pf
	if !pf.active.Load() || ly.bypass.Load() {
		return ly.disk.ReadAt(p, off)
	}
	if len(p) == 0 || off < 0 || off >= ly.disk.Size() {
		return ly.disk.ReadAt(p, off)
	}

	want := int(min(int64(len(p)), ly.disk.Size()-off))
	end := off + int64(want)

	var stackGaps [8]diskGap
	gaps := stackGaps[:0]
	overlap := false

	pf.mu.RLock()
	if !pf.active.Load() {
		pf.mu.RUnlock()
		return ly.disk.ReadAt(p, off)
	}
	if pf.meta.Disk != ly.name || pf.meta.DiskSize != ly.disk.Size() {
		pf.mu.RUnlock()
		ly.bypass.Store(true)
		return ly.disk.ReadAt(p, off)
	}
	idx := sort.Search(len(pf.extents), func(i int) bool {
		return pf.extents[i].end() > off
	})
	if idx == len(pf.extents) || pf.extents[idx].off >= end {
		pf.mu.RUnlock()
		return ly.disk.ReadAt(p, off)
	}
	pos := off
	for i := idx; i < len(pf.extents) && pf.extents[i].off < end; i++ {
		e := pf.extents[i]
		overlap = true
		if e.data == nil {
			// Not yet arrived from the stream; leave it in the disk gap.
			continue
		}
		if e.off > pos {
			gaps = append(gaps, diskGap{start: int(pos - off), end: int(e.off - off)})
			pos = e.off
		}
		copyEnd := min(e.end(), end)
		copy(p[pos-off:copyEnd-off], e.data[pos-e.off:copyEnd-e.off])
		pos = copyEnd
	}
	if pos < end {
		gaps = append(gaps, diskGap{start: int(pos - off), end: want})
	}
	pf.mu.RUnlock()

	for _, g := range gaps {
		sub := p[g.start:g.end]
		n, err := ly.disk.ReadAt(sub, off+int64(g.start))
		if err != nil && err != io.EOF {
			return g.start + n, err
		}
		if n < len(sub) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return g.start + n, err
		}
	}

	if overlap {
		pf.mu.Lock()
		pf.consumeRangeLocked(off, end)
		pf.mu.Unlock()
	}

	if want < len(p) {
		return want, io.EOF
	}
	return want, nil
}
