// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func TestDecompressLZ4Legacy(t *testing.T) {
	// Encode "ABCDABCDABCDABCD" as 4 literals "ABCD" + match offset=4 len=12.
	// Token: litLen=4 (0x40), matchLen-4=8 (0x08) -> 0x48.
	blk := []byte{0x48, 'A', 'B', 'C', 'D', 0x04, 0x00}
	var frame bytes.Buffer
	frame.Write([]byte{0x02, 0x21, 0x4c, 0x18})
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(blk)))
	frame.Write(sz[:])
	frame.Write(blk)

	got, err := decompressLZ4Legacy(frame.Bytes())
	if err != nil {
		t.Fatalf("decompressLZ4Legacy: %v", err)
	}
	want := []byte("ABCDABCDABCDABCD")
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCPIONewcRoundTrip(t *testing.T) {
	archive := makeCPIONewc([]cpioEntry{
		{Path: "first_stage_ramdisk/system/etc/fstab.cf.ext4.cts", Mode: 0o100644, Data: []byte("system /system erofs ro\n")},
		{Path: "prop.default", Mode: 0o100644, Data: []byte("ro.zygote=zygote64\n")},
	})
	got, err := readCPIONewcFile(archive, "prop.default")
	if err != nil {
		t.Fatalf("readCPIONewcFile: %v", err)
	}
	if string(got) != "ro.zygote=zygote64\n" {
		t.Fatalf("got %q", got)
	}
}

func TestBootconfigTrailer(t *testing.T) {
	tr := buildBootconfigTrailer("androidboot.hardware=cutf_cvm\n")
	if !bytes.HasSuffix(tr, []byte("#BOOTCONFIG\n")) {
		t.Fatalf("missing #BOOTCONFIG trailer")
	}
	n := len(tr)
	sz := binary.LittleEndian.Uint32(tr[n-20 : n-16])
	csum := binary.LittleEndian.Uint32(tr[n-16 : n-12])
	if int(sz) != n-20 {
		t.Fatalf("bootconfig size=%d, want %d", sz, n-20)
	}
	var want uint32
	for _, b := range tr[:n-20] {
		want += uint32(b)
	}
	if csum != want {
		t.Fatalf("bootconfig checksum=%#x, want %#x", csum, want)
	}
}

func TestWriteGPT(t *testing.T) {
	p := filepath.Join(t.TempDir(), "disk.raw")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := writeGPT(f, 16, []gptPartSpec{
		{Name: "super", StartMiB: 1, SizeMiB: 8},
		{Name: "userdata", StartMiB: 9, SizeMiB: 4},
	}); err != nil {
		t.Fatalf("writeGPT: %v", err)
	}
	var hdr [512]byte
	if _, err := f.ReadAt(hdr[:], 512); err != nil {
		t.Fatal(err)
	}
	if string(hdr[:8]) != "EFI PART" {
		t.Fatalf("primary GPT signature = %q", hdr[:8])
	}
	gotCRC := binary.LittleEndian.Uint32(hdr[16:20])
	hdr[16], hdr[17], hdr[18], hdr[19] = 0, 0, 0, 0
	if wantCRC := crc32.ChecksumIEEE(hdr[:92]); gotCRC != wantCRC {
		t.Fatalf("primary GPT CRC = %#x, want %#x", gotCRC, wantCRC)
	}
}

func TestWriteSuperLP(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "system_a.img")
	p2 := filepath.Join(dir, "vendor_a.img")
	if err := os.WriteFile(p1, bytes.Repeat([]byte("S"), 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, bytes.Repeat([]byte("V"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	parts := []lpPartSpec{{Name: "system_a", Path: p1}, {Name: "vendor_a", Path: p2}}
	wantMiB, err := computeSuperLPMiB(parts)
	if err != nil {
		t.Fatal(err)
	}
	df, err := os.Create(filepath.Join(dir, "disk.raw"))
	if err != nil {
		t.Fatal(err)
	}
	defer df.Close()
	gotMiB, err := writeSuperLP(df, 1024*1024, parts)
	if err != nil {
		t.Fatalf("writeSuperLP: %v", err)
	}
	if gotMiB != wantMiB {
		t.Fatalf("gotMiB=%d, want %d", gotMiB, wantMiB)
	}
	var geom [8]byte
	if _, err := df.ReadAt(geom[:], 1024*1024+4096); err != nil {
		t.Fatal(err)
	}
	if binary.LittleEndian.Uint32(geom[0:4]) != 0x616C4467 {
		t.Fatalf("bad LP geometry magic %x", geom[:4])
	}
}
