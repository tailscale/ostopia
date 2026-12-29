// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package proto defines the framed protocol spoken over xnulinux byte channel
// 1 (/dev/xnu-chan1 on Linux, /dev/xnuchan1 in the hosted Darwin).
//
// Each frame is encoded as type (1 byte), length (uint32 little-endian), and
// payload bytes.
//
// Host-to-agent frames:
//
//	'Q' ping                 payload ignored; agent replies with 'H'
//	'P' put file             uint32 mode | uint16 pathlen | path | data
//	'R' run                  JSON RunReq
//	'I' stdin data / 'i' stdin EOF / 'K' kill (payload: 1-byte signal number)
//
// Agent-to-host frames:
//
//	'H' hello                JSON Hello
//	'A' put ack              JSON Ack
//	'O' stdout data / 'E' stderr data
//	'X' exit                 JSON Exit
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxFrame is the maximum allowed payload size for a single protocol frame.
const MaxFrame = 64 << 20

// RunReq describes a command to execute inside the hosted Darwin environment.
type RunReq struct {
	Argv    []string `json:"argv"`
	Env     []string `json:"env"`
	Dir     string   `json:"dir"`
	Timeout int      `json:"timeout_s"`
}

// Hello identifies the running xnu-agent instance and hosted Darwin kernel.
type Hello struct {
	Version string `json:"version"`
	Uname   string `json:"uname"`
	UID     int    `json:"uid"`
}

// Ack reports the outcome of a file upload ('P') request.
type Ack struct {
	Path  string `json:"path"`
	Error string `json:"error,omitempty"`
}

// Exit reports how a hosted Darwin command terminated.
type Exit struct {
	Code     int    `json:"code"`
	Signal   int    `json:"signal,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Error    string `json:"error,omitempty"` // spawn failure
	Millis   int64  `json:"ms"`
}

// Write encodes and writes one protocol frame to w.
func Write(w io.Writer, t byte, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d", len(p))
	}
	var h [5]byte
	h[0] = t
	binary.LittleEndian.PutUint32(h[1:], uint32(len(p)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	if len(p) == 0 {
		return nil
	}
	_, err := w.Write(p)
	return err
}

// Read reads and decodes one protocol frame from r.
func Read(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(h[1:])
	if n > MaxFrame {
		return 0, nil, errors.New("frame too large")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return h[0], p, nil
}

// PutPayload encodes a file upload frame payload.
func PutPayload(mode uint32, path string, data []byte) []byte {
	b := make([]byte, 6+len(path)+len(data))
	binary.LittleEndian.PutUint32(b, mode)
	binary.LittleEndian.PutUint16(b[4:], uint16(len(path)))
	copy(b[6:], path)
	copy(b[6+len(path):], data)
	return b
}

// ParsePut decodes a file upload frame payload.
func ParsePut(b []byte) (mode uint32, path string, data []byte, err error) {
	if len(b) < 6 {
		return 0, "", nil, errors.New("short put")
	}
	mode = binary.LittleEndian.Uint32(b)
	n := int(binary.LittleEndian.Uint16(b[4:]))
	if len(b) < 6+n {
		return 0, "", nil, errors.New("short put path")
	}
	return mode, string(b[6 : 6+n]), b[6+n:], nil
}
