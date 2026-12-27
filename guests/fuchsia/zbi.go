// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package fuchsia

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/klauspost/compress/zstd"
)

const (
	zbiTypeContainer     = 0x544f4f42 // "BOOT"
	zbiTypeStorageBootfs = 0x42534642 // "BFSB"
	zbiItemMagic         = 0xb5781729
	zbiItemNoCRC32       = 0x4a87e8d6
	zbiFlagVersion       = 0x00010000
	zbiFlagCompressed    = 0x00000001

	bootfsMagic    = 0xa56d3ff9
	bootfsPageSize = 4096
)

type zbiHeader struct {
	Type      uint32
	Length    uint32
	Extra     uint32
	Flags     uint32
	Reserved0 uint32
	Reserved1 uint32
	Magic     uint32
	CRC32     uint32
}

type bootfsEntry struct {
	name    []byte
	dataLen uint32
	dataOff uint32
}

// InjectAuthorizedKeys parses a Fuchsia Zircon Boot Image (ZBI), decompresses
// its BOOTFS item (BFSB), inserts or replaces "data/ssh/authorized_keys" with
// authorizedKeys, re-compresses the BOOTFS item with zstd, and returns the
// updated ZBI bytes.
func InjectAuthorizedKeys(zbiBytes, authorizedKeys []byte) ([]byte, error) {
	if len(zbiBytes) < 32 {
		return nil, fmt.Errorf("zbi too short (%d bytes)", len(zbiBytes))
	}
	var cont zbiHeader
	if err := binary.Read(bytes.NewReader(zbiBytes[:32]), binary.LittleEndian, &cont); err != nil {
		return nil, err
	}
	if cont.Type != zbiTypeContainer || cont.Magic != zbiItemMagic {
		return nil, fmt.Errorf("invalid ZBI container header (type=%#x magic=%#x)", cont.Type, cont.Magic)
	}
	end := 32 + int(cont.Length)
	if end > len(zbiBytes) {
		return nil, fmt.Errorf("truncated ZBI container: header length %d exceeds file size %d", cont.Length, len(zbiBytes))
	}

	var itemsOut bytes.Buffer
	foundBootfs := false
	pos := 32
	for pos < end {
		if pos+32 > end {
			return nil, fmt.Errorf("truncated ZBI item header at offset %d", pos)
		}
		var ih zbiHeader
		if err := binary.Read(bytes.NewReader(zbiBytes[pos:pos+32]), binary.LittleEndian, &ih); err != nil {
			return nil, err
		}
		if ih.Magic != zbiItemMagic {
			return nil, fmt.Errorf("invalid ZBI item magic %#x at offset %d", ih.Magic, pos)
		}
		itemEnd := pos + 32 + int(ih.Length)
		if itemEnd > end {
			return nil, fmt.Errorf("truncated ZBI item payload at offset %d", pos)
		}
		payload := zbiBytes[pos+32 : itemEnd]
		pos = pos + 32 + alignUp(int(ih.Length), 8)

		if ih.Type == zbiTypeStorageBootfs && !foundBootfs {
			foundBootfs = true
			var rawBFS []byte
			if ih.Flags&zbiFlagCompressed != 0 {
				dec, err := zstd.NewReader(nil)
				if err != nil {
					return nil, fmt.Errorf("creating zstd decoder: %w", err)
				}
				rawBFS, err = dec.DecodeAll(payload, nil)
				dec.Close()
				if err != nil {
					return nil, fmt.Errorf("decompressing ZBI BOOTFS: %w", err)
				}
			} else {
				rawBFS = payload
			}

			patchedBFS, err := injectBootfsFile(rawBFS, "data/ssh/authorized_keys", authorizedKeys)
			if err != nil {
				return nil, fmt.Errorf("patching ZBI BOOTFS: %w", err)
			}

			enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
			if err != nil {
				return nil, fmt.Errorf("creating zstd encoder: %w", err)
			}
			comp := enc.EncodeAll(patchedBFS, nil)
			enc.Close()

			newIH := zbiHeader{
				Type:   ih.Type,
				Length: uint32(len(comp)),
				Extra:  uint32(len(patchedBFS)),
				Flags:  zbiFlagVersion | zbiFlagCompressed,
				Magic:  zbiItemMagic,
				CRC32:  zbiItemNoCRC32,
			}
			if err := binary.Write(&itemsOut, binary.LittleEndian, newIH); err != nil {
				return nil, err
			}
			itemsOut.Write(comp)
			writeZeroPad(&itemsOut, alignUp(len(comp), 8)-len(comp))
			continue
		}

		if err := binary.Write(&itemsOut, binary.LittleEndian, ih); err != nil {
			return nil, err
		}
		itemsOut.Write(payload)
		writeZeroPad(&itemsOut, alignUp(len(payload), 8)-len(payload))
	}

	if !foundBootfs {
		return nil, fmt.Errorf("no BFSB BOOTFS item found in ZBI")
	}

	var out bytes.Buffer
	newCont := zbiHeader{
		Type:   cont.Type,
		Length: uint32(itemsOut.Len()),
		Extra:  cont.Extra,
		Flags:  cont.Flags,
		Magic:  zbiItemMagic,
		CRC32:  zbiItemNoCRC32,
	}
	if err := binary.Write(&out, binary.LittleEndian, newCont); err != nil {
		return nil, err
	}
	out.Write(itemsOut.Bytes())
	return out.Bytes(), nil
}

func injectBootfsFile(bfs []byte, relPath string, data []byte) ([]byte, error) {
	if len(bfs) < 16 {
		return nil, fmt.Errorf("bootfs too short (%d bytes)", len(bfs))
	}
	magic := binary.LittleEndian.Uint32(bfs[0:4])
	dirSize := int(binary.LittleEndian.Uint32(bfs[4:8]))
	if magic != bootfsMagic {
		return nil, fmt.Errorf("invalid bootfs magic %#x", magic)
	}
	if 16+dirSize > len(bfs) {
		return nil, fmt.Errorf("bootfs directory size %d exceeds image size %d", dirSize, len(bfs))
	}

	target := []byte(relPath)
	var entries []bootfsEntry
	dp := 16
	for dp < 16+dirSize {
		if dp+12 > 16+dirSize {
			return nil, fmt.Errorf("truncated bootfs dirent at %d", dp)
		}
		nameLen := int(binary.LittleEndian.Uint32(bfs[dp : dp+4]))
		dataLen := binary.LittleEndian.Uint32(bfs[dp+4 : dp+8])
		dataOff := binary.LittleEndian.Uint32(bfs[dp+8 : dp+12])
		if dp+12+nameLen > 16+dirSize {
			return nil, fmt.Errorf("truncated bootfs dirent name at %d", dp)
		}
		rawName := bytes.TrimRight(bfs[dp+12:dp+12+nameLen], "\x00")
		dp += 12 + alignUp(nameLen, 4)
		if !bytes.Equal(rawName, target) {
			entries = append(entries, bootfsEntry{
				name:    append([]byte(nil), rawName...),
				dataLen: dataLen,
				dataOff: dataOff,
			})
		}
	}

	oldHeaderPages := alignUp(16+dirSize, bootfsPageSize)
	if oldHeaderPages > len(bfs) {
		return nil, fmt.Errorf("bootfs header pages %d exceed image size %d", oldHeaderPages, len(bfs))
	}

	newDirSize := 12 + alignUp(len(target)+1, 4)
	for _, e := range entries {
		newDirSize += 12 + alignUp(len(e.name)+1, 4)
	}
	newHeaderPages := alignUp(16+newDirSize, bootfsPageSize)
	shift := int64(newHeaderPages) - int64(oldHeaderPages)

	existingData := bfs[oldHeaderPages:]
	paddedExistingLen := alignUp(len(existingData), bootfsPageSize)
	newFileOff := uint32(newHeaderPages + paddedExistingLen)

	for i := range entries {
		entries[i].dataOff = uint32(int64(entries[i].dataOff) + shift)
	}
	entries = append(entries, bootfsEntry{
		name:    target,
		dataLen: uint32(len(data)),
		dataOff: newFileOff,
	})
	slices.SortFunc(entries, func(a, b bootfsEntry) int {
		return bytes.Compare(a.name, b.name)
	})

	var dirBuf bytes.Buffer
	for _, e := range entries {
		nameWithNul := append(append([]byte(nil), e.name...), 0)
		_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(len(nameWithNul)))
		_ = binary.Write(&dirBuf, binary.LittleEndian, e.dataLen)
		_ = binary.Write(&dirBuf, binary.LittleEndian, e.dataOff)
		dirBuf.Write(nameWithNul)
		writeZeroPad(&dirBuf, alignUp(len(nameWithNul), 4)-len(nameWithNul))
	}

	var out bytes.Buffer
	out.Grow(newHeaderPages + paddedExistingLen + alignUp(len(data), bootfsPageSize))
	_ = binary.Write(&out, binary.LittleEndian, uint32(bootfsMagic))
	_ = binary.Write(&out, binary.LittleEndian, uint32(dirBuf.Len()))
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))
	out.Write(dirBuf.Bytes())
	writeZeroPad(&out, newHeaderPages-out.Len())
	out.Write(existingData)
	writeZeroPad(&out, paddedExistingLen-len(existingData))
	out.Write(data)
	writeZeroPad(&out, alignUp(len(data), bootfsPageSize)-len(data))
	return out.Bytes(), nil
}

func alignUp(n, align int) int {
	return (n + align - 1) &^ (align - 1)
}

func writeZeroPad(buf *bytes.Buffer, n int) {
	if n <= 0 {
		return
	}
	var zeros [64]byte
	for n > 0 {
		k := min(n, len(zeros))
		buf.Write(zeros[:k])
		n -= k
	}
}
