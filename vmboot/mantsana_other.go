// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !(darwin && arm64)

package vmboot

import (
	"context"
	"errors"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
)

func bootMantsana(context.Context, image.Spec, *image.Image, guestbd.BaseImageSource, int, *BootHooks, Profile, Options, func(string, ...any)) (*RunningVM, error) {
	return nil, errors.New("mantsana backend is only supported on macOS Apple Silicon (darwin/arm64)")
}
