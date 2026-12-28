// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Command poweroff cleanly shuts down Redox by asking the kernel's sys scheme
// for an ACPI S5 poweroff. Redox 0.9/nightly images ship no shutdown command,
// so OStopia injects this binary into the image.
package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	// Writing "shutdown" to the kernel's /scheme/sys/kstop resource runs
	// kstop(), which asks the ACPI driver for S5 before falling back to the
	// QEMU ACPI poweroff port.
	if err := os.WriteFile("/scheme/sys/kstop", []byte("shutdown"), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "poweroff: %v\n", err)
		os.Exit(1)
	}
	// If the machine is still up after the ACPI sequence has had its chance,
	// report failure instead of hanging the caller's SSH session.
	time.Sleep(10 * time.Second)
	fmt.Fprintln(os.Stderr, "poweroff: machine is still running")
	os.Exit(1)
}
