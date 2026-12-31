// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux

package imgtest

import (
	"context"
	"errors"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
)

func runFirecracker(context.Context, *image.Image, vmboot.Profile, Options, *Result, func(string, ...any)) error {
	return errors.New("firecracker backend is only supported on Linux")
}
