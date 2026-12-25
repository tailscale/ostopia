// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package firecracker exports the pinned upstream Firecracker VMM release
// constants independently of any particular guest OS builder.
package firecracker

const (
	// Version is the pinned Firecracker release, without the "v" prefix.
	Version = "1.18.0"

	// SHA256 is the lowercase hex SHA-256 of the firecracker x86_64 binary.
	SHA256 = "b33f46cd6d88834cf6a4f8d184f08f219809c636236bffd286d233a60602a2ba"

	// S3Key is the key of the firecracker binary in the image bucket.
	S3Key = "firecracker/" + Version + "/firecracker"

	// ReleaseURL is the upstream x86_64 Firecracker release tarball URL.
	ReleaseURL = "https://github.com/firecracker-microvm/firecracker/releases/download/v" + Version + "/firecracker-v" + Version + "-x86_64.tgz"

	// TarballBinaryPath is the path of the binary inside the release tarball.
	TarballBinaryPath = "release-v" + Version + "-x86_64/firecracker-v" + Version + "-x86_64"
)
