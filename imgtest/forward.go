// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"context"
	"crypto/des"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tailscale/tb/guestbd"
)

func serveTCPForward(ln net.Listener, dial func(context.Context) (net.Conn, error)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(src net.Conn) {
			defer src.Close()
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			dst, err := dial(dctx)
			cancel()
			if err != nil {
				return
			}
			defer dst.Close()
			proxyBidirectional(src, dst)
		}(c)
	}
}

func proxyBidirectional(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	<-done
}

// startVNCForward listens on vncSpec (either "unix:<path>" or a TCP address
// such as "127.0.0.1:5900") and proxies each accepted connection to dial.
// If guestPassword is non-empty, each proxied RFB connection completes
// VncAuth (RFB security type 2) with the guest server and presents
// SecurityTypeNone (1) to the local client, matching QEMU's unauthenticated
// VNC socket behavior for noVNC and standard VNC viewers.
func startVNCForward(vncSpec, guestPassword string, dial func(context.Context) (net.Conn, error)) (cleanup func(), err error) {
	var ln net.Listener
	var removeSock string
	if sockPath, ok := strings.CutPrefix(vncSpec, "unix:"); ok {
		_ = os.Remove(sockPath)
		ln, err = net.Listen("unix", sockPath)
		if err != nil {
			return nil, fmt.Errorf("listening VNC Unix socket %s: %w", sockPath, err)
		}
		removeSock = sockPath
	} else {
		ln, err = net.Listen("tcp", vncSpec)
		if err != nil {
			return nil, fmt.Errorf("listening VNC TCP %s: %w", vncSpec, err)
		}
	}

	if guestPassword == "" {
		go serveTCPForward(ln, dial)
	} else {
		go serveVNCAuthStrip(ln, guestPassword, dial)
	}

	return func() {
		_ = ln.Close()
		if removeSock != "" {
			_ = os.Remove(removeSock)
		}
	}, nil
}

func serveVNCAuthStrip(ln net.Listener, password string, dial func(context.Context) (net.Conn, error)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(client net.Conn) {
			defer client.Close()
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			server, err := dial(dctx)
			cancel()
			if err != nil {
				return
			}
			defer server.Close()
			if err := bridgeRFBVncAuthToNone(client, server, password); err != nil {
				return
			}
			proxyBidirectional(client, server)
		}(c)
	}
}

// bridgeRFBVncAuthToNone completes the RFB 3.8 handshake against server using
// VncAuth (type 2) with password (or None if offered) while completing an
// RFB 3.8 SecurityTypeNone (type 1) handshake with client.
func bridgeRFBVncAuthToNone(client, server net.Conn, password string) error {
	deadline := time.Now().Add(10 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	defer func() {
		_ = client.SetDeadline(time.Time{})
		_ = server.SetDeadline(time.Time{})
	}()

	// Step 1: Authenticate with the guest VNC server using RFB 3.8.
	var srvVer [12]byte
	if _, err := io.ReadFull(server, srvVer[:]); err != nil {
		return fmt.Errorf("reading server RFB version: %w", err)
	}
	if _, err := server.Write([]byte("RFB 003.008\n")); err != nil {
		return fmt.Errorf("writing client RFB version to server: %w", err)
	}
	var nTypes [1]byte
	if _, err := io.ReadFull(server, nTypes[:]); err != nil {
		return fmt.Errorf("reading server security type count: %w", err)
	}
	if nTypes[0] == 0 {
		return fmt.Errorf("server rejected RFB connection")
	}
	types := make([]byte, nTypes[0])
	if _, err := io.ReadFull(server, types); err != nil {
		return fmt.Errorf("reading server security types: %w", err)
	}

	const (
		rfbSecNone    = 1
		rfbSecVncAuth = 2
	)
	switch {
	case slices.Contains(types, rfbSecNone):
		if _, err := server.Write([]byte{rfbSecNone}); err != nil {
			return fmt.Errorf("selecting RFB None: %w", err)
		}
	case slices.Contains(types, rfbSecVncAuth):
		if _, err := server.Write([]byte{rfbSecVncAuth}); err != nil {
			return fmt.Errorf("selecting RFB VncAuth: %w", err)
		}
		var challenge [16]byte
		if _, err := io.ReadFull(server, challenge[:]); err != nil {
			return fmt.Errorf("reading VncAuth challenge: %w", err)
		}
		resp, err := encryptVncAuthChallenge(challenge, password)
		if err != nil {
			return err
		}
		if _, err := server.Write(resp[:]); err != nil {
			return fmt.Errorf("writing VncAuth response: %w", err)
		}
	default:
		return fmt.Errorf("server offered unsupported RFB security types %v", types)
	}

	var secResult [4]byte
	if _, err := io.ReadFull(server, secResult[:]); err != nil {
		return fmt.Errorf("reading server security result: %w", err)
	}
	if code := binary.BigEndian.Uint32(secResult[:]); code != 0 {
		return fmt.Errorf("server VncAuth failed with status %d", code)
	}

	// Step 2: Complete an unauthenticated RFB 3.8 handshake with the client.
	if _, err := client.Write([]byte("RFB 003.008\n")); err != nil {
		return fmt.Errorf("writing RFB version to client: %w", err)
	}
	var cliVer [12]byte
	if _, err := io.ReadFull(client, cliVer[:]); err != nil {
		return fmt.Errorf("reading client RFB version: %w", err)
	}
	if _, err := client.Write([]byte{1, rfbSecNone}); err != nil {
		return fmt.Errorf("writing security types to client: %w", err)
	}
	var cliChoice [1]byte
	if _, err := io.ReadFull(client, cliChoice[:]); err != nil {
		return fmt.Errorf("reading client security choice: %w", err)
	}
	if cliChoice[0] != rfbSecNone {
		return fmt.Errorf("client chose unexpected RFB security type %d", cliChoice[0])
	}
	if _, err := client.Write([]byte{0, 0, 0, 0}); err != nil {
		return fmt.Errorf("writing security OK to client: %w", err)
	}
	return nil
}

// encryptVncAuthChallenge encrypts a 16-byte RFB VncAuth challenge using DES
// ECB with each key byte bit-reversed as specified by RFC 6143.
func encryptVncAuthChallenge(challenge [16]byte, password string) ([16]byte, error) {
	var key [8]byte
	for i := 0; i < 8 && i < len(password); i++ {
		key[i] = bits.Reverse8(password[i])
	}
	blk, err := des.NewCipher(key[:])
	if err != nil {
		return [16]byte{}, fmt.Errorf("creating DES cipher: %w", err)
	}
	var out [16]byte
	blk.Encrypt(out[:8], challenge[:8])
	blk.Encrypt(out[8:], challenge[8:])
	return out, nil
}

// diskReadCounter wraps a guestbd.BaseImageSource to track cumulative guest
// disk reads and bytes read over NBD during boot.
type diskReadCounter struct {
	Reads atomic.Int64
	Bytes atomic.Int64
}

func (c *diskReadCounter) Wrap(src guestbd.BaseImageSource) guestbd.BaseImageSource {
	return func() (guestbd.BaseImage, error) {
		base, err := src()
		if err != nil {
			return nil, err
		}
		return &countingBaseImage{BaseImage: base, counter: c}, nil
	}
}

type countingBaseImage struct {
	guestbd.BaseImage
	counter *diskReadCounter
}

func (c *countingBaseImage) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.BaseImage.ReadAt(p, off)
	if n > 0 {
		c.counter.Reads.Add(1)
		c.counter.Bytes.Add(int64(n))
	}
	return n, err
}
