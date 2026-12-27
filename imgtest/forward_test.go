// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"

	"github.com/tailscale/tb/guestbd"
)

func TestBridgeRFBVncAuthToNone(t *testing.T) {
	cliA, cliB := net.Pipe()
	defer cliA.Close()
	defer cliB.Close()
	srvA, srvB := net.Pipe()
	defer srvA.Close()
	defer srvB.Close()

	challenge := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	wantResp, err := encryptVncAuthChallenge(challenge, "admin")
	if err != nil {
		t.Fatal(err)
	}

	srvErr := make(chan error, 1)
	go func() {
		defer close(srvErr)
		if _, err := srvB.Write([]byte("RFB 003.889\n")); err != nil {
			srvErr <- err
			return
		}
		var ver [12]byte
		if _, err := io.ReadFull(srvB, ver[:]); err != nil {
			srvErr <- err
			return
		}
		if _, err := srvB.Write([]byte{3, 30, 2, 35}); err != nil {
			srvErr <- err
			return
		}
		var choice [1]byte
		if _, err := io.ReadFull(srvB, choice[:]); err != nil {
			srvErr <- err
			return
		}
		if choice[0] != 2 {
			t.Errorf("server received choice %d, want 2", choice[0])
		}
		if _, err := srvB.Write(challenge[:]); err != nil {
			srvErr <- err
			return
		}
		var gotResp [16]byte
		if _, err := io.ReadFull(srvB, gotResp[:]); err != nil {
			srvErr <- err
			return
		}
		if gotResp != wantResp {
			t.Errorf("VncAuth response mismatch")
		}
		var ok [4]byte
		binary.BigEndian.PutUint32(ok[:], 0)
		_, err := srvB.Write(ok[:])
		srvErr <- err
	}()

	bridgeErr := make(chan error, 1)
	go func() {
		bridgeErr <- bridgeRFBVncAuthToNone(cliA, srvA, "admin")
	}()

	var cliVer [12]byte
	if _, err := io.ReadFull(cliB, cliVer[:]); err != nil {
		t.Fatal(err)
	}
	if string(cliVer[:]) != "RFB 003.008\n" {
		t.Fatalf("client got version %q", cliVer)
	}
	if _, err := cliB.Write([]byte("RFB 003.008\n")); err != nil {
		t.Fatal(err)
	}
	var secOffer [2]byte
	if _, err := io.ReadFull(cliB, secOffer[:]); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(secOffer[:], []byte{1, 1}) {
		t.Fatalf("client got security offer %v, want [1 1]", secOffer)
	}
	if _, err := cliB.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	var res [4]byte
	if _, err := io.ReadFull(cliB, res[:]); err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint32(res[:]) != 0 {
		t.Fatalf("client got non-zero security result %v", res)
	}

	if err := <-bridgeErr; err != nil {
		t.Fatalf("bridgeRFBVncAuthToNone: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}

func TestDiskReadCounter(t *testing.T) {
	data := bytes.Repeat([]byte("a"), 16<<10)
	var counter diskReadCounter
	src := counter.Wrap(func() (guestbd.BaseImage, error) {
		return guestbd.NewBaseImage(bytes.NewReader(data), int64(len(data))), nil
	})
	base, err := src()
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()

	buf := make([]byte, 4096)
	if _, err := base.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := base.ReadAt(buf, 4096); err != nil {
		t.Fatal(err)
	}
	if got := counter.Reads.Load(); got != 2 {
		t.Fatalf("Reads = %d, want 2", got)
	}
	if got := counter.Bytes.Load(); got != 8192 {
		t.Fatalf("Bytes = %d, want 8192", got)
	}
}
