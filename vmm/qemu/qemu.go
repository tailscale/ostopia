// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package qemu exports the pinned QEMU configuration and build recipe used by
// OStopia image builds across architectures (amd64, arm64, s390x).
package qemu

import (
	_ "embed"
	"fmt"
	"os"
	"runtime"
)

// Dockerfile is the embedded Alpine/musl Dockerfile that builds a static QEMU
// release when no cached snapshot is present in S3.
//
//go:embed Dockerfile.qemu
var Dockerfile []byte

const (
	// Version is the pinned QEMU release built and used by CI guests.
	Version = "11.1.4"

	// TarballSHA256 is the SHA-256 of the upstream qemu-<Version>.tar.xz tarball.
	TarballSHA256 = "2ec793f6eb71425797906837e05f7539df2ba580810d5bcfcbb06f2dc9b07458"

	// CPU is the -cpu flag passed to QEMU for x86_64 images.
	CPU = "Skylake-Server-v3"

	// Machine is the -machine flag passed to QEMU for x86_64 images.
	Machine = "type=pc-i440fx-10.2,accel=kvm"

	// WindowsNICMAC is the primary NIC MAC baked into Windows snapshots.
	WindowsNICMAC = "52:54:00:12:34:56"

	// ARM64Binary, ARM64MachineKVM, ARM64MachineTCG, and ARM64CPU are the
	// defaults for arm64 (aarch64) QEMU builds.
	ARM64Binary     = "qemu-system-aarch64"
	ARM64MachineKVM = "type=virt,accel=kvm,gic-version=max"
	ARM64MachineTCG = "type=virt,accel=tcg"
	ARM64CPU        = "max"

	// S390xBinary, S390xMachine, and S390xCPU are the defaults for emulated
	// s390x guests.
	S390xBinary  = "qemu-system-s390x"
	S390xMachine = "type=s390-ccw-virtio-10.2,accel=tcg"
	S390xCPU     = "max"

	// InstallDir is where build machines install the pinned QEMU build.
	InstallDir = "/opt/qemu-" + Version
)

// ResolveBin returns the absolute path to bin inside InstallDir if present,
// or falls back to bin on PATH.
func ResolveBin(bin string) string {
	p := fmt.Sprintf("%s/bin/%s", InstallDir, bin)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return bin
}

// DefaultsForArch returns the QEMU binary, -machine, and -cpu defaults for the
// given GOARCH-style architecture ("amd64", "386", "arm64", "s390x").
func DefaultsForArch(arch string) (binary, machine, cpu string) {
	switch arch {
	case "arm64":
		if runtime.GOARCH == "arm64" {
			return ARM64Binary, ARM64MachineKVM, "host"
		}
		return ARM64Binary, ARM64MachineTCG, ARM64CPU
	case "s390x":
		return S390xBinary, S390xMachine, S390xCPU
	default:
		return "qemu-system-x86_64", Machine, CPU
	}
}
