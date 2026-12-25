// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package android

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	cpioNewcMagic   = "070701"
	cpioHeaderSize  = 110
	cpioTrailerName = "TRAILER!!!"

	// initrdReadAheadKB is the block device read-ahead limit (in KiB) set early
	// in initrd before mounting /dev/vda and system.img. BlissOS's kernel
	// defaults every block device to 8192 KiB (8 MiB), which pulls in ~700+ MB
	// of unread neighbor pages during boot.
	initrdReadAheadKB = "16"
)

// patchInitrd rewrites the gzip-compressed newc cpio archive at path so that
// BlissOS's init scripts lower block-device read_ahead_kb before mounting the
// root disk and system.img.
func patchInitrd(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, err := patchInitrdBytes(raw)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func patchInitrdBytes(gz []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("opening initrd gzip: %w", err)
	}
	// The OTA payload pads initrd to a 4 KiB block boundary with NUL bytes,
	// which multistream gzip reading would try to parse as a second header.
	zr.Multistream(false)
	cpioIn, err := io.ReadAll(zr)
	if err != nil {
		zr.Close()
		return nil, fmt.Errorf("decompressing initrd: %w", err)
	}
	if err := zr.Close(); err != nil {
		return nil, fmt.Errorf("closing initrd gzip: %w", err)
	}

	cpioOut, err := rewriteInitrdCPIO(cpioIn)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(cpioOut); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// rewriteInitrdCPIO walks a newc cpio archive and patches init and
// scripts/2-mount to lower read_ahead_kb, leaving all other entries
// byte-for-byte identical.
func rewriteInitrdCPIO(in []byte) ([]byte, error) {
	const setRA = "for _q in /sys/block/*/queue/read_ahead_kb; do echo " + initrdReadAheadKB + ` > "$_q" 2>/dev/null || :; done`

	var out bytes.Buffer
	out.Grow(len(in) + 512)

	var patchedInit, patchedMount bool
	off := 0
	for {
		if off+cpioHeaderSize > len(in) {
			return nil, errors.New("truncated cpio header")
		}
		hdr := in[off : off+cpioHeaderSize]
		if string(hdr[:6]) != cpioNewcMagic {
			return nil, fmt.Errorf("unexpected cpio magic %q at offset %d", hdr[:6], off)
		}
		fileSize, err := parseCPIOHex(hdr[54:62])
		if err != nil {
			return nil, fmt.Errorf("parsing cpio filesize at %d: %w", off, err)
		}
		nameSize, err := parseCPIOHex(hdr[94:102])
		if err != nil {
			return nil, fmt.Errorf("parsing cpio namesize at %d: %w", off, err)
		}
		if nameSize == 0 {
			return nil, fmt.Errorf("zero cpio namesize at %d", off)
		}

		nameStart := off + cpioHeaderSize
		nameEnd := nameStart + nameSize
		dataStart := align4(nameEnd)
		dataEnd := dataStart + fileSize
		nextOff := align4(dataEnd)
		if nextOff > len(in) {
			return nil, fmt.Errorf("truncated cpio entry at %d", off)
		}

		nameBytes := in[nameStart:nameEnd]
		name := strings.TrimSuffix(string(nameBytes), "\x00")
		data := in[dataStart:dataEnd]

		cleanName := strings.TrimPrefix(name, "./")
		switch cleanName {
		case "init":
			data, err = patchInitScript(data, setRA)
			if err != nil {
				return nil, fmt.Errorf("patching initrd %s: %w", name, err)
			}
			patchedInit = true
		case "scripts/2-mount":
			data, err = patchMountScript(data, setRA)
			if err != nil {
				return nil, fmt.Errorf("patching initrd %s: %w", name, err)
			}
			patchedMount = true
		}

		newHdr := bytes.Clone(hdr)
		copy(newHdr[54:62], fmt.Sprintf("%08x", len(data)))
		out.Write(newHdr)
		out.Write(nameBytes)
		writePad4(&out, cpioHeaderSize+len(nameBytes))
		out.Write(data)
		writePad4(&out, len(data))

		off = nextOff
		if name == cpioTrailerName {
			break
		}
	}

	if !patchedInit || !patchedMount {
		return nil, fmt.Errorf("initrd missing expected scripts (init=%v, scripts/2-mount=%v)", patchedInit, patchedMount)
	}
	return out.Bytes(), nil
}

func patchInitScript(data []byte, setRA string) ([]byte, error) {
	s := string(data)
	const mountAnchor = `if [ ! "$ROOT" ] || ! try_mount ro "$ROOT" /mnt; then`
	if !strings.Contains(s, mountAnchor) {
		return nil, fmt.Errorf("missing expected anchor %q", mountAnchor)
	}
	s = strings.Replace(s, mountAnchor, setRA+"\n"+mountAnchor, 1)

	const switchAnchor = `exec ${SWITCH:-switch_root} $MODE_BASE /init`
	if !strings.Contains(s, switchAnchor) {
		return nil, fmt.Errorf("missing expected anchor %q", switchAnchor)
	}
	s = strings.Replace(s, switchAnchor, setRA+"\n\t"+switchAnchor, 1)
	return []byte(s), nil
}

func patchMountScript(data []byte, setRA string) ([]byte, error) {
	s := string(data)
	const anchor = `[ -f $_img ] && mount $_img /android`
	if !strings.Contains(s, anchor) {
		return nil, fmt.Errorf("missing expected anchor %q", anchor)
	}
	s = strings.Replace(s, anchor, anchor+"\n\t\t\t"+setRA, 1)
	return []byte(s), nil
}

func parseCPIOHex(b []byte) (int, error) {
	v, err := strconv.ParseUint(string(b), 16, 32)
	return int(v), err
}

func align4(n int) int {
	return (n + 3) &^ 3
}

func writePad4(b *bytes.Buffer, n int) {
	if rem := n % 4; rem != 0 {
		b.Write(make([]byte, 4-rem))
	}
}
