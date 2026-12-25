// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/ulikunitz/xz"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protowire"
)

// This file extracts partition images from a full Android A/B OTA zip's
// payload.bin, the update_engine payload format:
// https://android.googlesource.com/platform/system/update_engine/+/HEAD/update_metadata.proto
// It handles only the operations that full (non-delta) payloads use.

// Install operation types from update_metadata.proto.
const (
	opReplace   uint64 = 0
	opReplaceBZ uint64 = 1
	opZero      uint64 = 6
	opDiscard   uint64 = 7
	opReplaceXZ uint64 = 8
)

// extent is a range of blocks in a partition.
type extent struct {
	startBlock, numBlocks uint64
}

// installOp is one install operation: data to write to dstExtents.
type installOp struct {
	typ                 uint64
	dataOffset, dataLen uint64 // within the payload's data blob
	dstExtents          []extent
}

// partitionUpdate is a partition's new contents.
type partitionUpdate struct {
	name string
	size uint64 // new_partition_info.size
	hash []byte // new_partition_info.hash: SHA-256 of the image
	ops  []installOp
}

// payload is a parsed payload.bin.
type payload struct {
	r          io.ReaderAt // payload.bin
	dataOffset int64       // of the data blob within r
	blockSize  uint64
	partitions []partitionUpdate
}

// openOTAPayload returns the payload.bin of the OTA zip at path, read in
// place because OTA zips store it uncompressed. The caller must close the
// returned file.
func openOTAPayload(path string) (*payload, *os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	for _, zf := range zr.File {
		if zf.Name != "payload.bin" {
			continue
		}
		if zf.Method != zip.Store {
			f.Close()
			return nil, nil, fmt.Errorf("payload.bin is compressed (method %d)", zf.Method)
		}
		off, err := zf.DataOffset()
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		p, err := parsePayload(io.NewSectionReader(f, off, int64(zf.UncompressedSize64)))
		if err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("payload.bin: %w", err)
		}
		return p, f, nil
	}
	f.Close()
	return nil, nil, errors.New("no payload.bin in OTA zip")
}

// parsePayload parses the header and manifest of the payload in r.
func parsePayload(r io.ReaderAt) (*payload, error) {
	var hdr [24]byte
	if _, err := r.ReadAt(hdr[:], 0); err != nil {
		return nil, err
	}
	if string(hdr[:4]) != "CrAU" {
		return nil, fmt.Errorf("bad magic %q", hdr[:4])
	}
	version := binary.BigEndian.Uint64(hdr[4:])
	manifestLen := binary.BigEndian.Uint64(hdr[12:])
	off := int64(20)
	var sigLen uint32
	if version >= 2 {
		sigLen = binary.BigEndian.Uint32(hdr[20:])
		off = 24
	}
	if manifestLen > 64<<20 {
		return nil, fmt.Errorf("manifest size %d too large", manifestLen)
	}
	manifest := make([]byte, manifestLen)
	if _, err := r.ReadAt(manifest, off); err != nil {
		return nil, err
	}
	p := &payload{
		r:          r,
		dataOffset: off + int64(manifestLen) + int64(sigLen),
		blockSize:  4096,
	}
	err := forEachField(manifest, func(num protowire.Number, v uint64, b []byte) error {
		switch num {
		case 3: // block_size
			p.blockSize = v
		case 13: // partitions
			pu, err := parsePartitionUpdate(b)
			if err != nil {
				return err
			}
			p.partitions = append(p.partitions, pu)
		}
		return nil
	})
	return p, err
}

func parsePartitionUpdate(b []byte) (partitionUpdate, error) {
	var pu partitionUpdate
	err := forEachField(b, func(num protowire.Number, v uint64, b []byte) error {
		switch num {
		case 1: // partition_name
			pu.name = string(b)
		case 7: // new_partition_info
			return forEachField(b, func(num protowire.Number, v uint64, b []byte) error {
				switch num {
				case 1:
					pu.size = v
				case 2:
					pu.hash = b
				}
				return nil
			})
		case 8: // operations
			op, err := parseInstallOp(b)
			if err != nil {
				return err
			}
			pu.ops = append(pu.ops, op)
		}
		return nil
	})
	return pu, err
}

func parseInstallOp(b []byte) (installOp, error) {
	var op installOp
	err := forEachField(b, func(num protowire.Number, v uint64, b []byte) error {
		switch num {
		case 1:
			op.typ = v
		case 2:
			op.dataOffset = v
		case 3:
			op.dataLen = v
		case 6: // dst_extents
			var e extent
			err := forEachField(b, func(num protowire.Number, v uint64, _ []byte) error {
				switch num {
				case 1:
					e.startBlock = v
				case 2:
					e.numBlocks = v
				}
				return nil
			})
			op.dstExtents = append(op.dstExtents, e)
			return err
		}
		return nil
	})
	return op, err
}

// forEachField calls fn for each field of the protobuf message b, with v
// set for varint fields and b for length-delimited ones. It skips fields of
// other wire types.
func forEachField(b []byte, fn func(num protowire.Number, v uint64, b []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var v uint64
		var val []byte
		switch typ {
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(b)
		case protowire.BytesType:
			val, n = protowire.ConsumeBytes(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if typ == protowire.VarintType || typ == protowire.BytesType {
			if err := fn(num, v, val); err != nil {
				return err
			}
		}
	}
	return nil
}

// extract writes the named partition's image to dst and checks its hash.
func (p *payload) extract(name, dst string) error {
	var pu *partitionUpdate
	for i := range p.partitions {
		if p.partitions[i].name == name {
			pu = &p.partitions[i]
		}
	}
	if pu == nil {
		return fmt.Errorf("no partition %q in payload", name)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(pu.size)); err != nil {
		f.Close()
		return err
	}
	// Operations write disjoint extents, so apply them in parallel because
	// decompression dominates runtime.
	var eg errgroup.Group
	eg.SetLimit(runtime.NumCPU())
	for i, op := range pu.ops {
		eg.Go(func() error {
			if err := p.apply(f, op); err != nil {
				return fmt.Errorf("partition %s operation %d: %w", name, i, err)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		f.Close()
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, int64(pu.size))); err != nil {
		f.Close()
		return err
	}
	if got := h.Sum(nil); !bytes.Equal(got, pu.hash) {
		f.Close()
		return fmt.Errorf("partition %s has SHA-256 %x; payload says %x", name, got, pu.hash)
	}
	return f.Close()
}

// apply performs op on the partition image f.
func (p *payload) apply(f *os.File, op installOp) error {
	var data io.Reader
	switch op.typ {
	case opZero, opDiscard:
		return nil // f starts out zeroed
	case opReplace, opReplaceBZ, opReplaceXZ:
		// Buffer reads because the decompressors read in small chunks.
		data = bufio.NewReaderSize(io.NewSectionReader(p.r, p.dataOffset+int64(op.dataOffset), int64(op.dataLen)), 1<<20)
	default:
		return fmt.Errorf("unsupported operation type %d (not a full OTA?)", op.typ)
	}
	switch op.typ {
	case opReplaceBZ:
		data = bzip2.NewReader(data)
	case opReplaceXZ:
		xr, err := xz.NewReader(data)
		if err != nil {
			return err
		}
		data = xr
	}
	for _, e := range op.dstExtents {
		w := io.NewOffsetWriter(f, int64(e.startBlock*p.blockSize))
		n := int64(e.numBlocks * p.blockSize)
		if _, err := io.CopyN(w, data, n); err != nil {
			return err
		}
	}
	// The data must match the extents' size exactly.
	if n, _ := io.Copy(io.Discard, data); n != 0 {
		return fmt.Errorf("%d bytes of data beyond the extents", n)
	}
	return nil
}
