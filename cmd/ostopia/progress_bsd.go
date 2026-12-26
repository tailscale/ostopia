// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin || freebsd || openbsd || netbsd

package main

import "golang.org/x/sys/unix"

const termiosGetReq = unix.TIOCGETA
