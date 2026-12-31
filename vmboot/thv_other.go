// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux && !windows && !darwin

package vmboot

import (
	"context"
	"errors"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
)

func bootTHV(context.Context, image.Spec, *image.Image, guestbd.BaseImageSource, int, *BootHooks, Profile, Options, bool, func(string, ...any)) (*RunningVM, error) {
	return nil, errors.New("thv backend is only supported on Linux, Windows, and macOS")
}
