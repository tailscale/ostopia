// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package haiku

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/tailscale/ostopia/qemubuild"
)

func TestParsePPM(t *testing.T) {
	raw := []byte("P6\n# QEMU screendump\n2 1\n255\n\x33\x66\x98\xff\x00\x80")
	img, err := qemubuild.ParsePPM(raw)
	if err != nil {
		t.Fatalf("ParsePPM: %v", err)
	}
	if img.W != 2 || img.H != 1 {
		t.Fatalf("size = %dx%d; want 2x1", img.W, img.H)
	}
	if got, want := img.At(0, 0), haikuBlue; got != want {
		t.Errorf("At(0,0) = %v; want %v", got, want)
	}
	if got, want := img.At(1, 0), (qemubuild.RGB{R: 255, G: 0, B: 128}); got != want {
		t.Errorf("At(1,0) = %v; want %v", got, want)
	}
	if _, err := qemubuild.ParsePPM([]byte("P3\n1 1\n255\n0 0 0")); err == nil {
		t.Error("expected error for P3 magic")
	}
	if _, err := qemubuild.ParsePPM([]byte("P6\n2 2\n255\n\x00\x00\x00")); err == nil {
		t.Error("expected error for truncated pixel data")
	}
}

func TestParseDiskSize(t *testing.T) {
	got, err := parseDiskSize("20G")
	if err != nil || got != 20<<30 {
		t.Fatalf("parseDiskSize(20G) = %d, %v; want %d, nil", got, err, int64(20<<30))
	}
	got, err = parseDiskSize("512M")
	if err != nil || got != 512<<20 {
		t.Fatalf("parseDiskSize(512M) = %d, %v; want %d, nil", got, err, int64(512<<20))
	}
	if _, err := parseDiskSize("0G"); err == nil {
		t.Error("expected error for 0G")
	}
}

func TestWriteHaikuGPT(t *testing.T) {
	const diskBytes = 256 << 20
	diskPath := filepath.Join(t.TempDir(), "disk.raw")
	f, err := os.Create(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(diskBytes); err != nil {
		t.Fatal(err)
	}
	if err := writeHaikuGPT(f, diskBytes); err != nil {
		t.Fatalf("writeHaikuGPT: %v", err)
	}

	var mbr [512]byte
	if _, err := f.ReadAt(mbr[:], 0); err != nil {
		t.Fatal(err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xaa || mbr[446+4] != 0xee {
		t.Fatalf("invalid protective MBR: type=%#x sig=%#x%02x", mbr[446+4], mbr[510], mbr[511])
	}

	var hdr [512]byte
	if _, err := f.ReadAt(hdr[:], 512); err != nil {
		t.Fatal(err)
	}
	if string(hdr[0:8]) != "EFI PART" {
		t.Fatalf("GPT magic = %q; want EFI PART", hdr[0:8])
	}
	savedCRC := binary.LittleEndian.Uint32(hdr[16:20])
	hdrCopy := hdr
	binary.LittleEndian.PutUint32(hdrCopy[16:20], 0)
	if got := crc32.ChecksumIEEE(hdrCopy[:92]); got != savedCRC {
		t.Fatalf("GPT header CRC = %#x; want %#x", got, savedCRC)
	}

	var entries [2 * 128]byte
	if _, err := f.ReadAt(entries[:], 1024); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(entries[0:16], gptGUIDESP[:]) {
		t.Errorf("partition 0 GUID = %x; want ESP %x", entries[0:16], gptGUIDESP)
	}
	if !bytes.Equal(entries[128:128+16], gptGUIDHaikuBFS[:]) {
		t.Errorf("partition 1 GUID = %x; want Haiku BFS %x", entries[128:128+16], gptGUIDHaikuBFS)
	}
}

func TestPatchVirtioPCI32BitMMIO(t *testing.T) {
	fake := append([]byte{0x90, 0x90}, virtioPCISetupQueueOrig...)
	fake = append(fake, 0xc3)
	patched, err := patchVirtioPCI32BitMMIO(fake)
	if err != nil {
		t.Fatalf("patchVirtioPCI32BitMMIO: %v", err)
	}
	if len(patched) != len(fake) {
		t.Fatalf("len(patched) = %d; want %d", len(patched), len(fake))
	}
	if !bytes.Contains(patched, virtioPCISetupQueueRepl) {
		t.Fatal("patched output missing replacement sequence")
	}
	if _, err := patchVirtioPCI32BitMMIO(patched); err == nil {
		t.Fatal("expected error when original sequence is absent")
	}
}

func TestBuildNitroPCIAddon(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("requires linux/amd64 gcc")
	}
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not found")
	}
	addon, err := buildNitroPCIAddon(t.TempDir())
	if err != nil {
		t.Fatalf("buildNitroPCIAddon: %v", err)
	}
	ef, err := elf.NewFile(bytes.NewReader(addon))
	if err != nil {
		t.Fatalf("elf.NewFile: %v", err)
	}
	defer ef.Close()

	var loadSegs int
	for _, p := range ef.Progs {
		if p.Type == elf.PT_LOAD {
			loadSegs++
		}
	}
	if loadSegs != 2 {
		t.Fatalf("PT_LOAD segments = %d; want 2", loadSegs)
	}
}
