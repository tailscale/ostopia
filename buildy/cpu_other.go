// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux

package buildy

func processTreeCPUSeconds(pid int) float64 { return 0 }
