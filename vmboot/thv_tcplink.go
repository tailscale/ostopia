// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

// maxTCPFrameLen bounds the Ethernet frame payload accepted over the thv TCP
// stream link to avoid unbounded allocations on a corrupt length prefix.
const maxTCPFrameLen = 65536

// tcpFrameLink implements guestnet.FrameLink over a loopback TCP stream where
// thv.exe dials in as a client (--net tap=tcp:127.0.0.1:<port>) and exchanges
// raw Ethernet frames prefixed by a 4-byte big-endian length header.
type tcpFrameLink struct {
	ln     net.Listener
	addr   string
	connCh chan net.Conn
	done   chan struct{}

	closeOnce sync.Once

	writeMu sync.Mutex
	curConn net.Conn

	readMu   sync.Mutex
	readConn net.Conn
}

func newTCPFrameLink() (*tcpFrameLink, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listening TCP frame link: %w", err)
	}
	l := &tcpFrameLink{
		ln:     ln,
		addr:   ln.Addr().String(),
		connCh: make(chan net.Conn, 1),
		done:   make(chan struct{}),
	}
	go l.acceptLoop()
	return l, nil
}

// Addr returns the "127.0.0.1:<port>" TCP address that thv should dial.
func (l *tcpFrameLink) Addr() string { return l.addr }

func (l *tcpFrameLink) acceptLoop() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return
		}
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		l.writeMu.Lock()
		old := l.curConn
		l.curConn = c
		l.writeMu.Unlock()
		if old != nil {
			_ = old.Close()
		}
		select {
		case l.connCh <- c:
		default:
			// Drain any unconsumed stale connection before queuing the new one.
			select {
			case stale := <-l.connCh:
				_ = stale.Close()
			default:
			}
			select {
			case l.connCh <- c:
			case <-l.done:
				_ = c.Close()
				return
			}
		}
	}
}

// ReadFrame implements guestnet.FrameLink.
func (l *tcpFrameLink) ReadFrame(buf []byte) (int, error) {
	l.readMu.Lock()
	defer l.readMu.Unlock()

	var hdr [4]byte
	for {
		if l.readConn == nil {
			select {
			case c := <-l.connCh:
				l.readConn = c
			case <-l.done:
				return 0, io.EOF
			}
		}
		if _, err := io.ReadFull(l.readConn, hdr[:]); err != nil {
			_ = l.readConn.Close()
			l.clearConn(l.readConn)
			l.readConn = nil
			select {
			case <-l.done:
				return 0, io.EOF
			default:
				continue
			}
		}
		n := int(binary.BigEndian.Uint32(hdr[:]))
		if n == 0 {
			continue
		}
		if n > maxTCPFrameLen || n > len(buf) {
			// Discard an oversized frame without desynchronizing the stream.
			if n <= maxTCPFrameLen {
				if _, err := io.CopyN(io.Discard, l.readConn, int64(n)); err != nil {
					_ = l.readConn.Close()
					l.clearConn(l.readConn)
					l.readConn = nil
				}
				continue
			}
			_ = l.readConn.Close()
			l.clearConn(l.readConn)
			l.readConn = nil
			continue
		}
		if _, err := io.ReadFull(l.readConn, buf[:n]); err != nil {
			_ = l.readConn.Close()
			l.clearConn(l.readConn)
			l.readConn = nil
			select {
			case <-l.done:
				return 0, io.EOF
			default:
				continue
			}
		}
		return n, nil
	}
}

// WriteFrame implements guestnet.FrameLink.
func (l *tcpFrameLink) WriteFrame(frame []byte) error {
	if len(frame) == 0 || len(frame) > maxTCPFrameLen {
		return nil
	}
	l.writeMu.Lock()
	c := l.curConn
	if c == nil {
		l.writeMu.Unlock()
		return nil
	}
	pkt := make([]byte, 4+len(frame))
	binary.BigEndian.PutUint32(pkt[:4], uint32(len(frame)))
	copy(pkt[4:], frame)
	_, err := c.Write(pkt)
	l.writeMu.Unlock()
	if err != nil {
		select {
		case <-l.done:
			return errors.New("tcp frame link closed")
		default:
			// Drop frames cleanly if the peer disconnected during teardown.
			return nil
		}
	}
	return nil
}

func (l *tcpFrameLink) clearConn(c net.Conn) {
	l.writeMu.Lock()
	if l.curConn == c {
		l.curConn = nil
	}
	l.writeMu.Unlock()
}

// Close implements guestnet.FrameLink.
func (l *tcpFrameLink) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
		_ = l.ln.Close()
		l.writeMu.Lock()
		c := l.curConn
		l.curConn = nil
		l.writeMu.Unlock()
		if c != nil {
			_ = c.Close()
		}
	})
	return nil
}
