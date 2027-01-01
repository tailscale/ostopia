// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// alignUp rounds v up to a multiple of align (a positive integer).
func alignUp(v, align uint64) uint64 {
	if align <= 1 {
		return v
	}
	return ((v + align - 1) / align) * align
}

// decompressLZ4Legacy decompresses one or more concatenated LZ4 legacy frames
// (magic 0x184C2102, little-endian "\x02\x21\x4c\x18") used by Android v4
// ramdisks without requiring cgo or liblz4.
func decompressLZ4Legacy(src []byte) ([]byte, error) {
	const (
		magic    = uint32(0x184C2102)
		maxBlock = 8 * 1024 * 1024
	)
	var out bytes.Buffer
	blockOut := make([]byte, maxBlock)
	pos := 0
	for pos < len(src) {
		if pos+4 <= len(src) && binary.LittleEndian.Uint32(src[pos:pos+4]) == magic {
			pos += 4
			continue
		}
		if pos+4 > len(src) {
			break
		}
		blkSize := int(binary.LittleEndian.Uint32(src[pos : pos+4]))
		pos += 4
		if blkSize == 0 {
			continue
		}
		if pos+blkSize > len(src) {
			return nil, fmt.Errorf("truncated lz4 legacy block at %d: need %d, have %d", pos, blkSize, len(src)-pos)
		}
		n, err := decompressLZ4Block(src[pos:pos+blkSize], blockOut)
		if err != nil {
			return nil, fmt.Errorf("lz4 block at %d: %w", pos, err)
		}
		out.Write(blockOut[:n])
		pos += blkSize
	}
	return out.Bytes(), nil
}

// decompressLZ4Block decodes a single raw LZ4 block into dst and returns the
// number of uncompressed bytes written.
func decompressLZ4Block(src, dst []byte) (int, error) {
	si, di := 0, 0
	for si < len(src) {
		token := src[si]
		si++
		litLen := int(token >> 4)
		if litLen == 15 {
			for {
				if si >= len(src) {
					return 0, fmt.Errorf("truncated literal length")
				}
				b := src[si]
				si++
				litLen += int(b)
				if b != 255 {
					break
				}
			}
		}
		if si+litLen > len(src) || di+litLen > len(dst) {
			return 0, fmt.Errorf("literal copy out of bounds (litLen=%d)", litLen)
		}
		copy(dst[di:di+litLen], src[si:si+litLen])
		si += litLen
		di += litLen
		if si >= len(src) {
			break
		}
		if si+2 > len(src) {
			return 0, fmt.Errorf("truncated match offset")
		}
		offset := int(binary.LittleEndian.Uint16(src[si : si+2]))
		si += 2
		if offset == 0 || offset > di {
			return 0, fmt.Errorf("invalid match offset %d at dst %d", offset, di)
		}
		matchLen := int(token&0x0f) + 4
		if (token & 0x0f) == 15 {
			for {
				if si >= len(src) {
					return 0, fmt.Errorf("truncated match length")
				}
				b := src[si]
				si++
				matchLen += int(b)
				if b != 255 {
					break
				}
			}
		}
		if di+matchLen > len(dst) {
			return 0, fmt.Errorf("match copy exceeds block limit (matchLen=%d)", matchLen)
		}
		matchPos := di - offset
		for i := 0; i < matchLen; i++ {
			dst[di] = dst[matchPos+i]
			di++
		}
	}
	return di, nil
}

// decompressRamdisk decodes an Android ramdisk blob (LZ4 legacy, gzip, or raw
// CPIO newc) into raw uncompressed CPIO bytes.
func decompressRamdisk(data []byte) ([]byte, error) {
	if len(data) >= 4 && data[0] == 0x02 && data[1] == 0x21 && data[2] == 0x4c && data[3] == 0x18 {
		return decompressLZ4Legacy(data)
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return io.ReadAll(zr)
	}
	if len(data) >= 6 && string(data[:6]) == "070701" {
		return data, nil
	}
	return nil, fmt.Errorf("unsupported ramdisk compression magic: %x", data[:min(len(data), 8)])
}

// unpackBootV4Ramdisk extracts the raw ramdisk section from an Android boot v4
// or init_boot v4 image ("ANDROID!").
func unpackBootV4Ramdisk(img []byte) ([]byte, error) {
	if len(img) < 1584 || string(img[:8]) != "ANDROID!" {
		return nil, fmt.Errorf("not an Android boot v4 image")
	}
	kernelSize := uint64(binary.LittleEndian.Uint32(img[8:12]))
	ramdiskSize := uint64(binary.LittleEndian.Uint32(img[12:16]))
	headerSize := uint64(binary.LittleEndian.Uint32(img[20:24]))
	const page = 4096
	off := alignUp(headerSize, page)
	if kernelSize > 0 {
		off += alignUp(kernelSize, page)
	}
	if ramdiskSize == 0 || off+ramdiskSize > uint64(len(img)) {
		return nil, fmt.Errorf("invalid boot v4 ramdisk range (off=%d size=%d len=%d)", off, ramdiskSize, len(img))
	}
	return img[off : off+ramdiskSize], nil
}

// unpackVendorBootV4Ramdisk extracts the vendor ramdisk section from an
// Android vendor_boot v4 image ("VNDRBOOT").
func unpackVendorBootV4Ramdisk(img []byte) ([]byte, error) {
	if len(img) < 2128 || string(img[:8]) != "VNDRBOOT" {
		return nil, fmt.Errorf("not an Android vendor_boot v4 image")
	}
	pageSize := uint64(binary.LittleEndian.Uint32(img[12:16]))
	vramSize := uint64(binary.LittleEndian.Uint32(img[24:28]))
	headerSize := uint64(binary.LittleEndian.Uint32(img[2096:2100]))
	if pageSize == 0 {
		pageSize = 4096
	}
	off := alignUp(headerSize, pageSize)
	if vramSize == 0 || off+vramSize > uint64(len(img)) {
		return nil, fmt.Errorf("invalid vendor_boot v4 ramdisk range (off=%d size=%d len=%d)", off, vramSize, len(img))
	}
	return img[off : off+vramSize], nil
}

// filterCPIONewc copies all entries from a newc cpio archive whose names
// satisfy keep, preserving the trailing TRAILER!!! entry.
func filterCPIONewc(cpio []byte, keep func(name string) bool) []byte {
	var out bytes.Buffer
	off := 0
	for off+110 <= len(cpio) {
		if string(cpio[off:off+6]) != "070701" {
			break
		}
		fsz, err1 := strconv.ParseUint(string(cpio[off+54:off+62]), 16, 64)
		nsz, err2 := strconv.ParseUint(string(cpio[off+94:off+102]), 16, 64)
		if err1 != nil || err2 != nil || nsz == 0 || off+110+int(nsz) > len(cpio) {
			break
		}
		name := string(cpio[off+110 : off+110+int(nsz)-1])
		doff := (off + 110 + int(nsz) + 3) &^ 3
		end := (doff + int(fsz) + 3) &^ 3
		if end > len(cpio) {
			break
		}
		if name == "TRAILER!!!" {
			out.Write(cpio[off:end])
			break
		}
		if keep(name) {
			out.Write(cpio[off:end])
		}
		off = end
	}
	return out.Bytes()
}

// readCPIONewcFile returns the contents of wantPath from an SVR4 newc CPIO
// archive (or concatenated CPIO archives), or an error if not found.
func readCPIONewcFile(cpio []byte, wantPath string) ([]byte, error) {
	wantPath = strings.TrimPrefix(wantPath, "/")
	pos := 0
	for pos+110 <= len(cpio) {
		if string(cpio[pos:pos+6]) != "070701" {
			// Skip zero padding between concatenated CPIO streams.
			if cpio[pos] == 0 {
				pos++
				continue
			}
			return nil, fmt.Errorf("bad CPIO newc magic at %d: %q", pos, cpio[pos:pos+6])
		}
		var fileSize, nameSize uint64
		if _, err := fmt.Sscanf(string(cpio[pos+54:pos+62]), "%x", &fileSize); err != nil {
			return nil, err
		}
		if _, err := fmt.Sscanf(string(cpio[pos+94:pos+102]), "%x", &nameSize); err != nil {
			return nil, err
		}
		nameStart := pos + 110
		nameEnd := nameStart + int(nameSize)
		if nameEnd > len(cpio) {
			return nil, fmt.Errorf("truncated CPIO entry name at %d", pos)
		}
		name := strings.TrimRight(string(cpio[nameStart:nameEnd]), "\x00")
		name = strings.TrimPrefix(strings.TrimPrefix(name, "./"), "/")
		dataStart := int(alignUp(uint64(nameEnd), 4))
		dataEnd := dataStart + int(fileSize)
		if dataEnd > len(cpio) {
			return nil, fmt.Errorf("truncated CPIO entry data for %q", name)
		}
		next := int(alignUp(uint64(dataEnd), 4))
		if name == "TRAILER!!!" {
			pos = next
			continue
		}
		if name == wantPath {
			out := make([]byte, fileSize)
			copy(out, cpio[dataStart:dataEnd])
			return out, nil
		}
		pos = next
	}
	return nil, fmt.Errorf("file %q not found in CPIO archive", wantPath)
}

type cpioEntry struct {
	Path string
	Mode uint32
	Data []byte
}

// makeCPIONewc constructs an SVR4 newc CPIO archive from entries.
func makeCPIONewc(entries []cpioEntry) []byte {
	var out bytes.Buffer
	pad4 := func() {
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
	}
	for i, e := range entries {
		pathB := append([]byte(e.Path), 0)
		ino := 1001 + i
		fmt.Fprintf(&out, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
			ino, e.Mode, 0, 0, 1, 0, len(e.Data), 0, 0, 0, 0, len(pathB), 0)
		out.Write(pathB)
		pad4()
		out.Write(e.Data)
		pad4()
	}
	trailer := []byte("TRAILER!!!\x00")
	fmt.Fprintf(&out, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
		0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, len(trailer), 0)
	out.Write(trailer)
	pad4()
	return out.Bytes()
}

// buildBootconfigTrailer encodes a Linux bootconfig trailer appended directly
// after a 4-byte-padded initramfs image.
func buildBootconfigTrailer(text string) []byte {
	data := append([]byte(text), 0)
	for len(data)%4 != 0 {
		data = append(data, 0)
	}
	var sum uint32
	for _, b := range data {
		sum += uint32(b)
	}
	var trailer [20]byte
	binary.LittleEndian.PutUint32(trailer[0:4], uint32(len(data)))
	binary.LittleEndian.PutUint32(trailer[4:8], sum)
	copy(trailer[8:20], "#BOOTCONFIG\n")
	return append(data, trailer[:]...)
}

type sparseChunk struct {
	Start   uint64
	End     uint64
	Type    uint16
	FileOff int64
	FillVal uint32
}

type sparseIndex struct {
	BlockSize uint32
	TotalSize uint64
	Chunks    []sparseChunk
}

func parseSparseIndex(f *os.File) (*sparseIndex, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var hdr [28]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, err
	}
	magic := binary.LittleEndian.Uint32(hdr[0:4])
	if magic != 0xED26FF3A {
		return nil, fmt.Errorf("not an Android sparse image (magic %#x)", magic)
	}
	fhs := int64(binary.LittleEndian.Uint16(hdr[8:10]))
	chs := int64(binary.LittleEndian.Uint16(hdr[10:12]))
	blkSz := binary.LittleEndian.Uint32(hdr[12:16])
	totalBlks := uint64(binary.LittleEndian.Uint32(hdr[16:20]))
	totalChunks := int(binary.LittleEndian.Uint32(hdr[20:24]))
	if fhs > 28 {
		if _, err := f.Seek(fhs, io.SeekStart); err != nil {
			return nil, err
		}
	}
	chunks := make([]sparseChunk, 0, totalChunks)
	var outOff uint64
	var ch [12]byte
	for i := 0; i < totalChunks; i++ {
		if _, err := io.ReadFull(f, ch[:]); err != nil {
			return nil, err
		}
		ctype := binary.LittleEndian.Uint16(ch[0:2])
		cszBlks := uint64(binary.LittleEndian.Uint32(ch[4:8]))
		totalSz := int64(binary.LittleEndian.Uint32(ch[8:12]))
		if chs > 12 {
			if _, err := f.Seek(chs-12, io.SeekCurrent); err != nil {
				return nil, err
			}
		}
		dataSz := totalSz - chs
		fileOff, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		outLen := cszBlks * uint64(blkSz)
		var fillVal uint32
		if ctype == 0xCAC2 {
			var fb [4]byte
			if _, err := io.ReadFull(f, fb[:]); err != nil {
				return nil, err
			}
			fillVal = binary.LittleEndian.Uint32(fb[:])
			if dataSz > 4 {
				if _, err := f.Seek(dataSz-4, io.SeekCurrent); err != nil {
					return nil, err
				}
			}
		} else if dataSz > 0 {
			if _, err := f.Seek(dataSz, io.SeekCurrent); err != nil {
				return nil, err
			}
		}
		chunks = append(chunks, sparseChunk{
			Start:   outOff,
			End:     outOff + outLen,
			Type:    ctype,
			FileOff: fileOff,
			FillVal: fillVal,
		})
		outOff += outLen
	}
	return &sparseIndex{
		BlockSize: blkSz,
		TotalSize: totalBlks * uint64(blkSz),
		Chunks:    chunks,
	}, nil
}

func (si *sparseIndex) readAt(f *os.File, offset, length uint64) ([]byte, error) {
	out := make([]byte, length)
	pos := offset
	end := offset + length
	dstPos := uint64(0)
	for _, c := range si.Chunks {
		if c.End <= pos {
			continue
		}
		if c.Start >= end {
			break
		}
		s := max(pos, c.Start)
		e := min(end, c.End)
		n := e - s
		switch c.Type {
		case 0xCAC1: // RAW
			if _, err := f.ReadAt(out[dstPos:dstPos+n], c.FileOff+int64(s-c.Start)); err != nil {
				return nil, err
			}
		case 0xCAC2: // FILL
			if c.FillVal != 0 {
				var fb [4]byte
				binary.LittleEndian.PutUint32(fb[:], c.FillVal)
				base := (s - c.Start) % 4
				for i := uint64(0); i < n; i++ {
					out[dstPos+i] = fb[(base+i)%4]
				}
			}
		}
		dstPos += n
		pos = e
	}
	return out, nil
}

// unsparseInto writes an Android sparse image into dst at destOffset while
// leaving DONT_CARE and zero FILL regions sparse on disk.
func unsparseInto(sparsePath string, dst *os.File, destOffset int64) (uint64, error) {
	f, err := os.Open(sparsePath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	si, err := parseSparseIndex(f)
	if err != nil {
		return 0, err
	}
	buf := make([]byte, 4*1024*1024)
	for _, c := range si.Chunks {
		outLen := c.End - c.Start
		switch c.Type {
		case 0xCAC1: // RAW
			rem := outLen
			srcOff := c.FileOff
			dstOff := destOffset + int64(c.Start)
			for rem > 0 {
				n := min(rem, uint64(len(buf)))
				if _, err := f.ReadAt(buf[:n], srcOff); err != nil {
					return 0, err
				}
				if !isAllZero(buf[:n]) {
					if _, err := dst.WriteAt(buf[:n], dstOff); err != nil {
						return 0, err
					}
				}
				srcOff += int64(n)
				dstOff += int64(n)
				rem -= n
			}
		case 0xCAC2: // FILL
			if c.FillVal != 0 {
				var fb [4]byte
				binary.LittleEndian.PutUint32(fb[:], c.FillVal)
				for i := 0; i < len(buf); i += 4 {
					copy(buf[i:i+4], fb[:])
				}
				rem := outLen
				dstOff := destOffset + int64(c.Start)
				for rem > 0 {
					n := min(rem, uint64(len(buf)))
					if _, err := dst.WriteAt(buf[:n], dstOff); err != nil {
						return 0, err
					}
					dstOff += int64(n)
					rem -= n
				}
			}
		}
	}
	return si.TotalSize, nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// extractLPPartitions extracts the named logical partitions from a sparse
// Android super.img into outDir/<name>.img and returns a map of name -> path.
func extractLPPartitions(sparseSuperPath, outDir string, wantNames map[string]bool) (map[string]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(sparseSuperPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	si, err := parseSparseIndex(f)
	if err != nil {
		return nil, err
	}

	mhdr, err := si.readAt(f, 12288, 256)
	if err != nil {
		return nil, err
	}
	if binary.LittleEndian.Uint32(mhdr[0:4]) != 0x414C5030 {
		return nil, fmt.Errorf("bad LP metadata magic in %s", sparseSuperPath)
	}
	hsz := uint64(binary.LittleEndian.Uint32(mhdr[8:12]))
	tablesSize := uint64(binary.LittleEndian.Uint32(mhdr[44:48]))
	pOff := binary.LittleEndian.Uint32(mhdr[80:84])
	pNum := binary.LittleEndian.Uint32(mhdr[84:88])
	pEsz := binary.LittleEndian.Uint32(mhdr[88:92])
	eOff := binary.LittleEndian.Uint32(mhdr[92:96])
	eNum := binary.LittleEndian.Uint32(mhdr[96:100])
	eEsz := binary.LittleEndian.Uint32(mhdr[100:104])

	tables, err := si.readAt(f, 12288+hsz, tablesSize)
	if err != nil {
		return nil, err
	}
	type lpExtent struct {
		numSec     uint64
		targetType uint32
		targetData uint64
	}
	extents := make([]lpExtent, eNum)
	for i := uint32(0); i < eNum; i++ {
		eb := tables[eOff+i*eEsz : eOff+(i+1)*eEsz]
		extents[i] = lpExtent{
			numSec:     binary.LittleEndian.Uint64(eb[0:8]),
			targetType: binary.LittleEndian.Uint32(eb[8:12]),
			targetData: binary.LittleEndian.Uint64(eb[12:20]),
		}
	}

	extracted := make(map[string]string)
	for i := uint32(0); i < pNum; i++ {
		pb := tables[pOff+i*pEsz : pOff+(i+1)*pEsz]
		pname := strings.TrimRight(string(pb[:36]), "\x00")
		if !wantNames[pname] {
			continue
		}
		firstExt := binary.LittleEndian.Uint32(pb[40:44])
		numExt := binary.LittleEndian.Uint32(pb[44:48])
		dstPath := filepath.Join(outDir, pname+".img")
		outF, err := os.Create(dstPath)
		if err != nil {
			return nil, err
		}
		var outOff int64
		for j := uint32(0); j < numExt; j++ {
			ex := extents[firstExt+j]
			nbytes := ex.numSec * 512
			if ex.targetType == 0 {
				off := ex.targetData * 512
				rem := nbytes
				for rem > 0 {
					step := min(rem, uint64(4*1024*1024))
					chunk, err := si.readAt(f, off, step)
					if err != nil {
						outF.Close()
						return nil, err
					}
					if _, err := outF.WriteAt(chunk, outOff); err != nil {
						outF.Close()
						return nil, err
					}
					off += step
					outOff += int64(step)
					rem -= step
				}
			} else {
				outOff += int64(nbytes)
				if err := outF.Truncate(outOff); err != nil {
					outF.Close()
					return nil, err
				}
			}
		}
		if err := outF.Close(); err != nil {
			return nil, err
		}
		extracted[pname] = dstPath
	}
	return extracted, nil
}

// extractLPPartitionsFromZip extracts the requested logical partitions from
// super.img inside zipPath into outDir/<name>.img. When super.img is a raw
// (non-sparse) LP image, it streams directly from the zip entry sequentially
// without writing the multi-GiB super.img to disk.
func extractLPPartitionsFromZip(zipPath, member, outDir string, wantNames map[string]bool) (map[string]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	var zf *zip.File
	for _, f := range zr.File {
		if f.Name == member {
			zf = f
			break
		}
	}
	if zf == nil {
		return nil, fmt.Errorf("%s not found in %s", member, zipPath)
	}

	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	// Peek the first 4 bytes to detect Android sparse vs raw LP image.
	var magic [4]byte
	if _, err := io.ReadFull(rc, magic[:]); err != nil {
		return nil, fmt.Errorf("reading %s magic: %w", member, err)
	}
	if binary.LittleEndian.Uint32(magic[:]) == 0xED26FF3A {
		_ = rc.Close()
		tmpSparse := filepath.Join(outDir, ".super-sparse.img")
		if err := extractZipEntry(zipPath, member, tmpSparse); err != nil {
			return nil, err
		}
		defer os.Remove(tmpSparse)
		return extractLPPartitions(tmpSparse, outDir, wantNames)
	}

	// Skip from offset 4 to the primary LP metadata header at offset 12288 (0x3000).
	if _, err := io.CopyN(io.Discard, rc, 12288-4); err != nil {
		return nil, fmt.Errorf("seeking to LP header in %s: %w", member, err)
	}
	var mhdr [256]byte
	if _, err := io.ReadFull(rc, mhdr[:]); err != nil {
		return nil, fmt.Errorf("reading LP header in %s: %w", member, err)
	}
	if binary.LittleEndian.Uint32(mhdr[0:4]) != 0x414C5030 {
		return nil, fmt.Errorf("bad LP metadata magic in %s/%s", zipPath, member)
	}
	hsz := int64(binary.LittleEndian.Uint32(mhdr[8:12]))
	tablesSize := int64(binary.LittleEndian.Uint32(mhdr[44:48]))
	pOff := binary.LittleEndian.Uint32(mhdr[80:84])
	pNum := binary.LittleEndian.Uint32(mhdr[84:88])
	pEsz := binary.LittleEndian.Uint32(mhdr[88:92])
	eOff := binary.LittleEndian.Uint32(mhdr[92:96])
	eNum := binary.LittleEndian.Uint32(mhdr[96:100])
	eEsz := binary.LittleEndian.Uint32(mhdr[100:104])

	if hsz > 256 {
		if _, err := io.CopyN(io.Discard, rc, hsz-256); err != nil {
			return nil, err
		}
	}
	tables := make([]byte, tablesSize)
	if _, err := io.ReadFull(rc, tables); err != nil {
		return nil, fmt.Errorf("reading LP tables in %s: %w", member, err)
	}
	curPos := 12288 + hsz + tablesSize

	type lpExtent struct {
		numSec     uint64
		targetType uint32
		targetData uint64
	}
	extents := make([]lpExtent, eNum)
	for i := uint32(0); i < eNum; i++ {
		eb := tables[eOff+i*eEsz : eOff+(i+1)*eEsz]
		extents[i] = lpExtent{
			numSec:     binary.LittleEndian.Uint64(eb[0:8]),
			targetType: binary.LittleEndian.Uint32(eb[8:12]),
			targetData: binary.LittleEndian.Uint64(eb[12:20]),
		}
	}

	type copySpan struct {
		srcOff int64
		length int64
		dstOff int64
		file   *os.File
	}
	var spans []copySpan
	extracted := make(map[string]string)
	openFiles := make([]*os.File, 0, len(wantNames))
	defer func() {
		for _, f := range openFiles {
			_ = f.Close()
		}
	}()

	for i := uint32(0); i < pNum; i++ {
		pb := tables[pOff+i*pEsz : pOff+(i+1)*pEsz]
		pname := strings.TrimRight(string(pb[:36]), "\x00")
		if !wantNames[pname] {
			continue
		}
		firstExt := binary.LittleEndian.Uint32(pb[40:44])
		numExt := binary.LittleEndian.Uint32(pb[44:48])
		dstPath := filepath.Join(outDir, pname+".img")
		outF, err := os.Create(dstPath)
		if err != nil {
			return nil, err
		}
		openFiles = append(openFiles, outF)
		extracted[pname] = dstPath

		var outOff int64
		for j := uint32(0); j < numExt; j++ {
			ex := extents[firstExt+j]
			nbytes := int64(ex.numSec * 512)
			if ex.targetType == 0 {
				spans = append(spans, copySpan{
					srcOff: int64(ex.targetData * 512),
					length: nbytes,
					dstOff: outOff,
					file:   outF,
				})
			}
			outOff += nbytes
		}
		if err := outF.Truncate(outOff); err != nil {
			return nil, err
		}
	}

	// Sort spans by source offset so we stream super.img in a single forward pass.
	slices.SortFunc(spans, func(a, b copySpan) int {
		if a.srcOff < b.srcOff {
			return -1
		}
		if a.srcOff > b.srcOff {
			return 1
		}
		return 0
	})

	buf := make([]byte, 4<<20)
	for _, sp := range spans {
		if sp.srcOff < curPos {
			return nil, fmt.Errorf("overlapping LP extents at offset %d (curPos=%d)", sp.srcOff, curPos)
		}
		if sp.srcOff > curPos {
			if _, err := io.CopyN(io.Discard, rc, sp.srcOff-curPos); err != nil {
				return nil, fmt.Errorf("skipping to extent offset %d: %w", sp.srcOff, err)
			}
			curPos = sp.srcOff
		}
		rem := sp.length
		dstOff := sp.dstOff
		for rem > 0 {
			n := int(min(rem, int64(len(buf))))
			if _, err := io.ReadFull(rc, buf[:n]); err != nil {
				return nil, fmt.Errorf("reading extent at %d: %w", curPos, err)
			}
			if !isAllZero(buf[:n]) {
				if _, err := sp.file.WriteAt(buf[:n], dstOff); err != nil {
					return nil, err
				}
			}
			curPos += int64(n)
			dstOff += int64(n)
			rem -= int64(n)
		}
	}
	return extracted, nil
}

type lpPartSpec struct {
	Name string
	Path string
}

// computeSuperLPMiB computes the tight 1 MiB-aligned super partition size in
// MiB required to hold parts plus v10.2 LP metadata and 1 MiB headroom.
func computeSuperLPMiB(parts []lpPartSpec) (uint64, error) {
	const align = 1024 * 1024
	curOff := uint64(align)
	for _, p := range parts {
		fi, err := os.Stat(p.Path)
		if err != nil {
			return 0, err
		}
		numSec := alignUp(uint64(fi.Size()), 4096) / 512
		curOff += alignUp(numSec*512, align)
	}
	return (curOff + align) / (1024 * 1024), nil
}

// writeSuperLP writes AOSP liblp v10.2 geometry, primary+backup metadata slots,
// and 1 MiB-aligned logical partition payloads into dst starting at superStartByte.
func writeSuperLP(dst *os.File, superStartByte int64, parts []lpPartSpec) (uint64, error) {
	const (
		align  = 1024 * 1024
		mmax   = 65536
		mslots = 3
		lbs    = 4096
		hsz    = 256
	)
	type placedPart struct {
		name     string
		path     string
		startSec uint64
		numSec   uint64
	}
	curOff := uint64(align)
	placed := make([]placedPart, 0, len(parts))
	for _, p := range parts {
		fi, err := os.Stat(p.Path)
		if err != nil {
			return 0, err
		}
		numSec := alignUp(uint64(fi.Size()), 4096) / 512
		placed = append(placed, placedPart{
			name:     p.Name,
			path:     p.Path,
			startSec: curOff / 512,
			numSec:   numSec,
		})
		curOff += alignUp(numSec*512, align)
	}
	superSize := curOff + align
	superMiB := superSize / (1024 * 1024)

	var partTbl, extTbl bytes.Buffer
	for i, pp := range placed {
		var pb [52]byte
		copy(pb[:36], pp.name)
		binary.LittleEndian.PutUint32(pb[36:40], 1) // LP_PARTITION_ATTR_READONLY
		binary.LittleEndian.PutUint32(pb[40:44], uint32(i))
		binary.LittleEndian.PutUint32(pb[44:48], 1)
		binary.LittleEndian.PutUint32(pb[48:52], 0) // group "default"
		partTbl.Write(pb[:])

		var eb [24]byte
		binary.LittleEndian.PutUint64(eb[0:8], pp.numSec)
		binary.LittleEndian.PutUint32(eb[8:12], 0) // LP_TARGET_TYPE_LINEAR
		binary.LittleEndian.PutUint64(eb[12:20], pp.startSec)
		binary.LittleEndian.PutUint32(eb[20:24], 0)
		extTbl.Write(eb[:])
	}
	var grpTbl [48]byte
	copy(grpTbl[:36], "default")

	var bdevTbl [64]byte
	binary.LittleEndian.PutUint64(bdevTbl[0:8], 2048)
	binary.LittleEndian.PutUint32(bdevTbl[8:12], align)
	binary.LittleEndian.PutUint32(bdevTbl[12:16], 0)
	binary.LittleEndian.PutUint64(bdevTbl[16:24], superSize)
	copy(bdevTbl[24:60], "super")

	var tables bytes.Buffer
	pOff := uint32(0)
	tables.Write(partTbl.Bytes())
	eOff := uint32(tables.Len())
	tables.Write(extTbl.Bytes())
	gOff := uint32(tables.Len())
	tables.Write(grpTbl[:])
	bOff := uint32(tables.Len())
	tables.Write(bdevTbl[:])
	tableBytes := tables.Bytes()

	tchk := sha256.Sum256(tableBytes)
	var hdrBody [hsz]byte
	binary.LittleEndian.PutUint32(hdrBody[0:4], 0x414C5030)
	binary.LittleEndian.PutUint16(hdrBody[4:6], 10)
	binary.LittleEndian.PutUint16(hdrBody[6:8], 2)
	binary.LittleEndian.PutUint32(hdrBody[8:12], hsz)
	binary.LittleEndian.PutUint32(hdrBody[44:48], uint32(len(tableBytes)))
	copy(hdrBody[48:80], tchk[:])
	binary.LittleEndian.PutUint32(hdrBody[80:84], pOff)
	binary.LittleEndian.PutUint32(hdrBody[84:88], uint32(len(placed)))
	binary.LittleEndian.PutUint32(hdrBody[88:92], 52)
	binary.LittleEndian.PutUint32(hdrBody[92:96], eOff)
	binary.LittleEndian.PutUint32(hdrBody[96:100], uint32(len(placed)))
	binary.LittleEndian.PutUint32(hdrBody[100:104], 24)
	binary.LittleEndian.PutUint32(hdrBody[104:108], gOff)
	binary.LittleEndian.PutUint32(hdrBody[108:112], 1)
	binary.LittleEndian.PutUint32(hdrBody[112:116], 48)
	binary.LittleEndian.PutUint32(hdrBody[116:120], bOff)
	binary.LittleEndian.PutUint32(hdrBody[120:124], 1)
	binary.LittleEndian.PutUint32(hdrBody[124:128], 64)
	hchk := sha256.Sum256(hdrBody[:])
	copy(hdrBody[12:44], hchk[:])
	metaBlob := append(hdrBody[:], tableBytes...)

	var geom [52]byte
	binary.LittleEndian.PutUint32(geom[0:4], 0x616C4467)
	binary.LittleEndian.PutUint32(geom[4:8], 52)
	binary.LittleEndian.PutUint32(geom[40:44], mmax)
	binary.LittleEndian.PutUint32(geom[44:48], mslots)
	binary.LittleEndian.PutUint32(geom[48:52], lbs)
	gchk := sha256.Sum256(geom[:])
	copy(geom[8:40], gchk[:])

	if _, err := dst.WriteAt(geom[:], superStartByte+4096); err != nil {
		return 0, err
	}
	if _, err := dst.WriteAt(geom[:], superStartByte+8192); err != nil {
		return 0, err
	}
	for slot := 0; slot < mslots*2; slot++ {
		if _, err := dst.WriteAt(metaBlob, superStartByte+12288+int64(slot)*mmax); err != nil {
			return 0, err
		}
	}

	for _, pp := range placed {
		if err := copySparseFileAt(dst, pp.path, superStartByte+int64(pp.startSec*512)); err != nil {
			return 0, fmt.Errorf("writing logical partition %s: %w", pp.name, err)
		}
	}
	return superMiB, nil
}

func copySparseFileAt(dst *os.File, srcPath string, destOff int64) error {
	sf, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer sf.Close()
	buf := make([]byte, 4*1024*1024)
	off := destOff
	for {
		n, err := sf.Read(buf)
		if n > 0 {
			if !isAllZero(buf[:n]) {
				if _, werr := dst.WriteAt(buf[:n], off); werr != nil {
					return werr
				}
			}
			off += int64(n)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type gptPartSpec struct {
	Name     string
	StartMiB uint64
	SizeMiB  uint64
	PartUUID [16]byte // optional; deterministic UUID derived from index if zero
}

// writeGPT writes a protective MBR plus valid primary and backup GPT headers
// and 128-entry partition tables directly to f without requiring sgdisk.
func writeGPT(f *os.File, totalMiB uint64, parts []gptPartSpec) error {
	const (
		secSize    = 512
		numEntries = 128
		entrySize  = 128
	)
	totalBytes := int64(totalMiB) * 1024 * 1024
	if err := f.Truncate(totalBytes); err != nil {
		return err
	}
	totalLBA := uint64(totalBytes) / secSize
	lastLBA := totalLBA - 1
	backupEntriesLBA := lastLBA - (numEntries*entrySize)/secSize

	// Linux filesystem data GUID (0FC63DAF-8483-4772-8E79-3D69D8477DE4) in mixed-endian GPT layout.
	linuxDataGUID := [16]byte{
		0xaf, 0x3d, 0xc6, 0x0f, 0x83, 0x84, 0x72, 0x47,
		0x8e, 0x79, 0x3d, 0x69, 0xd8, 0x47, 0x7d, 0xe4,
	}

	// Protective MBR at LBA 0.
	var mbr [secSize]byte
	mbr[446+4] = 0xEE // GPT protective partition
	binary.LittleEndian.PutUint32(mbr[446+8:446+12], 1)
	mbrSectors := uint32(min(totalLBA-1, uint64(0xFFFFFFFF)))
	binary.LittleEndian.PutUint32(mbr[446+12:446+16], mbrSectors)
	mbr[510] = 0x55
	mbr[511] = 0xAA
	if _, err := f.WriteAt(mbr[:], 0); err != nil {
		return err
	}

	// Partition entry array (128 * 128 = 16384 bytes = 32 sectors).
	entries := make([]byte, numEntries*entrySize)
	for i, p := range parts {
		if i >= numEntries {
			return fmt.Errorf("too many GPT partitions (%d)", len(parts))
		}
		e := entries[i*entrySize : (i+1)*entrySize]
		copy(e[0:16], linuxDataGUID[:])
		uuid := p.PartUUID
		if isAllZero(uuid[:]) {
			h := sha256.Sum256([]byte(fmt.Sprintf("ostopia-android-part-%d-%s", i+1, p.Name)))
			copy(uuid[:], h[:16])
			uuid[6] = (uuid[6] & 0x0f) | 0x40
			uuid[8] = (uuid[8] & 0x3f) | 0x80
		}
		copy(e[16:32], uuid[:])
		startLBA := p.StartMiB * 2048
		endLBA := (p.StartMiB+p.SizeMiB)*2048 - 1
		binary.LittleEndian.PutUint64(e[32:40], startLBA)
		binary.LittleEndian.PutUint64(e[40:48], endLBA)
		u16 := utf16.Encode([]rune(p.Name))
		for j := 0; j < len(u16) && j < 36; j++ {
			binary.LittleEndian.PutUint16(e[56+j*2:56+j*2+2], u16[j])
		}
	}
	entriesCRC := crc32.ChecksumIEEE(entries)

	diskGUID := sha256.Sum256([]byte("ostopia-android-gpt-disk"))
	diskGUID[6] = (diskGUID[6] & 0x0f) | 0x40
	diskGUID[8] = (diskGUID[8] & 0x3f) | 0x80

	buildHeader := func(myLBA, altLBA, partEntriesLBA uint64) [secSize]byte {
		var h [secSize]byte
		copy(h[0:8], "EFI PART")
		binary.LittleEndian.PutUint32(h[8:12], 0x00010000)
		binary.LittleEndian.PutUint32(h[12:16], 92)
		binary.LittleEndian.PutUint64(h[24:32], myLBA)
		binary.LittleEndian.PutUint64(h[32:40], altLBA)
		binary.LittleEndian.PutUint64(h[40:48], 34)
		binary.LittleEndian.PutUint64(h[48:56], backupEntriesLBA-1)
		copy(h[56:72], diskGUID[:16])
		binary.LittleEndian.PutUint64(h[72:80], partEntriesLBA)
		binary.LittleEndian.PutUint32(h[80:84], numEntries)
		binary.LittleEndian.PutUint32(h[84:88], entrySize)
		binary.LittleEndian.PutUint32(h[88:92], entriesCRC)
		binary.LittleEndian.PutUint32(h[16:20], crc32.ChecksumIEEE(h[:92]))
		return h
	}

	primHdr := buildHeader(1, lastLBA, 2)
	backHdr := buildHeader(lastLBA, 1, backupEntriesLBA)

	if _, err := f.WriteAt(primHdr[:], secSize); err != nil {
		return err
	}
	if _, err := f.WriteAt(entries, 2*secSize); err != nil {
		return err
	}
	if _, err := f.WriteAt(entries, int64(backupEntriesLBA*secSize)); err != nil {
		return err
	}
	if _, err := f.WriteAt(backHdr[:], int64(lastLBA*secSize)); err != nil {
		return err
	}
	return nil
}

// extractZipEntry extracts a single named member from a zip archive to dstPath.
func extractZipEntry(zipPath, member, dstPath string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == member {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			out, err := os.Create(dstPath)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, rc)
			serr := out.Close()
			if cerr != nil {
				return cerr
			}
			return serr
		}
	}
	return fmt.Errorf("entry %q not found in %s", member, zipPath)
}

// extractZipEntryBytes reads a single named member from a zip archive into memory.
func extractZipEntryBytes(zipPath, member string) ([]byte, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == member {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, fmt.Errorf("entry %q not found in %s", member, zipPath)
}

// extractExt4FromImage writes the raw ext4 filesystem out of srcPath into
// dstPath, handling raw ext4 images, Android sparse ext4 images, and
// GPT-wrapped ext4 images (such as Android SDK vendor.img).
func extractExt4FromImage(srcPath, dstPath string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var probe [2048]byte
	if _, err := io.ReadFull(f, probe[:]); err != nil {
		return err
	}
	// Android sparse image?
	if binary.LittleEndian.Uint32(probe[0:4]) == 0xED26FF3A {
		out, err := os.Create(dstPath)
		if err != nil {
			return err
		}
		total, uerr := unsparseInto(srcPath, out, 0)
		if uerr == nil {
			uerr = out.Truncate(int64(total))
		}
		cerr := out.Close()
		if uerr != nil {
			return uerr
		}
		return cerr
	}
	// Raw ext4 filesystem?
	if binary.LittleEndian.Uint16(probe[1024+56:1024+58]) == 0xEF53 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		out, err := os.Create(dstPath)
		if err != nil {
			return err
		}
		_, cerr := io.Copy(out, f)
		serr := out.Close()
		if cerr != nil {
			return cerr
		}
		return serr
	}
	// GPT-wrapped ext4 image (e.g. Android SDK vendor.img)?
	if string(probe[512:520]) == "EFI PART" {
		partEntriesLBA := binary.LittleEndian.Uint64(probe[512+72 : 512+80])
		numEntries := binary.LittleEndian.Uint32(probe[512+80 : 512+84])
		entrySize := binary.LittleEndian.Uint32(probe[512+84 : 512+88])
		for i := uint32(0); i < numEntries && i < 128; i++ {
			ent := make([]byte, entrySize)
			if _, err := f.ReadAt(ent, int64(partEntriesLBA*512+uint64(i*entrySize))); err != nil {
				break
			}
			if isAllZero(ent[:16]) {
				continue
			}
			startLBA := binary.LittleEndian.Uint64(ent[32:40])
			endLBA := binary.LittleEndian.Uint64(ent[40:48])
			if endLBA <= startLBA {
				continue
			}
			var sb [2]byte
			if _, err := f.ReadAt(sb[:], int64(startLBA*512)+1024+56); err == nil && binary.LittleEndian.Uint16(sb[:]) == 0xEF53 {
				partLen := int64((endLBA - startLBA + 1) * 512)
				out, err := os.Create(dstPath)
				if err != nil {
					return err
				}
				_, cerr := io.Copy(out, io.NewSectionReader(f, int64(startLBA*512), partLen))
				serr := out.Close()
				if cerr != nil {
					return cerr
				}
				return serr
			}
		}
	}
	return fmt.Errorf("could not locate ext4 filesystem in %s", srcPath)
}

// setPropLines updates or appends key=value entries in an Android build.prop
// text block while preserving comments and unrelated keys.
func setPropLines(content string, kvs []string) string {
	want := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		k, _, _ := strings.Cut(kv, "=")
		want[k] = kv
	}
	seen := make(map[string]bool, len(kvs))
	var out []string
	for _, line := range strings.Split(strings.TrimRight(content, "\n"), "\n") {
		trim := strings.TrimSpace(line)
		if trim != "" && !strings.HasPrefix(trim, "#") && strings.Contains(line, "=") {
			k, _, _ := strings.Cut(line, "=")
			k = strings.TrimSpace(k)
			if repl, ok := want[k]; ok {
				if !seen[k] {
					out = append(out, repl)
					seen[k] = true
				}
				continue
			}
		}
		out = append(out, line)
	}
	for _, kv := range kvs {
		k, _, _ := strings.Cut(kv, "=")
		if !seen[k] {
			out = append(out, kv)
		}
	}
	return strings.Join(out, "\n") + "\n"
}
