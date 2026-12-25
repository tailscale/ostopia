// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package qemubuild

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SerialConsole automates interactive prompts over a QEMU serial Unix socket
// or io.ReadWriteCloser (used by OpenBSD, NixOS, Void, OpenWrt, Plan 9, and
// 9front image builders).
type SerialConsole struct {
	rwc  io.ReadWriteCloser
	mu   sync.Mutex
	buf  bytes.Buffer
	cond *sync.Cond
	eof  bool
	err  error
	logf func(string, ...any)
}

// DialSerialUnix connects to a QEMU -serial unix:<path>,server,nowait socket.
func DialSerialUnix(sockPath string, vmDone <-chan error, timeout time.Duration, logf func(string, ...any)) (*SerialConsole, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.Dial("unix", sockPath)
		if err == nil {
			return NewSerialConsole(c, logf), nil
		}
		select {
		case err := <-vmDone:
			return nil, fmt.Errorf("QEMU exited before serial connect: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("timed out connecting to serial socket %s", sockPath)
}

// NewSerialConsole wraps rwc with a background reader for Expect calls.
func NewSerialConsole(rwc io.ReadWriteCloser, logf func(string, ...any)) *SerialConsole {
	sc := &SerialConsole{rwc: rwc, logf: logf}
	sc.cond = sync.NewCond(&sc.mu)
	go sc.readLoop()
	return sc
}

func (sc *SerialConsole) readLoop() {
	tmp := make([]byte, 4096)
	for {
		n, err := sc.rwc.Read(tmp)
		sc.mu.Lock()
		if n > 0 {
			sc.buf.Write(tmp[:n])
			sc.cond.Broadcast()
		}
		if err != nil {
			sc.eof = true
			sc.err = err
			sc.cond.Broadcast()
			sc.mu.Unlock()
			return
		}
		sc.mu.Unlock()
	}
}

// Close closes the underlying serial connection.
func (sc *SerialConsole) Close() error { return sc.rwc.Close() }

// Send writes s directly to the serial console.
func (sc *SerialConsole) Send(s string) error {
	_, err := io.WriteString(sc.rwc, s)
	return err
}

// SendLine writes s followed by a newline to the serial console.
func (sc *SerialConsole) SendLine(s string) error {
	return sc.Send(s + "\n")
}

// Expect waits until substr appears in the unread serial buffer, then consumes
// everything up through substr.
func (sc *SerialConsole) Expect(substr string, timeout time.Duration) (string, error) {
	return sc.expectFunc(func(b []byte) (int, int) {
		idx := bytes.Index(b, []byte(substr))
		if idx < 0 {
			return -1, -1
		}
		return idx, idx + len(substr)
	}, fmt.Sprintf("%q", substr), timeout)
}

// ExpectRegexp waits until re matches in the unread serial buffer, then
// consumes everything up through the end of the match.
func (sc *SerialConsole) ExpectRegexp(re *regexp.Regexp, timeout time.Duration) (string, error) {
	return sc.expectFunc(func(b []byte) (int, int) {
		loc := re.FindIndex(b)
		if loc == nil {
			return -1, -1
		}
		return loc[0], loc[1]
	}, re.String(), timeout)
}

func (sc *SerialConsole) expectFunc(match func([]byte) (int, int), desc string, timeout time.Duration) (string, error) {
	timer := time.AfterFunc(timeout, func() {
		sc.mu.Lock()
		sc.cond.Broadcast()
		sc.mu.Unlock()
	})
	defer timer.Stop()

	deadline := time.Now().Add(timeout)
	sc.mu.Lock()
	defer sc.mu.Unlock()

	for {
		if _, end := match(sc.buf.Bytes()); end >= 0 {
			consumed := string(sc.buf.Next(end))
			return consumed, nil
		}
		if sc.eof {
			return "", fmt.Errorf("EOF waiting for %s (tail: %q)", desc, tailString(sc.buf.String(), 400))
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timeout after %v waiting for %s (tail: %q)", timeout, desc, tailString(sc.buf.String(), 400))
		}
		sc.cond.Wait()
	}
}

// Buffer returns a copy of all currently buffered unread serial output.
func (sc *SerialConsole) Buffer() string {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.buf.String()
}

func tailString(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) > maxLen {
		return s[len(s)-maxLen:]
	}
	return s
}
