// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package ubuntu implements OStopia's modular, component-cached Ubuntu Linux
// guest VM image builder.
//
// The core builder produces the Linux kernel, EFI-stub kernel, and Ubuntu
// base rootfs. Callers (such as a repository-specific wrapper in tailscale/corp)
// attach their own policy of components dynamically via [Builder.AddComponent].
package ubuntu

import (
	"embed"

	"github.com/tailscale/ostopia/image"
)

//go:embed assets/*
var assetsFS embed.FS

const (
	// DefaultKernelSeries is the Linux LTS kernel series built for Ubuntu guests.
	DefaultKernelSeries = "6.18"

	// DefaultGoPickGoVersion is the pinned github.com/bradfitz/gopickgo version.
	DefaultGoPickGoVersion = "v0.0.0-20260317144658-83a61f1a87f7"

	// DefaultGoModFSVersion is the pinned github.com/tailscale/gomodfs version.
	DefaultGoModFSVersion = "v0.0.0-20261214230314-71d419dd0a52"

	// DefaultNixVersion is the pinned Nix installer version for Nix components.
	DefaultNixVersion = "2.34.6"

	// DefaultExt4GiB is the default ext4 root filesystem size in GiB.
	DefaultExt4GiB = 80

	// DefaultSwapGiB is the default sparse swap tail size appended after ext4.
	DefaultSwapGiB = 40

	// DefaultTmpfsSize is the default size of the swap-backed /tmp tmpfs mount.
	DefaultTmpfsSize = "40G"

	// GuestUbuntuUID and GuestUbuntuGID are the uid/gid of the guest "ubuntu"
	// user (deliberately not 1000 so builds never depend on the build host UID).
	GuestUbuntuUID = 1234
	GuestUbuntuGID = 1234
)

// Options configures an Ubuntu Linux image [Builder].
type Options struct {
	// Version is the Ubuntu release number (e.g. "24.04" or "26.04").
	Version string

	// Codename is the Ubuntu suite codename passed to debootstrap and the
	// security InRelease lookup (e.g. "noble" or "resolute").
	Codename string

	// Arch is the GOARCH-style target architecture ("amd64" or "arm64").
	Arch string

	// Aliases lists optional short CLI aliases (e.g. "ubuntu", "ubuntu-24.04").
	Aliases []string

	// KernelSeries selects the kernel.org series (defaults to DefaultKernelSeries).
	KernelSeries string

	// KernelVersion, if set, pins a specific kernel patch release instead of
	// resolving the newest patch release of KernelSeries from kernel.org.
	KernelVersion string

	// Ext4GiB is the size of the ext4 root filesystem in GiB (default 80).
	Ext4GiB int

	// SwapGiB is the size of the sparse swap tail appended after the ext4
	// filesystem in GiB (default 40). Set NegativeSwap or DisableSwap to omit.
	SwapGiB     int
	DisableSwap bool

	// TmpfsSize is the size of the /tmp tmpfs mount in /etc/fstab (default "40G").
	// Set DisableTmpfs to omit the /tmp tmpfs mount.
	TmpfsSize    string
	DisableTmpfs bool

	// Hypervisor optionally sets the Manifest.Hypervisor hint (e.g.
	// image.HypervisorFirecracker for legacy consumers). Leave empty for
	// hypervisor-neutral manifests.
	Hypervisor image.Hypervisor

	// EnsureFirecrackerInS3, when true, ensures the pinned Firecracker binary
	// from vmm/firecracker is uploaded to S3 during push.
	EnsureFirecrackerInS3 bool
}

func (o Options) normalized() Options {
	if o.Version == "" {
		o.Version = "24.04"
	}
	if o.Codename == "" {
		switch o.Version {
		case "22.04":
			o.Codename = "jammy"
		case "26.04":
			o.Codename = "resolute"
		default:
			o.Codename = "noble"
		}
	}
	if o.Arch == "" {
		o.Arch = "amd64"
	}
	if o.KernelSeries == "" {
		o.KernelSeries = DefaultKernelSeries
	}
	if o.Ext4GiB <= 0 {
		o.Ext4GiB = DefaultExt4GiB
	}
	if !o.DisableSwap && o.SwapGiB <= 0 {
		o.SwapGiB = DefaultSwapGiB
	}
	if !o.DisableTmpfs && o.TmpfsSize == "" {
		o.TmpfsSize = DefaultTmpfsSize
	}
	return o
}

// ImageSpec returns the canonical [image.Spec] for o.
func (o Options) ImageSpec() image.Spec {
	o = o.normalized()
	return image.Spec{
		OS:      "linux",
		Distro:  "ubuntu",
		Version: o.Version,
		Arch:    o.Arch,
	}
}

// Ubuntu2204AMD64 returns default Options for Ubuntu 22.04 (jammy) on amd64.
func Ubuntu2204AMD64() Options {
	return Options{
		Version:  "22.04",
		Codename: "jammy",
		Arch:     "amd64",
		Aliases:  []string{"ubuntu-22.04", "ubuntu-jammy"},
	}
}

// Ubuntu2204ARM64 returns default Options for Ubuntu 22.04 (jammy) on arm64.
func Ubuntu2204ARM64() Options {
	return Options{
		Version:  "22.04",
		Codename: "jammy",
		Arch:     "arm64",
		Aliases:  []string{"ubuntu-22.04-arm64", "ubuntu-jammy-arm64"},
	}
}

// Ubuntu2404AMD64 returns default Options for Ubuntu 24.04 (noble) on amd64.
func Ubuntu2404AMD64() Options {
	return Options{
		Version:  "24.04",
		Codename: "noble",
		Arch:     "amd64",
		Aliases:  []string{"ubuntu-24.04"},
	}
}

// Ubuntu2404ARM64 returns default Options for Ubuntu 24.04 (noble) on arm64.
func Ubuntu2404ARM64() Options {
	return Options{
		Version:  "24.04",
		Codename: "noble",
		Arch:     "arm64",
		Aliases:  []string{"ubuntu-24.04-arm64"},
	}
}

// Ubuntu2604AMD64 returns default Options for Ubuntu 26.04 (resolute) on amd64.
func Ubuntu2604AMD64() Options {
	return Options{
		Version:  "26.04",
		Codename: "resolute",
		Arch:     "amd64",
		Aliases:  []string{"ubuntu", "ubuntu-26.04", "linux"},
	}
}

// Ubuntu2604ARM64 returns default Options for Ubuntu 26.04 (resolute) on arm64.
func Ubuntu2604ARM64() Options {
	return Options{
		Version:  "26.04",
		Codename: "resolute",
		Arch:     "arm64",
		Aliases:  []string{"ubuntu-26.04-arm64", "ubuntu-arm64"},
	}
}

// KernelConfigFiles returns the embedded base kernel config, shared additions,
// and arch-specific additions for arch ("amd64" or "arm64").
func KernelConfigFiles(arch string) (base, additions, archAdditions []byte, err error) {
	base, err = assetsFS.ReadFile("assets/kernel-config-" + arch)
	if err != nil {
		return nil, nil, nil, err
	}
	additions, err = assetsFS.ReadFile("assets/kernel-config-additions")
	if err != nil {
		return nil, nil, nil, err
	}
	archAdditions, err = assetsFS.ReadFile("assets/kernel-config-additions-" + arch)
	if err != nil {
		return nil, nil, nil, err
	}
	return base, additions, archAdditions, nil
}
