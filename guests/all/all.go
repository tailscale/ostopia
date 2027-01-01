// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package all registers all built-in OStopia VM image builders into an
// [*ostopia.Registry].
//
// Callers that want to attach repository-specific components (such as Nix,
// Terraform, pnpm, or CLI tool caches) to the Ubuntu builders pass a
// CustomizeUbuntu callback to [RegisterAll] or [NewRegistry].
package all

import (
	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/guests/aix"
	"github.com/tailscale/ostopia/guests/android"
	"github.com/tailscale/ostopia/guests/chimera"
	"github.com/tailscale/ostopia/guests/cloudinit"
	"github.com/tailscale/ostopia/guests/dragonfly"
	"github.com/tailscale/ostopia/guests/flatcar"
	"github.com/tailscale/ostopia/guests/freedos"
	"github.com/tailscale/ostopia/guests/fuchsia"
	"github.com/tailscale/ostopia/guests/guix"
	"github.com/tailscale/ostopia/guests/haiku"
	"github.com/tailscale/ostopia/guests/hurd"
	"github.com/tailscale/ostopia/guests/inferno"
	"github.com/tailscale/ostopia/guests/macos"
	"github.com/tailscale/ostopia/guests/netbsd"
	"github.com/tailscale/ostopia/guests/ninefront"
	"github.com/tailscale/ostopia/guests/nixos"
	"github.com/tailscale/ostopia/guests/nuttx"
	"github.com/tailscale/ostopia/guests/openbsd"
	"github.com/tailscale/ostopia/guests/openwrt"
	"github.com/tailscale/ostopia/guests/opnsense"
	"github.com/tailscale/ostopia/guests/plan9"
	"github.com/tailscale/ostopia/guests/reactos"
	"github.com/tailscale/ostopia/guests/redox"
	"github.com/tailscale/ostopia/guests/serenity"
	"github.com/tailscale/ostopia/guests/ubuntu"
	"github.com/tailscale/ostopia/guests/void"
	"github.com/tailscale/ostopia/guests/windows"
	"github.com/tailscale/ostopia/guests/xnulinux"
)

// Options customizes how [RegisterAll] constructs built-in builders.
type Options struct {
	// CustomizeUbuntu, if non-nil, is called for every Ubuntu builder after
	// default generic components are registered so callers can attach their
	// own component policy via ub.AddComponent(...).
	CustomizeUbuntu func(ub *ubuntu.Builder)

	// BareUbuntu, when true, constructs Ubuntu builders with [ubuntu.New]
	// (no default components) instead of [ubuntu.NewDefault], giving
	// CustomizeUbuntu full control over every component.
	BareUbuntu bool

	// AIX configures the caller-supplied base image source for the AIX 7.3
	// (ppc64) builder.
	AIX aix.Options
}

// RegisterAll registers all built-in OStopia builders into r.
func RegisterAll(r *ostopia.Registry, opts *Options) {
	var o Options
	if opts != nil {
		o = *opts
	}
	for _, uo := range []ubuntu.Options{
		ubuntu.Ubuntu2204AMD64(),
		ubuntu.Ubuntu2204ARM64(),
		ubuntu.Ubuntu2404AMD64(),
		ubuntu.Ubuntu2404ARM64(),
		ubuntu.Ubuntu2604AMD64(),
		ubuntu.Ubuntu2604ARM64(),
	} {
		var ub *ubuntu.Builder
		if o.BareUbuntu {
			ub = ubuntu.New(uo)
		} else {
			ub = ubuntu.NewDefault(uo)
		}
		if o.CustomizeUbuntu != nil {
			o.CustomizeUbuntu(ub)
		}
		r.Register(ub)
	}

	r.Register(windows.New2022())
	r.Register(windows.New2025())
	r.Register(windows.New10Client())
	r.Register(windows.New11ClientAMD64())
	r.Register(windows.New11Client())
	r.Register(windows.New11LTSC())
	r.Register(macos.NewSequoia())
	r.Register(macos.NewTahoe())
	r.Register(macos.NewGoldenGate())
	cloudinit.RegisterAll(r)
	r.Register(openbsd.New())
	r.Register(openbsd.NewARM64())
	r.Register(opnsense.New())
	r.Register(dragonfly.New())
	r.Register(netbsd.New())
	r.Register(netbsd.NewARM64())
	r.Register(nixos.New())
	r.Register(nixos.NewARM64())
	r.Register(guix.New())
	r.Register(guix.NewARM64())
	r.Register(void.New())
	r.Register(void.NewARM64())
	r.Register(void.NewMusl())
	r.Register(void.NewMuslARM64())
	r.Register(chimera.New())
	r.Register(chimera.NewARM64())
	r.Register(flatcar.New())
	r.Register(flatcar.NewARM64())
	r.Register(openwrt.New())
	r.Register(openwrt.NewARM64())
	r.Register(plan9.New())
	r.Register(ninefront.New())
	r.Register(ninefront.NewARM64())
	r.Register(haiku.New())
	r.Register(hurd.New())
	r.Register(inferno.New())
	r.Register(nuttx.New())
	r.Register(aix.NewWithOptions(o.AIX))
	r.Register(android.New())
	r.Register(android.NewAOSP81())
	r.Register(android.NewAOSP81ARM64())
	r.Register(android.NewAOSP11())
	r.Register(android.NewAOSP11ARM64())
	r.Register(android.NewAOSP12())
	r.Register(android.NewAOSP12ARM64())
	r.Register(android.NewAOSP13())
	r.Register(android.NewAOSP13ARM64())
	r.Register(android.NewAOSP14())
	r.Register(android.NewAOSP14ARM64())
	r.Register(android.NewAOSP15())
	r.Register(android.NewAOSP15ARM64())
	r.Register(android.NewAOSP16())
	r.Register(android.NewAOSP16ARM64())
	r.Register(android.NewAOSP17())
	r.Register(android.NewAOSP17ARM64())
	r.Register(freedos.New())
	r.Register(fuchsia.New())
	r.Register(fuchsia.NewARM64())
	r.Register(reactos.New())
	r.Register(reactos.NewAMD64())
	r.Register(redox.New())
	r.Register(redox.NewDesktop())
	r.Register(serenity.New())
	r.Register(xnulinux.New())
}

// NewRegistry returns a new [*ostopia.Registry] populated with all built-in
// OStopia builders.
func NewRegistry(opts *Options) *ostopia.Registry {
	r := ostopia.NewRegistry()
	RegisterAll(r, opts)
	return r
}
