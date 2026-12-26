// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux

package imgtest

import (
	"context"
	"errors"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
)

func runFirecracker(context.Context, *image.Image, Profile, Options, *Result, func(string, ...any)) error {
	return errors.New("firecracker backend is only supported on Linux")
}

func runTHV(context.Context, *image.Image, string, guestbd.BaseImageSource, Profile, Options, bool, *Result, func(string, ...any)) error {
	return errors.New("thv backend is only supported on Linux")
}

func bootTHV(context.Context, image.Spec, *image.Image, guestbd.BaseImageSource, int, *BootHooks, Profile, Options, bool, func(string, ...any)) (*RunningVM, error) {
	return nil, errors.New("thv backend is only supported on Linux")
}
