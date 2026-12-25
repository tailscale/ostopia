// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package qemubuild

import (
	"bufio"
	"bytes"
	jsonv1 "encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"
)

// RGB holds an 8-bit red/green/blue pixel triplet from a QEMU screendump.
type RGB struct {
	R, G, B uint8
}

// Near reports whether c is within tol of o in each color channel.
func (c RGB) Near(o RGB, tol int) bool {
	diff := func(a, b uint8) int {
		d := int(a) - int(b)
		if d < 0 {
			return -d
		}
		return d
	}
	return diff(c.R, o.R) <= tol && diff(c.G, o.G) <= tol && diff(c.B, o.B) <= tol
}

// PPMImage is a decoded binary P6 PPM image from QEMU's screendump command.
type PPMImage struct {
	W, H int
	Data []byte
}

// At returns the RGB pixel at (x, y), or black if out of bounds.
func (img PPMImage) At(x, y int) RGB {
	if x < 0 || x >= img.W || y < 0 || y >= img.H {
		return RGB{}
	}
	i := (y*img.W + x) * 3
	return RGB{img.Data[i], img.Data[i+1], img.Data[i+2]}
}

// ParsePPM decodes a binary P6 PPM image.
func ParsePPM(b []byte) (PPMImage, error) {
	pos := 0
	nextToken := func() (string, error) {
		for pos < len(b) {
			if b[pos] == '#' {
				for pos < len(b) && b[pos] != '\n' {
					pos++
				}
				continue
			}
			if b[pos] == ' ' || b[pos] == '\t' || b[pos] == '\r' || b[pos] == '\n' {
				pos++
				continue
			}
			break
		}
		start := pos
		for pos < len(b) && b[pos] != ' ' && b[pos] != '\t' && b[pos] != '\r' && b[pos] != '\n' && b[pos] != '#' {
			pos++
		}
		if pos == start {
			return "", fmt.Errorf("unexpected EOF in PPM header")
		}
		return string(b[start:pos]), nil
	}
	magic, err := nextToken()
	if err != nil {
		return PPMImage{}, err
	}
	if magic != "P6" {
		return PPMImage{}, fmt.Errorf("unsupported PPM magic %q", magic)
	}
	wStr, err := nextToken()
	if err != nil {
		return PPMImage{}, err
	}
	hStr, err := nextToken()
	if err != nil {
		return PPMImage{}, err
	}
	maxStr, err := nextToken()
	if err != nil {
		return PPMImage{}, err
	}
	w, err := strconv.Atoi(wStr)
	if err != nil || w <= 0 {
		return PPMImage{}, fmt.Errorf("invalid PPM width %q", wStr)
	}
	h, err := strconv.Atoi(hStr)
	if err != nil || h <= 0 {
		return PPMImage{}, fmt.Errorf("invalid PPM height %q", hStr)
	}
	if maxStr != "255" {
		return PPMImage{}, fmt.Errorf("unsupported PPM maxval %q", maxStr)
	}
	if pos >= len(b) {
		return PPMImage{}, fmt.Errorf("truncated PPM header")
	}
	pos++
	need := w * h * 3
	if len(b)-pos < need {
		return PPMImage{}, fmt.Errorf("truncated PPM data: have %d bytes, want %d", len(b)-pos, need)
	}
	return PPMImage{W: w, H: h, Data: b[pos : pos+need]}, nil
}

// QMPClient speaks QEMU's Machine Protocol over a Unix socket.
type QMPClient struct {
	c  net.Conn
	br *bufio.Reader
}

// DialQMP connects to a QEMU QMP Unix socket and negotiates capabilities.
func DialQMP(path string, qemuDone <-chan error) (*QMPClient, error) {
	for {
		c, err := net.Dial("unix", path)
		if err == nil {
			q := &QMPClient{c: c, br: bufio.NewReader(c)}
			if _, err := q.br.ReadBytes('\n'); err != nil {
				c.Close()
				return nil, fmt.Errorf("reading QMP greeting: %w", err)
			}
			if _, err := q.Cmd("qmp_capabilities", nil); err != nil {
				c.Close()
				return nil, fmt.Errorf("qmp_capabilities: %w", err)
			}
			return q, nil
		}
		select {
		case err := <-qemuDone:
			return nil, fmt.Errorf("QEMU exited before QMP connect: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// DialQMPTimeout connects to a QEMU QMP Unix socket within timeout and
// negotiates capabilities.
func DialQMPTimeout(path string, timeout time.Duration) (*QMPClient, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("unix", path, 2*time.Second)
		if err == nil {
			q := &QMPClient{c: c, br: bufio.NewReader(c)}
			if _, err := q.br.ReadBytes('\n'); err != nil {
				c.Close()
				return nil, fmt.Errorf("reading QMP greeting: %w", err)
			}
			if _, err := q.Cmd("qmp_capabilities", nil); err != nil {
				c.Close()
				return nil, fmt.Errorf("qmp_capabilities: %w", err)
			}
			return q, nil
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	return nil, fmt.Errorf("dialing QMP %s: %w", path, lastErr)
}

// DialGuestAgent connects to a QEMU Guest Agent (qemu-ga) Unix socket.
// Unlike QMP, qemu-ga does not send a greeting or require qmp_capabilities.
func DialGuestAgent(path string, timeout time.Duration) (*QMPClient, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("unix", path, 2*time.Second)
		if err == nil {
			return &QMPClient{c: c, br: bufio.NewReader(c)}, nil
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	return nil, fmt.Errorf("dialing guest agent %s: %w", path, lastErr)
}

// SetDeadline sets the read/write deadline on the underlying Unix socket.
func (q *QMPClient) SetDeadline(t time.Time) error { return q.c.SetDeadline(t) }

// Close closes the underlying Unix socket connection.
func (q *QMPClient) Close() error { return q.c.Close() }

// Cmd executes a QMP command and returns the raw JSON "return" value.
func (q *QMPClient) Cmd(name string, args map[string]any) (jsonv1.RawMessage, error) {
	req := map[string]any{"execute": name}
	if args != nil {
		req["arguments"] = args
	}
	b, err := jsonv1.Marshal(req)
	if err != nil {
		return nil, err
	}
	b = append(b, '\n')
	if _, err := q.c.Write(b); err != nil {
		return nil, err
	}
	for {
		line, err := q.br.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		var resp map[string]jsonv1.RawMessage
		if err := jsonv1.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
			return nil, fmt.Errorf("decoding QMP reply %q: %w", line, err)
		}
		if _, isEvent := resp["event"]; isEvent {
			continue
		}
		if errRaw, hasErr := resp["error"]; hasErr {
			return nil, fmt.Errorf("QMP %s error: %s", name, errRaw)
		}
		return resp["return"], nil
	}
}

// HMP executes a Human Monitor Protocol command through QMP.
func (q *QMPClient) HMP(line string) error {
	_, err := q.Cmd("human-monitor-command", map[string]any{"command-line": line})
	return err
}

// Screendump captures the VM framebuffer to a temporary PPM file and parses it.
func (q *QMPClient) Screendump(ppmPath string) (PPMImage, error) {
	if _, err := q.Cmd("screendump", map[string]any{"filename": ppmPath}); err != nil {
		return PPMImage{}, err
	}
	defer os.Remove(ppmPath)
	b, err := os.ReadFile(ppmPath)
	if err != nil {
		return PPMImage{}, err
	}
	return ParsePPM(b)
}

// WaitScreen polls Screendump until pred returns true or timeout elapses.
func (q *QMPClient) WaitScreen(ppmPath, desc string, timeout time.Duration, qemuDone <-chan error, logf func(string, ...any), pred func(PPMImage) bool) error {
	if logf != nil {
		logf("qmp: waiting for %s...", desc)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-qemuDone:
			return fmt.Errorf("QEMU exited while waiting for %s: %v", desc, err)
		default:
		}
		img, err := q.Screendump(ppmPath)
		if err == nil && pred(img) {
			if logf != nil {
				logf("qmp: saw %s (%dx%d)", desc, img.W, img.H)
			}
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %v waiting for %s", timeout, desc)
}

// Move moves the absolute pointer device to (x, y) within a (w, h) framebuffer.
func (q *QMPClient) Move(x, y, w, h int) error {
	_, err := q.Cmd("input-send-event", map[string]any{
		"events": []map[string]any{
			{"type": "abs", "data": map[string]any{"axis": "x", "value": x * 32767 / w}},
			{"type": "abs", "data": map[string]any{"axis": "y", "value": y * 32767 / h}},
		},
	})
	return err
}

// Click moves the pointer to (x, y) and clicks the left mouse button.
func (q *QMPClient) Click(x, y, w, h int) error {
	if err := q.Move(x, y, w, h); err != nil {
		return err
	}
	time.Sleep(100 * time.Millisecond)
	for _, down := range []bool{true, false} {
		if _, err := q.Cmd("input-send-event", map[string]any{
			"events": []map[string]any{
				{"type": "btn", "data": map[string]any{"down": down, "button": "left"}},
			},
		}); err != nil {
			return err
		}
		time.Sleep(80 * time.Millisecond)
	}
	return nil
}

// SendKey sends a single QEMU key combination (e.g. "ret", "alt-f4").
func (q *QMPClient) SendKey(k string) error {
	return q.HMP("sendkey " + k)
}

var qmpPlainKeys = map[rune]string{
	' ':  "spc",
	'-':  "minus",
	'=':  "equal",
	'[':  "bracket_left",
	']':  "bracket_right",
	'\\': "backslash",
	';':  "semicolon",
	'\'': "apostrophe",
	',':  "comma",
	'.':  "dot",
	'/':  "slash",
	'`':  "grave_accent",
	'\n': "ret",
	'\t': "tab",
}

var qmpShiftedKeys = map[rune]string{
	'!': "1",
	'@': "2",
	'#': "3",
	'$': "4",
	'%': "5",
	'^': "6",
	'&': "7",
	'*': "8",
	'(': "9",
	')': "0",
	'_': "minus",
	'+': "equal",
	'{': "bracket_left",
	'}': "bracket_right",
	'|': "backslash",
	':': "semicolon",
	'"': "apostrophe",
	'<': "comma",
	'>': "dot",
	'?': "slash",
	'~': "grave_accent",
}

// TypeASCII types an ASCII string into the guest via QMP sendkey commands.
func (q *QMPClient) TypeASCII(s string) error {
	for _, r := range s {
		var k string
		switch {
		case r >= 'A' && r <= 'Z':
			k = "shift-" + string(r-'A'+'a')
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			k = string(r)
		case qmpPlainKeys[r] != "":
			k = qmpPlainKeys[r]
		case qmpShiftedKeys[r] != "":
			k = "shift-" + qmpShiftedKeys[r]
		default:
			return fmt.Errorf("cannot type rune %q via QMP", r)
		}
		if err := q.SendKey(k); err != nil {
			return err
		}
		time.Sleep(30 * time.Millisecond)
	}
	return nil
}
