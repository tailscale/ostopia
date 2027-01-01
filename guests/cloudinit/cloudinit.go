// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package cloudinit defines the cloud-init-based QEMU guest OS builders
// (Alpine, Amazon Linux, Arch, Debian, Fedora, Rocky Linux 8/9/10, Ubuntu
// Desktop, illumos, FreeBSD, and s390x Linux).
package cloudinit

import "github.com/tailscale/ostopia"

// RegisterAll registers all cloud-init guest OS builders into r.
func RegisterAll(r *ostopia.Registry) {
	r.Register(Alpine())
	r.Register(AlpineARM64())
	r.Register(AmazonLinux2023())
	r.Register(AmazonLinux2023ARM64())
	r.Register(AmazonLinux2027())
	r.Register(AmazonLinux2027ARM64())
	r.Register(Arch())
	r.Register(ArchARM64())
	r.Register(Debian12())
	r.Register(Debian12ARM64())
	r.Register(Debian12_386())
	r.Register(Debian12Softfloat386())
	r.Register(Debian13())
	r.Register(Debian13ARM64())
	r.Register(Debian13RISCV64())
	r.Register(Debian14())
	r.Register(Debian14ARM64())
	r.Register(DebianDesktop12())
	r.Register(DebianDesktop12ARM64())
	r.Register(DebianDesktop13())
	r.Register(DebianDesktop13ARM64())
	r.Register(DebianDesktop14())
	r.Register(DebianDesktop14ARM64())
	r.Register(Fedora())
	r.Register(FedoraARM64())
	r.Register(Gentoo())
	r.Register(GentooARM64())
	r.Register(OpenSUSE161())
	r.Register(OpenSUSE161ARM64())
	r.Register(OpenSUSETumbleweed())
	r.Register(OpenSUSETumbleweedARM64())
	r.Register(Rocky8())
	r.Register(Rocky8ARM64())
	r.Register(Rocky9())
	r.Register(Rocky9ARM64())
	r.Register(Rocky10())
	r.Register(Rocky10ARM64())
	r.Register(UbuntuDesktop2604())
	r.Register(UbuntuDesktop2604ARM64())
	r.Register(UbuntuDesktop2610())
	r.Register(UbuntuDesktop2610ARM64())
	r.Register(Illumos())
	r.Register(FreeBSD())
	r.Register(FreeBSDARM64())
	r.Register(LinuxS390x())
}
