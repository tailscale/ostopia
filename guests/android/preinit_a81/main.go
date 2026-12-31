// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Command preinit_a81 runs as rdinit=/preinit inside the Android 8.1 initrd
// to mount /dev/vda1 (/system) and /dev/vda2 (/vendor) without hardcoding PCI
// BDF paths, then execs Android's /init.
package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

func main() {
	_ = syscall.Mount("devtmpfs", "/dev", "devtmpfs", 0, "")
	for range 100 {
		if _, err := os.Stat("/dev/vda2"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := syscall.Mount("/dev/vda1", "/system", "ext4", syscall.MS_RDONLY, ""); err != nil {
		fmt.Fprintf(os.Stderr, "preinit: mount /system: %v\n", err)
	}
	if err := syscall.Mount("/dev/vda2", "/vendor", "ext4", syscall.MS_RDONLY, ""); err != nil {
		fmt.Fprintf(os.Stderr, "preinit: mount /vendor: %v\n", err)
	}
	_ = syscall.Unmount("/dev", syscall.MNT_DETACH)
	if err := syscall.Exec("/init", []string{"/init"}, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "preinit: exec /init: %v\n", err)
		os.Exit(1)
	}
}
