// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Command cicheck checks that the Plan 9 CI guest's kernel has the fixes Go
// programs like tailscaled need, and prints "cicheck: ok" if so.
//
// The image builder in the parent directory installs it as /386/bin/cicheck
// and runs it after booting the image's kernel. It checks that:
//
//   - a note (Plan 9's signal) can be caught, which needs a kernel that
//     allows floating point and SSE in note handlers
//     (rsc/plan9@3715bf9b86a86ed6a3a857cabfc7dff5d70b409b); older kernels
//     kill the process with "sys: floating point in note handler"
//   - a nil pointer dereference can be recovered from, and a write to a
//     closed pipe returns an error, both of which also arrive as notes
//   - /dev/bintime includes monotonic time
//     (rsc/plan9@baf076425c31c927dd5ab5bb0368fdbcd3cf22a8), without which Go
//     uses wall time as monotonic time
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/signal"
	"time"
)

func main() {
	failed := false
	check := func(name string, err error) {
		if err != nil {
			fmt.Printf("cicheck: FAIL: %s: %v\n", name, err)
			failed = true
			return
		}
		fmt.Printf("cicheck: %s: ok\n", name)
	}
	check("note", checkNote())
	check("nil dereference", checkNilDeref())
	check("closed pipe", checkClosedPipe())
	check("monotonic time", checkMonotonic())
	if failed {
		fmt.Println("cicheck: FAILED")
		os.Exit(1)
	}
	fmt.Println("cicheck: ok")
}

// checkNote posts an interrupt note to this process and waits for it.
func checkNote() error {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	defer signal.Stop(c)
	note := fmt.Sprintf("/proc/%d/note", os.Getpid())
	if err := os.WriteFile(note, []byte("interrupt"), 0); err != nil {
		return err
	}
	select {
	case <-c:
		return nil
	case <-time.After(5 * time.Second):
		return fmt.Errorf("no note within 5s")
	}
}

// nilPtr is nil, for checkNilDeref. It's a package variable so that vet's
// nilness check doesn't flag the dereference.
var nilPtr *int

// checkNilDeref recovers from a nil pointer dereference.
func checkNilDeref() (err error) {
	defer func() {
		if recover() == nil {
			err = fmt.Errorf("no panic")
		}
	}()
	*nilPtr = 1
	return nil
}

// checkClosedPipe writes to a pipe whose other end is closed.
func checkClosedPipe() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer w.Close()
	r.Close()
	if _, err := w.Write([]byte("x")); err == nil {
		return fmt.Errorf("write succeeded")
	}
	return nil
}

// checkMonotonic reads /dev/bintime, which on a kernel with monotonic time
// has four big-endian 64-bit fields, the last of them monotonic
// nanoseconds, and checks that the last one doesn't go backwards.
func checkMonotonic() error {
	read := func() (uint64, error) {
		f, err := os.Open("/dev/bintime")
		if err != nil {
			return 0, err
		}
		defer f.Close()
		var buf [32]byte
		n, err := f.Read(buf[:])
		if err != nil {
			return 0, err
		}
		if n != len(buf) {
			return 0, fmt.Errorf("read %d bytes from /dev/bintime, want %d", n, len(buf))
		}
		return binary.BigEndian.Uint64(buf[24:]), nil
	}
	t1, err := read()
	if err != nil {
		return err
	}
	time.Sleep(10 * time.Millisecond)
	t2, err := read()
	if err != nil {
		return err
	}
	if t2 <= t1 {
		return fmt.Errorf("monotonic time went from %d to %d", t1, t2)
	}
	return nil
}
