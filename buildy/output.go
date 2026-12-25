// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
)

const (
	// maxMemOutput is the in-memory output capture threshold before spilling
	// to an unlinked temporary file.
	maxMemOutput = 4 << 20

	// tailRingSize is the maximum number of recent lines retained for the web UI.
	tailRingSize = 50
)

// outputCapture buffers a target's combined stdout and stderr.
// Small outputs stay in memory; outputs exceeding maxMemOutput spill to an
// unlinked temporary file so long builds cannot exhaust RAM.
type outputCapture struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	file    *os.File
	spilled bool

	// lineBuf accumulates bytes for the current incomplete line.
	lineBuf strings.Builder
	// tail stores up to tailRingSize recent completed lines.
	tail []string
}

func newOutputCapture() *outputCapture {
	return &outputCapture{}
}

// Write implements io.Writer.
func (c *outputCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.recordTailLocked(p)

	if c.spilled {
		return c.file.Write(p)
	}
	if c.buf.Len()+len(p) > maxMemOutput {
		if err := c.spillLocked(); err == nil {
			return c.file.Write(p)
		}
	}
	return c.buf.Write(p)
}

func (c *outputCapture) recordTailLocked(p []byte) {
	for _, b := range p {
		if b == '\n' || b == '\r' {
			line := strings.TrimRight(c.lineBuf.String(), "\r\n")
			c.lineBuf.Reset()
			if line != "" {
				c.tail = append(c.tail, line)
				if len(c.tail) > tailRingSize {
					c.tail = c.tail[len(c.tail)-tailRingSize:]
				}
			}
			continue
		}
		if c.lineBuf.Len() < 4096 {
			c.lineBuf.WriteByte(b)
		}
	}
}

func (c *outputCapture) spillLocked() error {
	f, err := os.CreateTemp("", "buildy-output-*")
	if err != nil {
		return err
	}
	// Unlink immediately so the OS reclaims the file on exit or crash.
	_ = os.Remove(f.Name())
	if _, err := io.Copy(f, &c.buf); err != nil {
		f.Close()
		return err
	}
	c.buf.Reset()
	c.file = f
	c.spilled = true
	return nil
}

// TailLines returns up to n most recent lines of captured output.
func (c *outputCapture) TailLines(n int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n <= 0 || len(c.tail) == 0 {
		return nil
	}
	if n > len(c.tail) {
		n = len(c.tail)
	}
	out := make([]string, n)
	copy(out, c.tail[len(c.tail)-n:])
	return out
}

// LastLine returns the most recent non-empty output line, if any.
func (c *outputCapture) LastLine() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.tail) == 0 {
		return ""
	}
	return c.tail[len(c.tail)-1]
}

// Dump writes all captured output to w.
func (c *outputCapture) Dump(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spilled && c.file != nil {
		if _, err := c.file.Seek(0, io.SeekStart); err == nil {
			_, _ = io.Copy(w, c.file)
		}
		return
	}
	_, _ = w.Write(c.buf.Bytes())
}

// Close releases any backing temporary file.
func (c *outputCapture) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil {
		err := c.file.Close()
		c.file = nil
		return err
	}
	return nil
}
