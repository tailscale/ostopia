// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/tailcatimg"
	"github.com/tailscale/ostopia/vmboot"
)

const bootProgressConsoleLines = 8

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// bootProgress renders a compact, in-place terminal status block (similar to
// "docker pull") showing the boot phase, live OCI block/boot-extents stats, and
// the last few lines of guest serial console output. When Finish(true) is
// called after SSH comes up, the entire inline block is erased cleanly.
type bootProgress struct {
	w         io.Writer
	widthFn   func() int
	tty       bool
	startTime time.Time

	mu          sync.Mutex
	label       string
	backend     vmboot.Backend
	phase       string
	lazy        *oci.LazyDisk
	remote      *tailcatimg.RemoteImage
	serialPath  string
	serialOff   int64
	serialCarry string
	console     []string
	rendered    int // number of terminal lines currently drawn
	tick        int
	stopped     bool

	stopCh chan struct{}
	doneCh chan struct{}
}

func newBootProgress(out *os.File, label string, enabled bool) *bootProgress {
	tty := enabled && isTerminalFile(out)
	bp := &bootProgress{
		w:         out,
		widthFn:   func() int { return terminalWidth(out) },
		tty:       tty,
		startTime: time.Now(),
		label:     label,
		phase:     "starting...",
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	if tty {
		go bp.loop()
	} else {
		close(bp.doneCh)
	}
	return bp
}

// Hooks returns [vmboot.BootHooks] wired into bp.
func (bp *bootProgress) Hooks() *vmboot.BootHooks {
	return &vmboot.BootHooks{
		OnSpec: func(spec image.Spec) {
			bp.mu.Lock()
			if id := spec.ID(); id != "" {
				bp.label = id
			}
			bp.mu.Unlock()
		},
		OnBackend: func(be vmboot.Backend) {
			bp.mu.Lock()
			bp.backend = be
			bp.mu.Unlock()
		},
		OnPhase: func(status string) {
			bp.mu.Lock()
			changed := bp.phase != status
			bp.phase = status
			isTTY := bp.tty
			label := bp.label
			bp.mu.Unlock()
			if !isTTY && changed {
				fmt.Fprintf(bp.w, "==> [%s] %s\n", label, status)
			}
		},
		OnLazyDisk: func(d *oci.LazyDisk) {
			bp.mu.Lock()
			bp.lazy = d
			bp.mu.Unlock()
		},
		OnTailcatImage: func(ri *tailcatimg.RemoteImage) {
			bp.mu.Lock()
			bp.remote = ri
			bp.mu.Unlock()
		},
		OnSerialLog: func(path string) {
			bp.mu.Lock()
			bp.serialPath = path
			bp.serialOff = 0
			bp.serialCarry = ""
			bp.console = nil
			bp.mu.Unlock()
		},
	}
}

func (bp *bootProgress) loop() {
	defer close(bp.doneCh)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	bp.renderOnce()
	for {
		select {
		case <-bp.stopCh:
			return
		case <-ticker.C:
			bp.renderOnce()
		}
	}
}

// Finish stops live updates. When erase is true and output is a TTY, Finish
// erases the entire inline progress and console-log region.
func (bp *bootProgress) Finish(erase bool) {
	bp.mu.Lock()
	if bp.stopped {
		bp.mu.Unlock()
		return
	}
	bp.stopped = true
	isTTY := bp.tty
	bp.mu.Unlock()

	if isTTY {
		close(bp.stopCh)
		<-bp.doneCh

		bp.mu.Lock()
		defer bp.mu.Unlock()
		if !erase {
			bp.pollSerialLocked()
			bp.drawLocked()
			return
		}
		if bp.rendered > 0 {
			fmt.Fprintf(bp.w, "\x1b[%dA\r\x1b[J", bp.rendered)
			bp.rendered = 0
		}
	}
}

func (bp *bootProgress) renderOnce() {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.stopped {
		return
	}
	bp.tick++
	bp.pollSerialLocked()
	bp.drawLocked()
}

func (bp *bootProgress) pollSerialLocked() {
	if bp.serialPath == "" {
		return
	}
	f, err := os.Open(bp.serialPath)
	if err != nil {
		return
	}
	defer f.Close()
	if bp.serialOff > 0 {
		if _, err := f.Seek(bp.serialOff, io.SeekStart); err != nil {
			return
		}
	}
	chunk, err := io.ReadAll(io.LimitReader(f, 256<<10))
	if err != nil || len(chunk) == 0 {
		return
	}
	bp.serialOff += int64(len(chunk))
	bp.appendConsoleLocked(string(chunk))
}

func (bp *bootProgress) appendConsoleLocked(data string) {
	combined := bp.serialCarry + data
	lines := strings.Split(combined, "\n")
	bp.serialCarry = lines[len(lines)-1]
	for _, raw := range lines[:len(lines)-1] {
		cleaned := sanitizeConsoleLine(raw)
		if cleaned == "" {
			continue
		}
		bp.console = append(bp.console, cleaned)
		if len(bp.console) > bootProgressConsoleLines {
			bp.console = bp.console[len(bp.console)-bootProgressConsoleLines:]
		}
	}
}

func (bp *bootProgress) buildLinesLocked(width int) []string {
	maxCols := max(40, width-1)
	elapsed := time.Since(bp.startTime).Round(100 * time.Millisecond)
	spin := spinnerFrames[bp.tick%len(spinnerFrames)]

	header := fmt.Sprintf("%s %s", spin, bp.label)
	if bp.backend != "" {
		header += fmt.Sprintf(" [%s]", bp.backend)
	}
	header += fmt.Sprintf(" %s  %s", elapsed, bp.phase)

	lines := []string{truncateRunes(header, maxCols)}
	if bp.lazy != nil {
		st := bp.lazy.Stats()
		lines = append(lines, truncateRunes("  "+formatOCIStatsLine(st), maxCols))
	} else if bp.remote != nil {
		st := bp.remote.Stats()
		lines = append(lines, truncateRunes("  "+formatTailcatStatsLine(st), maxCols))
	}

	// Include any partial trailing prompt line if non-empty.
	consoleLines := bp.console
	if tail := sanitizeConsoleLine(bp.serialCarry); tail != "" {
		consoleLines = append(append([]string(nil), consoleLines...), tail)
		if len(consoleLines) > bootProgressConsoleLines {
			consoleLines = consoleLines[len(consoleLines)-bootProgressConsoleLines:]
		}
	}
	for _, cl := range consoleLines {
		prefix := "  | "
		body := truncateRunes(cl, max(10, maxCols-len(prefix)))
		lines = append(lines, "\x1b[2m"+prefix+body+"\x1b[0m")
	}
	return lines
}

func (bp *bootProgress) drawLocked() {
	lines := bp.buildLinesLocked(bp.widthFn())
	var buf bytes.Buffer
	if bp.rendered > 0 {
		fmt.Fprintf(&buf, "\x1b[%dA\r", bp.rendered)
	}
	for _, ln := range lines {
		buf.WriteString(ln)
		buf.WriteString("\x1b[K\n")
	}
	if len(lines) < bp.rendered {
		buf.WriteString("\x1b[J")
	}
	_, _ = bp.w.Write(buf.Bytes())
	bp.rendered = len(lines)
}

const progressBarWidth = 12

// formatProgressBar renders a compact Unicode bar and percentage, such as
// "[████████░░░░] 67%".
func formatProgressBar(done, total int64, width int) string {
	if total <= 0 {
		return ""
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	pct := int((done * 100) / total)
	filled := int((done * int64(width)) / total)
	if filled > width {
		filled = width
	}
	return fmt.Sprintf("[%s%s] %d%%", strings.Repeat("█", filled), strings.Repeat("░", width-filled), pct)
}

func formatOCIStatsLine(st oci.LazyDiskStats) string {
	var parts []string
	if st.BootExtentsTotalBytes > 0 {
		src := ""
		if st.BootExtentsFromCache {
			src = " cached"
		} else if st.BootExtentsDone {
			src = " downloaded"
		}
		bar := formatProgressBar(st.BootExtentsBytesRead, st.BootExtentsTotalBytes, progressBarWidth)
		parts = append(parts, fmt.Sprintf("boot-extents %s (%.1f/%.1f MiB%s)",
			bar,
			float64(st.BootExtentsBytesRead)/(1<<20),
			float64(st.BootExtentsTotalBytes)/(1<<20),
			src))
	}
	hitBytes := st.CacheHits * st.BlockSize
	parts = append(parts, fmt.Sprintf("blocks: %d fetched (%s), %d pending, %d hits (%s)",
		st.RangeFetches, formatBytesShort(st.BytesFetched), st.PendingFetches, st.CacheHits, formatBytesShort(hitBytes)))
	return "oci: " + strings.Join(parts, " | ")
}

func formatTailcatStatsLine(st tailcatimg.ClientStats) string {
	var parts []string
	if st.BootExtentsTotalBytes > 0 {
		src := ""
		if st.BootExtentsFromCache {
			src = " cached"
		} else if st.BootExtentsDone {
			src = " downloaded"
		}
		bar := formatProgressBar(st.BootExtentsBytesRead, st.BootExtentsTotalBytes, progressBarWidth)
		parts = append(parts, fmt.Sprintf("boot-extents %s (%.1f/%.1f MiB%s)",
			bar,
			float64(st.BootExtentsBytesRead)/(1<<20),
			float64(st.BootExtentsTotalBytes)/(1<<20),
			src))
	}
	hitBytes := st.CacheHits * st.BlockSize
	parts = append(parts, fmt.Sprintf("blocks: %d fetched (%s wire), %d pending, %d hits (%s)",
		st.RangeFetches, formatBytesShort(st.WireBytes), st.PendingFetches, st.CacheHits, formatBytesShort(hitBytes)))
	return "tailcat: " + strings.Join(parts, " | ")
}

func formatTailcatSummary(st tailcatimg.ClientStats) string {
	var parts []string
	if st.BootExtentsTotalBytes > 0 {
		how := "streaming"
		if st.BootExtentsFromCache {
			how = "cached"
		} else if st.BootExtentsDone {
			how = "downloaded"
		}
		parts = append(parts, fmt.Sprintf("boot-extents %s %s", formatBytesShort(st.BootExtentsBytesRead), how))
	}
	hitBytes := st.CacheHits * st.BlockSize
	parts = append(parts, fmt.Sprintf("blocks: %d fetched/%s wire, %d hits/%s",
		st.RangeFetches, formatBytesShort(st.WireBytes), st.CacheHits, formatBytesShort(hitBytes)))
	return "tailcat: " + strings.Join(parts, ", ")
}

func formatOCISummary(st oci.LazyDiskStats) string {
	var parts []string
	if st.BootExtentsTotalBytes > 0 {
		how := "streaming"
		if st.BootExtentsFromCache {
			how = "cached"
		} else if st.BootExtentsDone {
			how = "downloaded"
		}
		parts = append(parts, fmt.Sprintf("boot-extents %s %s", formatBytesShort(st.BootExtentsBytesRead), how))
	}
	hitBytes := st.CacheHits * st.BlockSize
	parts = append(parts, fmt.Sprintf("blocks: %d fetched/%s, %d hits/%s",
		st.RangeFetches, formatBytesShort(st.BytesFetched), st.CacheHits, formatBytesShort(hitBytes)))
	return "oci: " + strings.Join(parts, ", ")
}

func formatBytesShort(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// sanitizeConsoleLine strips ANSI/VT100 escape sequences, resolves carriage
// returns and backspaces (such as bootloader spinners), and removes remaining
// control characters so guest serial output can never corrupt the host terminal.
func sanitizeConsoleLine(s string) string {
	// Keep only the last segment after any '\r' overwrite that has visible text.
	if strings.ContainsRune(s, '\r') {
		parts := strings.Split(s, "\r")
		chosen := ""
		for _, p := range parts {
			if strings.TrimSpace(stripANSI(p)) != "" {
				chosen = p
			}
		}
		s = chosen
	}
	s = stripANSI(s)

	var out []rune
	for _, r := range s {
		switch {
		case r == '\b':
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		case r == '\t':
			out = append(out, ' ', ' ')
		case r < 0x20 || r == 0x7f:
			// Drop remaining control bytes (NUL, BEL, FF, etc.).
		default:
			out = append(out, r)
		}
	}
	return strings.TrimSpace(string(out))
}

// stripANSI removes CSI (ESC [ ...), OSC (ESC ] ... BEL/ST), and two-byte
// escape sequences (such as ESC c).
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		i++
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '[': // CSI sequence: ESC [ <params> <final byte 0x40..0x7e>
			i++
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			if i < len(s) {
				i++
			}
		case ']': // OSC sequence: terminated by BEL or ESC \
			i++
			for i < len(s) {
				if s[i] == 0x07 {
					i++
					break
				}
				if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		default:
			// Two-byte escape sequence (e.g. ESC c, ESC 7).
			i++
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
