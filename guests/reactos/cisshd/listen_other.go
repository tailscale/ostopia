// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !windows

package main

import "net"

// listenTCP creates a standard TCP listener on non-Windows platforms.
func listenTCP(addr string) (net.Listener, error) {
	return net.Listen("tcp", addr)
}
