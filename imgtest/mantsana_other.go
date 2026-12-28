// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !(darwin && arm64)

package imgtest

import (
	"context"
	"errors"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/tb/guestbd"
)

func runMantsana(context.Context, *image.Image, string, guestbd.BaseImageSource, vmboot.Profile, Options, *Result, func(string, ...any)) error {
	return errors.New("mantsana backend is only supported on macOS Apple Silicon (darwin/arm64)")
}
