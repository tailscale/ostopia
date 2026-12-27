// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package image

import (
	"fmt"
	"strings"
)

// Hypervisor identifies the VMM that runs a guest VM image.
type Hypervisor string

const (
	HypervisorFirecracker Hypervisor = "firecracker"
	HypervisorQEMU        Hypervisor = "qemu"
	HypervisorTart        Hypervisor = "tart"
)

// Spec is the structured identity of a guest OS image.
// Its canonical hyphenated label has the form:
//
//	<os>[-<distro>][-<version>]-<arch>
//
// Examples:
//   - linux-ubuntu-24.04-amd64
//   - linux-ubuntu-26.04-arm64
//   - linux-alpine-3.25-amd64
//   - windows-server-2022-amd64
//   - freebsd-15.0-amd64
//   - plan9-9legacy-386
//   - plan9-9front-amd64
type Spec struct {
	// OS is the operating system family (e.g. "linux", "windows", "freebsd",
	// "openbsd", "illumos", "plan9", "android", "haiku", "hurd").
	OS string `json:"os"`

	// Distro is the distribution or variant within OS, if applicable (e.g.
	// "ubuntu", "alpine", "fedora", "rocky", "nixos", "void", "openwrt",
	// "server", "omnios", "9legacy", "9front", "blissos", "debian").
	Distro string `json:"distro,omitzero"`

	// Version is the OS or distro release version (e.g. "24.04", "26.04",
	// "3.25", "45", "8", "2022", "2025", "15.0", "8.0", "rolling").
	Version string `json:"os_version,omitzero"`

	// Arch is the GOARCH-style target CPU architecture ("amd64", "arm64",
	// "s390x", "386").
	Arch string `json:"arch"`
}

// ID returns the canonical hyphenated label for s.
func (s Spec) ID() string {
	var parts []string
	if s.OS != "" {
		parts = append(parts, s.OS)
	}
	if s.Distro != "" {
		parts = append(parts, s.Distro)
	}
	if s.Version != "" {
		parts = append(parts, s.Version)
	}
	if s.Arch != "" {
		parts = append(parts, s.Arch)
	}
	return strings.Join(parts, "-")
}

// String returns s.ID().
func (s Spec) String() string { return s.ID() }

// Valid reports whether s has at least an OS and a recognized Arch.
func (s Spec) Valid() bool {
	if s.OS == "" || !ValidArch(s.Arch) {
		return false
	}
	return true
}

// ValidArch reports whether arch is a known GOARCH-style architecture label.
func ValidArch(arch string) bool {
	switch arch {
	case "amd64", "arm64", "s390x", "ppc64", "386", "riscv64":
		return true
	}
	return false
}

// Filter specifies optional criteria for matching image Specs.
// Empty fields match any value.
type Filter struct {
	OS      string
	Distro  string
	Version string
	Arch    string
}

// Matches reports whether s satisfies every non-empty field of f.
func (s Spec) Matches(f Filter) bool {
	if f.OS != "" && s.OS != f.OS {
		return false
	}
	if f.Distro != "" && s.Distro != f.Distro {
		return false
	}
	if f.Version != "" && s.Version != f.Version {
		return false
	}
	if f.Arch != "" && s.Arch != f.Arch {
		return false
	}
	return true
}

// ParseSpec parses a canonical hyphenated label of the form
// "<os>[-<distro>][-<version>]-<arch>".
//
// Two-part labels ("<os>-<arch>") set OS and Arch.
// Three-part labels ("<os>-<version>-<arch>" or "<os>-<distro>-<arch>") set
// Version when the middle segment looks like a release version (starts with a
// digit or "r" followed by a digit, or equals "rolling"), otherwise Distro.
// Four-part labels ("<os>-<distro>-<version>-<arch>") populate all four fields.
// Five-part labels with a hyphenated distro variant (such as
// "linux-debian-desktop-13-amd64" or "linux-ubuntu-desktop-26.04-amd64") are
// accepted when the penultimate segment looks like a release version.
func ParseSpec(id string) (Spec, error) {
	parts := strings.Split(id, "-")
	if len(parts) < 2 || len(parts) > 5 {
		return Spec{}, fmt.Errorf("invalid image spec %q (want <os>[-<distro>][-<version>]-<arch>)", id)
	}
	arch := parts[len(parts)-1]
	if !ValidArch(arch) {
		return Spec{}, fmt.Errorf("invalid arch %q in image spec %q", arch, id)
	}
	osName := parts[0]
	if osName == "" {
		return Spec{}, fmt.Errorf("empty OS in image spec %q", id)
	}
	s := Spec{OS: osName, Arch: arch}
	switch len(parts) {
	case 2:
	case 3:
		mid := parts[1]
		if looksLikeVersion(mid) {
			s.Version = mid
		} else {
			s.Distro = mid
		}
	case 4:
		s.Distro = parts[1]
		s.Version = parts[2]
	case 5:
		if !looksLikeVersion(parts[3]) {
			return Spec{}, fmt.Errorf("invalid image spec %q (want <os>[-<distro>][-<version>]-<arch>)", id)
		}
		s.Distro = parts[1] + "-" + parts[2]
		s.Version = parts[3]
	}
	return s, nil
}

func looksLikeVersion(s string) bool {
	if s == "" {
		return false
	}
	if s == "rolling" {
		return true
	}
	if len(s) > 1 && s[0] == 'r' && s[1] >= '0' && s[1] <= '9' {
		return true
	}
	// Numeric dotted version like "24.04", "15.0", "8", "2025".
	// Distro names starting with a digit (such as "9legacy" or "9front") have
	// letters and are treated as Distro, not Version.
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return s[0] >= '0' && s[0] <= '9'
}
