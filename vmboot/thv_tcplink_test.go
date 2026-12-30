// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func TestTCPFrameLinkRoundTrip(t *testing.T) {
	link, err := newTCPFrameLink()
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()

	// Writes before a client connects must drop cleanly without error.
	if err := link.WriteFrame([]byte("dropped-early")); err != nil {
		t.Fatalf("WriteFrame before connect: %v", err)
	}

	cli, err := net.DialTimeout("tcp", link.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", link.Addr(), err)
	}
	defer cli.Close()

	// Client -> ReadFrame (4-byte big-endian length prefix).
	wantIn := []byte{0x02, 0x76, 0x7a, 0x00, 0x00, 0x02, 0xde, 0xad, 0xbe, 0xef}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(wantIn)))
	if _, err := cli.Write(append(hdr[:], wantIn...)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	buf := make([]byte, 2048)
	n, err := link.ReadFrame(buf)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if !bytes.Equal(buf[:n], wantIn) {
		t.Fatalf("ReadFrame = %x, want %x", buf[:n], wantIn)
	}

	// WriteFrame -> client.
	wantOut := []byte("hello-whpx-ethernet-frame")
	if err := link.WriteFrame(wantOut); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
	var gotHdr [4]byte
	if _, err := io.ReadFull(cli, gotHdr[:]); err != nil {
		t.Fatalf("client read header: %v", err)
	}
	gotLen := binary.BigEndian.Uint32(gotHdr[:])
	if int(gotLen) != len(wantOut) {
		t.Fatalf("client frame len = %d, want %d", gotLen, len(wantOut))
	}
	gotBody := make([]byte, gotLen)
	if _, err := io.ReadFull(cli, gotBody); err != nil {
		t.Fatalf("client read body: %v", err)
	}
	if !bytes.Equal(gotBody, wantOut) {
		t.Fatalf("client frame = %q, want %q", gotBody, wantOut)
	}

	// Close must unblock a pending ReadFrame promptly.
	readErr := make(chan error, 1)
	go func() {
		_, err := link.ReadFrame(buf)
		readErr <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = link.Close()
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("ReadFrame after Close returned nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadFrame did not unblock after Close")
	}
}
