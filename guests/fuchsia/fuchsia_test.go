// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package fuchsia

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestInjectAuthorizedKeys(t *testing.T) {
	// Build a minimal valid BOOTFS with one existing file ("bin/sh").
	existingName := []byte("bin/sh\x00")
	existingData := []byte("#!/bin/sh\n")
	var dir bytes.Buffer
	_ = binary.Write(&dir, binary.LittleEndian, uint32(len(existingName)))
	_ = binary.Write(&dir, binary.LittleEndian, uint32(len(existingData)))
	_ = binary.Write(&dir, binary.LittleEndian, uint32(bootfsPageSize))
	dir.Write(existingName)
	writeZeroPad(&dir, alignUp(len(existingName), 4)-len(existingName))

	var bfs bytes.Buffer
	_ = binary.Write(&bfs, binary.LittleEndian, uint32(bootfsMagic))
	_ = binary.Write(&bfs, binary.LittleEndian, uint32(dir.Len()))
	_ = binary.Write(&bfs, binary.LittleEndian, uint32(0))
	_ = binary.Write(&bfs, binary.LittleEndian, uint32(0))
	bfs.Write(dir.Bytes())
	writeZeroPad(&bfs, bootfsPageSize-bfs.Len())
	bfs.Write(existingData)
	writeZeroPad(&bfs, bootfsPageSize-len(existingData))

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	comp := enc.EncodeAll(bfs.Bytes(), nil)
	enc.Close()

	var items bytes.Buffer
	_ = binary.Write(&items, binary.LittleEndian, zbiHeader{
		Type:   zbiTypeStorageBootfs,
		Length: uint32(len(comp)),
		Extra:  uint32(bfs.Len()),
		Flags:  zbiFlagVersion | zbiFlagCompressed,
		Magic:  zbiItemMagic,
		CRC32:  zbiItemNoCRC32,
	})
	items.Write(comp)
	writeZeroPad(&items, alignUp(len(comp), 8)-len(comp))

	var zbi bytes.Buffer
	_ = binary.Write(&zbi, binary.LittleEndian, zbiHeader{
		Type:   zbiTypeContainer,
		Length: uint32(items.Len()),
		Flags:  zbiFlagVersion,
		Magic:  zbiItemMagic,
		CRC32:  zbiItemNoCRC32,
	})
	zbi.Write(items.Bytes())

	_, pub := CISSHKeyPair()
	patched, err := InjectAuthorizedKeys(zbi.Bytes(), []byte(pub))
	if err != nil {
		t.Fatalf("InjectAuthorizedKeys: %v", err)
	}

	// Verify the patched ZBI decompresses cleanly and contains both files.
	var ih zbiHeader
	if err := binary.Read(bytes.NewReader(patched[32:64]), binary.LittleEndian, &ih); err != nil {
		t.Fatal(err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	gotBFS, err := dec.DecodeAll(patched[64:64+ih.Length], nil)
	if err != nil {
		t.Fatalf("decompressing patched BOOTFS: %v", err)
	}
	if !bytes.Contains(gotBFS, []byte("data/ssh/authorized_keys\x00")) {
		t.Fatalf("patched BOOTFS missing data/ssh/authorized_keys entry")
	}
	if !bytes.Contains(gotBFS, []byte(pub)) {
		t.Fatalf("patched BOOTFS missing authorized key payload")
	}
	if !bytes.Contains(gotBFS, existingData) {
		t.Fatalf("patched BOOTFS lost existing file payload")
	}
}

func TestExpandSparse(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "in.sparse")
	dst := filepath.Join(dir, "out.raw")

	const blk = 4096
	rawBlock := bytes.Repeat([]byte("A"), blk)

	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, sparseFileHeader{
		Magic:       androidSparseMagic,
		MajorVer:    1,
		FileHdrSz:   28,
		ChunkHdrSz:  12,
		BlkSz:       blk,
		TotalBlks:   3,
		TotalChunks: 3,
	})
	// Chunk 0: RAW
	_ = binary.Write(&buf, binary.LittleEndian, sparseChunkHeader{ChunkType: chunkTypeRaw, ChunkBlks: 1, TotalSz: 12 + blk})
	buf.Write(rawBlock)
	// Chunk 1: DONT_CARE
	_ = binary.Write(&buf, binary.LittleEndian, sparseChunkHeader{ChunkType: chunkTypeDontCare, ChunkBlks: 1, TotalSz: 12})
	// Chunk 2: FILL 0x55
	_ = binary.Write(&buf, binary.LittleEndian, sparseChunkHeader{ChunkType: chunkTypeFill, ChunkBlks: 1, TotalSz: 16})
	buf.Write([]byte{0x55, 0x55, 0x55, 0x55})

	if err := os.WriteFile(src, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ExpandSparse(src, dst, 4*blk); err != nil {
		t.Fatalf("ExpandSparse: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4*blk {
		t.Fatalf("size = %d, want %d", len(got), 4*blk)
	}
	if !bytes.Equal(got[:blk], rawBlock) {
		t.Fatalf("block 0 mismatch")
	}
	if !bytes.Equal(got[blk:2*blk], make([]byte, blk)) {
		t.Fatalf("block 1 not zero")
	}
	if !bytes.Equal(got[2*blk:3*blk], bytes.Repeat([]byte{0x55}, blk)) {
		t.Fatalf("block 2 fill mismatch")
	}
}
