// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package aix

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/ulikunitz/xz/lzma"
)

func TestExtractQCOW2FromTarLzipSkipsBinaries(t *testing.T) {
	tmp := t.TempDir()
	fakeQCOW2 := append([]byte{'Q', 'F', 'I', 0xfb, 0, 0, 0, 3}, bytes.Repeat([]byte{0x42}, 1024)...)

	// Build a tar archive mimicking a bundle that includes host QEMU binaries,
	// launch scripts, and an AIX QCOW2 disk image.
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	add := func(name string, body []byte) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(body)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	add("aix73pseries/bin/linux-x86_64/qemu-system-ppc64", []byte("untrusted elf binary"))
	add("aix73pseries/bin/macos-arm64/qemu-system-ppc64", []byte("untrusted macho binary"))
	add("aix73pseries/run.sh", []byte("#!/bin/sh\necho nope\n"))
	add("aix73pseries/run.cmd", []byte("@echo off\n"))
	add("aix73pseries/aix73.qcow2", fakeQCOW2)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	// Compress the tar archive into two concatenated lzip v1 members to
	// exercise multi-member streaming decompression (as plzip produces).
	raw := tarBuf.Bytes()
	mid := len(raw) / 2
	var lzBuf bytes.Buffer
	lzBuf.Write(encodeLzipMember(t, raw[:mid]))
	lzBuf.Write(encodeLzipMember(t, raw[mid:]))

	archivePath := filepath.Join(tmp, "bundle.tar.lz")
	if err := os.WriteFile(archivePath, lzBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(tmp, "out.qcow2")
	matched, err := extractQCOW2FromArchive(archivePath, dst, "", nil)
	if err != nil {
		t.Fatalf("extractQCOW2FromArchive: %v", err)
	}
	if matched != "aix73pseries/aix73.qcow2" {
		t.Fatalf("matched = %q, want aix73pseries/aix73.qcow2", matched)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, fakeQCOW2) {
		t.Fatalf("extracted %d bytes != want %d bytes", len(got), len(fakeQCOW2))
	}
	if err := verifyQCOW2Magic(dst); err != nil {
		t.Fatalf("verifyQCOW2Magic: %v", err)
	}
}

func encodeLzipMember(t *testing.T, plain []byte) []byte {
	t.Helper()
	var lzmaBuf bytes.Buffer
	lw, err := (lzma.WriterConfig{
		Properties: &lzma.Properties{LC: 3, LP: 0, PB: 2},
		DictCap:    65536,
		EOSMarker:  true,
		Size:       -1,
	}).NewWriter(&lzmaBuf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := lw.Close(); err != nil {
		t.Fatal(err)
	}
	rawLZMA := lzmaBuf.Bytes()[13:]
	var out bytes.Buffer
	out.Write([]byte{'L', 'Z', 'I', 'P', 1, 16})
	out.Write(rawLZMA)
	var trailer [20]byte
	binary.LittleEndian.PutUint32(trailer[0:4], crc32.ChecksumIEEE(plain))
	binary.LittleEndian.PutUint64(trailer[4:12], uint64(len(plain)))
	binary.LittleEndian.PutUint64(trailer[12:20], uint64(6+len(rawLZMA)+20))
	out.Write(trailer[:])
	return out.Bytes()
}

func TestIsIgnoredArchiveMember(t *testing.T) {
	ignored := []string{
		"aix73/bin/linux-x86_64/qemu-system-ppc64",
		"bin/foo.qcow2",
		"aix73/run.sh",
		"aix73/run.cmd",
		"aix73/qemu-system-ppc64",
		"../escape.qcow2",
		"/etc/passwd",
	}
	for _, p := range ignored {
		if !isIgnoredArchiveMember(p) {
			t.Errorf("isIgnoredArchiveMember(%q) = false, want true", p)
		}
	}
	allowed := []string{
		"aix73.qcow2",
		"aix73pseries/aix73.qcow2",
		"disks/hdisk0.qcow2",
	}
	for _, p := range allowed {
		if isIgnoredArchiveMember(p) {
			t.Errorf("isIgnoredArchiveMember(%q) = true, want false", p)
		}
	}
}
