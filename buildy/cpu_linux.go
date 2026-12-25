// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package buildy

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// clockTicksPerSec is Linux's standard USER_HZ (100 Hz on x86_64/arm64).
const clockTicksPerSec = 100.0

// processTreeCPUSeconds returns the total user + system CPU seconds consumed
// by pid and all of its descendant processes, read from /proc.
func processTreeCPUSeconds(pid int) float64 {
	if pid <= 0 {
		return 0
	}
	var total float64
	visited := make(map[int]bool)
	var walk func(int)
	walk = func(p int) {
		if visited[p] {
			return
		}
		visited[p] = true
		total += readProcStatCPU(p)
		for _, child := range readChildPIDs(p) {
			walk(child)
		}
	}
	walk(pid)
	return total
}

func readProcStatCPU(pid int) float64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	// Comm field may contain spaces and parentheses; find the last ')'.
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[idx+2:])
	// After ") ", field 11 is utime, field 12 is stime (0-indexed).
	if len(fields) < 13 {
		return 0
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0
	}
	return float64(utime+stime) / clockTicksPerSec
}

func readChildPIDs(pid int) []int {
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil
	}
	var out []int
	for _, ent := range entries {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/children", pid, ent.Name()))
		if err != nil {
			continue
		}
		for f := range strings.FieldsSeq(string(data)) {
			if c, err := strconv.Atoi(f); err == nil {
				out = append(out, c)
			}
		}
	}
	return out
}
