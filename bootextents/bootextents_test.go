// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package bootextents

import (
	"bytes"
	"crypto/rand"
	"io"
	"reflect"
	"testing"
)

func TestRecorder(t *testing.T) {
	r := NewRecorder()
	r.Read(0, 100)                 // page 0
	r.Read(PageSize, PageSize)     // page 1, which extends page 0's extent
	r.Read(9*PageSize+1, PageSize) // pages 9 and 10
	r.Read(2*PageSize, 1)          // page 2, after a gap in time, so a new extent
	r.Read(0, 3*PageSize)          // all seen
	got := r.Extents()
	want := []Extent{
		{0, 2 * PageSize},
		{9 * PageSize, 2 * PageSize},
		{2 * PageSize, PageSize},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("extents = %v; want %v", got, want)
	}
}

func TestWriteRead(t *testing.T) {
	disk := make([]byte, 10*PageSize+100)
	rand.Read(disk)
	extents := []Extent{
		{4 * PageSize, 2 * PageSize},
		{0, PageSize},
		{10 * PageSize, PageSize}, // clipped to 100 bytes
		{20 * PageSize, PageSize}, // past the end; dropped
	}
	var buf bytes.Buffer
	m := Meta{OS: "plan9", Image: "2026-12-01T183510Z-c39e3676b3", DiskSize: int64(len(disk))}
	if err := Write(&buf, m, extents, bytes.NewReader(disk)); err != nil {
		t.Fatal(err)
	}

	r, err := NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Meta.OS != "plan9" || r.Meta.Image != m.Image || r.Meta.PageSize != PageSize || r.Meta.Created.IsZero() {
		t.Errorf("meta = %+v", r.Meta)
	}
	wantExtents := []Extent{{4 * PageSize, 2 * PageSize}, {0, PageSize}, {10 * PageSize, 100}}
	if !reflect.DeepEqual(r.Extents, wantExtents) {
		t.Errorf("extents = %v; want %v", r.Extents, wantExtents)
	}
	if r.Meta.Bytes != 3*PageSize+100 {
		t.Errorf("bytes = %d", r.Meta.Bytes)
	}
	for i := 0; ; i++ {
		e, data, err := r.Next()
		if err == io.EOF {
			if i != len(wantExtents) {
				t.Errorf("got %d data entries; want %d", i, len(wantExtents))
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(data)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, disk[e.Off:e.Off+e.Len]) {
			t.Errorf("extent %v contents differ", e)
		}
	}
}
