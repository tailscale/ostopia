// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !(darwin && arm64)

package macos

import (
	"context"
	"fmt"

	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
)

func provisionMacOS(_ context.Context, _ *buildy.TargetContext, spec image.Spec, _, _ string) error {
	return fmt.Errorf("provisioning %s requires an Apple Silicon Mac (darwin/arm64); pass --extra=skip-provision=true to package the pulled Tart OCI image without booting it", spec.ID())
}
