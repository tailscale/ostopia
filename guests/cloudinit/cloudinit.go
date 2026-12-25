// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package cloudinit defines the cloud-init-based QEMU guest OS builders
// (Alpine, Arch, Fedora, Rocky Linux 8, illumos, FreeBSD, and s390x Linux).
package cloudinit

import "github.com/tailscale/ostopia"

// RegisterAll registers all cloud-init guest OS builders into r.
func RegisterAll(r *ostopia.Registry) {
	r.Register(Alpine())
	r.Register(Arch())
	r.Register(Fedora())
	r.Register(Rocky8())
	r.Register(Illumos())
	r.Register(FreeBSD())
	r.Register(LinuxS390x())
}
