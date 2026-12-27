// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package fuchsia

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

const (
	androidSparseMagic = 0xed26ff3a
	chunkTypeRaw       = 0xcac1
	chunkTypeFill      = 0xcac2
	chunkTypeDontCare  = 0xcac3
	chunkTypeCRC32     = 0xcac4
)

type sparseFileHeader struct {
	Magic       uint32
	MajorVer    uint16
	MinorVer    uint16
	FileHdrSz   uint16
	ChunkHdrSz  uint16
	BlkSz       uint32
	TotalBlks   uint32
	TotalChunks uint32
	ImageCRC    uint32
}

type sparseChunkHeader struct {
	ChunkType uint16
	Reserved  uint16
	ChunkBlks uint32
	TotalSz   uint32
}

// ExpandSparse expands an Android sparse disk image (such as Fuchsia's
// fxfs.sparse.blk) into a sparse raw file at dstPath, truncating to at least
// minSize bytes.
func ExpandSparse(srcPath, dstPath string, minSize int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	var fh sparseFileHeader
	if err := binary.Read(src, binary.LittleEndian, &fh); err != nil {
		return fmt.Errorf("reading sparse header: %w", err)
	}
	if fh.Magic != androidSparseMagic {
		return fmt.Errorf("invalid Android sparse magic %#x", fh.Magic)
	}
	if fh.FileHdrSz > 28 {
		if _, err := src.Seek(int64(fh.FileHdrSz-28), io.SeekCurrent); err != nil {
			return err
		}
	}

	dst, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	defer func() {
		if dst != nil {
			_ = dst.Close()
		}
	}()

	var outOff int64
	blkSz := int64(fh.BlkSz)
	for i := uint32(0); i < fh.TotalChunks; i++ {
		var ch sparseChunkHeader
		if err := binary.Read(src, binary.LittleEndian, &ch); err != nil {
			return fmt.Errorf("reading sparse chunk %d header: %w", i, err)
		}
		if fh.ChunkHdrSz > 12 {
			if _, err := src.Seek(int64(fh.ChunkHdrSz-12), io.SeekCurrent); err != nil {
				return err
			}
		}
		nBytes := int64(ch.ChunkBlks) * blkSz
		switch ch.ChunkType {
		case chunkTypeRaw:
			if _, err := io.CopyN(dst, src, nBytes); err != nil {
				return fmt.Errorf("copying raw chunk %d: %w", i, err)
			}
		case chunkTypeFill:
			var val [4]byte
			if _, err := io.ReadFull(src, val[:]); err != nil {
				return fmt.Errorf("reading fill chunk %d: %w", i, err)
			}
			pat := bytes.Repeat(val[:], int(blkSz/4))
			for b := uint32(0); b < ch.ChunkBlks; b++ {
				if _, err := dst.Write(pat); err != nil {
					return err
				}
			}
		case chunkTypeDontCare:
			if _, err := dst.Seek(nBytes, io.SeekCurrent); err != nil {
				return err
			}
		case chunkTypeCRC32:
			if _, err := src.Seek(4, io.SeekCurrent); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown Android sparse chunk type %#x", ch.ChunkType)
		}
		outOff += nBytes
	}

	finalSize := max(outOff, minSize)
	if err := dst.Truncate(finalSize); err != nil {
		return err
	}
	err = dst.Close()
	dst = nil
	return err
}
