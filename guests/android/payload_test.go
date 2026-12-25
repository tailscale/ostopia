// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ulikunitz/xz"
	"google.golang.org/protobuf/encoding/protowire"
)

const testBlockSize = 4096

// testOp is an install operation for makePayload.
type testOp struct {
	typ     uint64
	data    []byte // the operation's data, as stored in the payload
	extents []extent
}

// makePayload returns a version 2 payload with one partition named name of
// size bytes, written by ops, whose manifest records hash.
func makePayload(t *testing.T, name string, size uint64, hash []byte, ops []testOp) []byte {
	t.Helper()
	var blob []byte
	var pu []byte
	pu = protowire.AppendTag(pu, 1, protowire.BytesType)
	pu = protowire.AppendString(pu, name)
	var info []byte
	info = protowire.AppendTag(info, 1, protowire.VarintType)
	info = protowire.AppendVarint(info, size)
	info = protowire.AppendTag(info, 2, protowire.BytesType)
	info = protowire.AppendBytes(info, hash)
	pu = protowire.AppendTag(pu, 7, protowire.BytesType)
	pu = protowire.AppendBytes(pu, info)
	for _, op := range ops {
		var o []byte
		o = protowire.AppendTag(o, 1, protowire.VarintType)
		o = protowire.AppendVarint(o, op.typ)
		if len(op.data) > 0 {
			o = protowire.AppendTag(o, 2, protowire.VarintType)
			o = protowire.AppendVarint(o, uint64(len(blob)))
			o = protowire.AppendTag(o, 3, protowire.VarintType)
			o = protowire.AppendVarint(o, uint64(len(op.data)))
			blob = append(blob, op.data...)
		}
		for _, e := range op.extents {
			var eb []byte
			eb = protowire.AppendTag(eb, 1, protowire.VarintType)
			eb = protowire.AppendVarint(eb, e.startBlock)
			eb = protowire.AppendTag(eb, 2, protowire.VarintType)
			eb = protowire.AppendVarint(eb, e.numBlocks)
			o = protowire.AppendTag(o, 6, protowire.BytesType)
			o = protowire.AppendBytes(o, eb)
		}
		pu = protowire.AppendTag(pu, 8, protowire.BytesType)
		pu = protowire.AppendBytes(pu, o)
	}
	var manifest []byte
	manifest = protowire.AppendTag(manifest, 3, protowire.VarintType)
	manifest = protowire.AppendVarint(manifest, testBlockSize)
	manifest = protowire.AppendTag(manifest, 13, protowire.BytesType)
	manifest = protowire.AppendBytes(manifest, pu)

	sig := []byte("fake signature")
	b := []byte("CrAU")
	b = binary.BigEndian.AppendUint64(b, 2)
	b = binary.BigEndian.AppendUint64(b, uint64(len(manifest)))
	b = binary.BigEndian.AppendUint32(b, uint32(len(sig)))
	b = append(b, manifest...)
	b = append(b, sig...)
	return append(b, blob...)
}

func xzBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(b)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtract(t *testing.T) {
	blocks := func(c byte, n int) []byte { return bytes.Repeat([]byte{c}, n*testBlockSize) }
	// Blocks: 0 = 'a' (REPLACE), 1-2 zero, 3 = 'b' and 5 = 'c' (one
	// REPLACE_XZ, two extents), 4 zero (ZERO op), 6-7 zero (untouched).
	want := make([]byte, 8*testBlockSize)
	copy(want, blocks('a', 1))
	copy(want[3*testBlockSize:], blocks('b', 1))
	copy(want[5*testBlockSize:], blocks('c', 1))
	sum := sha256.Sum256(want)
	ops := []testOp{
		{typ: opReplace, data: blocks('a', 1), extents: []extent{{0, 1}}},
		{typ: opReplaceXZ, data: xzBytes(t, append(blocks('b', 1), blocks('c', 1)...)), extents: []extent{{3, 1}, {5, 1}}},
		{typ: opZero, extents: []extent{{4, 1}}},
	}

	dir := t.TempDir()
	extract := func(hash []byte) ([]byte, error) {
		p, err := parsePayload(bytes.NewReader(makePayload(t, "system", uint64(len(want)), hash, ops)))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, "system.img")
		if err := p.extract("system", dst); err != nil {
			return nil, err
		}
		return os.ReadFile(dst)
	}

	got, err := extract(sum[:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("extracted image differs")
	}

	bad := sha256.Sum256(nil)
	if _, err := extract(bad[:]); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("extract with wrong hash: err = %v; want hash mismatch", err)
	}
}

func TestExtractUnknownPartition(t *testing.T) {
	p, err := parsePayload(bytes.NewReader(makePayload(t, "system", testBlockSize, nil, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.extract("vendor", filepath.Join(t.TempDir(), "x")); err == nil {
		t.Fatal("extracting a missing partition succeeded")
	}
}

func TestParsePayloadBadMagic(t *testing.T) {
	if _, err := parsePayload(bytes.NewReader(make([]byte, 64))); err == nil {
		t.Fatal("parsePayload of zeros succeeded")
	}
}

func TestSetProps(t *testing.T) {
	old := "# comment\nro.secure=1\nro.foo=bar\n"
	got := string(setProps([]byte(old), []string{"ro.secure=0", "ro.new=1"}))
	want := "# comment\nro.secure=0\nro.foo=bar\nro.new=1\n"
	if got != want {
		t.Errorf("setProps = %q; want %q", got, want)
	}
}
