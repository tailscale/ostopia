// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux && !windows && !darwin

package imgtest

import (
	"context"
	"errors"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/tb/guestbd"
)

func runTHV(context.Context, *image.Image, string, guestbd.BaseImageSource, vmboot.Profile, Options, bool, *Result, func(string, ...any)) error {
	return errors.New("thv backend is only supported on Linux, Windows, and macOS")
}
