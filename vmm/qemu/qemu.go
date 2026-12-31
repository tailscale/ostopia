// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package qemu exports the pinned QEMU configuration and build recipe used by
// OStopia image builds across architectures (amd64, arm64, s390x).
package qemu

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Dockerfile is the embedded Alpine/musl Dockerfile that builds a static QEMU
// release when no cached snapshot is present in S3.
//
//go:embed Dockerfile.qemu
var Dockerfile []byte

// AIX73Patch is the embedded GPL-2.0-or-later QEMU patch adding opt-in sPAPR
// and vSCSI compatibility for IBM AIX 7.3 on qemu-system-ppc64.
//
//go:embed aix73-pseries.patch
var AIX73Patch []byte

const (
	// Version is the pinned QEMU release built for Buildkite CI, Windows
	// migration snapshots, and patched AIX pseries guests.
	Version = "11.1.4"

	// MinSystemVersion is the minimum system QEMU version accepted by
	// [ostopia.EnsureQEMU] outside Buildkite for non-snapshot guests (matching
	// the pc-i440fx-10.2 and s390-ccw-virtio-10.2 machine types).
	MinSystemVersion = "10.2"

	// TarballSHA256 is the SHA-256 of the upstream qemu-<Version>.tar.xz tarball.
	TarballSHA256 = "2ec793f6eb71425797906837e05f7539df2ba580810d5bcfcbb06f2dc9b07458"

	// CPU is the -cpu flag passed to QEMU for x86_64 images.
	CPU = "Skylake-Server-v3"

	// Machine is the -machine flag passed to QEMU for x86_64 images.
	Machine = "type=pc-i440fx-10.2,accel=kvm"

	// WindowsNICMAC is the primary NIC MAC baked into Windows snapshots.
	WindowsNICMAC = "52:54:00:12:34:56"

	// ARM64Binary, ARM64MachineKVM, ARM64MachineHVF, ARM64MachineTCG, and
	// ARM64CPU are the defaults for arm64 (aarch64) QEMU guests.
	// neoverse-n1 implements ARMv8.2-A (including LSE atomics required by Amazon
	// Linux 2023 and 2027 arm64) without SVE or SME (avoiding kernel traps in
	// guests such as OpenBSD 8.0).
	ARM64Binary     = "qemu-system-aarch64"
	ARM64MachineKVM = "type=virt,accel=kvm,gic-version=max"
	ARM64MachineHVF = "type=virt,accel=hvf,gic-version=max"
	ARM64MachineTCG = "type=virt,accel=tcg"
	ARM64CPU        = "neoverse-n1"

	// RISCV64Binary, RISCV64MachineKVM, RISCV64MachineTCG, and RISCV64CPU are
	// the defaults for riscv64 QEMU guests. Setting acpi=off passes QEMU's
	// device tree to EDK2 and Linux instead of incomplete RISC-V ACPI tables.
	RISCV64Binary     = "qemu-system-riscv64"
	RISCV64MachineKVM = "type=virt,accel=kvm,acpi=off"
	RISCV64MachineTCG = "type=virt,accel=tcg,acpi=off"
	RISCV64CPU        = "rv64"

	// S390xBinary, S390xMachine, and S390xCPU are the defaults for emulated
	// s390x guests.
	S390xBinary  = "qemu-system-s390x"
	S390xMachine = "type=s390-ccw-virtio-10.2,accel=tcg"
	S390xCPU     = "max"

	// PPC64Binary, PPC64Machine, PPC64CPU, and AIX73VSCSIID are the defaults for
	// emulated big-endian ppc64 AIX 7.3 guests using the patched pseries machine.
	PPC64Binary  = "qemu-system-ppc64"
	PPC64Machine = "pseries,aix-compat=on,aix-papr=on,ic-mode=xics,cap-cfpc=broken,cap-sbbc=broken,cap-ibs=broken,cap-ccf-assist=off"
	PPC64CPU     = "POWER9"
	AIX73VSCSIID = "qemu-aix73-rootvg"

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

// DefaultsForArch returns the QEMU binary, -machine, and -cpu defaults for
// image builds targeting the given GOARCH-style architecture ("amd64", "386",
// "arm64", "s390x", "ppc64").
func DefaultsForArch(arch string) (binary, machine, cpu string) {
	switch arch {
	case "arm64":
		if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" && hasOpenableKVM() {
			return ARM64Binary, ARM64MachineKVM, "host"
		}
		if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
			return ARM64Binary, ARM64MachineHVF, "host"
		}
		return ARM64Binary, ARM64MachineTCG, ARM64CPU
	case "riscv64":
		if runtime.GOOS == "linux" && runtime.GOARCH == "riscv64" && hasOpenableKVM() {
			return RISCV64Binary, RISCV64MachineKVM, "host"
		}
		return RISCV64Binary, RISCV64MachineTCG, RISCV64CPU
	case "s390x":
		return S390xBinary, S390xMachine, S390xCPU
	case "ppc64":
		return PPC64Binary, PPC64Machine, PPC64CPU
	default:
		return "qemu-system-x86_64", Machine, CPU
	}
}

// BootDefaultsForArch returns portable QEMU binary, -machine, and -cpu flags
// for booting or smoke-testing an image on the current host OS and architecture
// (Linux KVM, macOS Hypervisor.framework, or QEMU TCG emulation when needed).
//
// Unlike [DefaultsForArch], it uses unversioned machine types (such as
// "type=pc" and "type=s390-ccw-virtio") so any recent system or Homebrew QEMU
// release works without requiring an exact pinned QEMU version.
func BootDefaultsForArch(arch string) (binary, machine, cpu string) {
	return bootDefaultsFor(runtime.GOOS, runtime.GOARCH, hasOpenableKVM(), arch)
}

func bootDefaultsFor(hostOS, hostArch string, hasKVM bool, guestArch string) (binary, machine, cpu string) {
	switch guestArch {
	case "arm64":
		if hostOS == "linux" && hostArch == "arm64" && hasKVM {
			return ARM64Binary, ARM64MachineKVM, "host"
		}
		if hostOS == "darwin" && hostArch == "arm64" {
			return ARM64Binary, ARM64MachineHVF, "host"
		}
		return ARM64Binary, ARM64MachineTCG, ARM64CPU
	case "riscv64":
		if hostOS == "linux" && hostArch == "riscv64" && hasKVM {
			return RISCV64Binary, RISCV64MachineKVM, "host"
		}
		return RISCV64Binary, RISCV64MachineTCG, RISCV64CPU
	case "s390x":
		return S390xBinary, "type=s390-ccw-virtio,accel=tcg", S390xCPU
	case "ppc64":
		return PPC64Binary, PPC64Machine, PPC64CPU
	default:
		// amd64 / 386
		if hostOS == "linux" && (hostArch == "amd64" || hostArch == "386") && hasKVM {
			return "qemu-system-x86_64", "type=pc,accel=kvm", CPU
		}
		if hostOS == "darwin" && hostArch == "amd64" {
			return "qemu-system-x86_64", "type=pc,accel=hvf", "host"
		}
		return "qemu-system-x86_64", "type=pc,accel=tcg", "max"
	}
}

// ForceTCG reports whether the caller explicitly disabled KVM acceleration via
// OSTOPIA_QEMU_TCG=1 in favor of QEMU TCG software emulation.
func ForceTCG() bool {
	return os.Getenv("OSTOPIA_QEMU_TCG") == "1"
}

func hasOpenableKVM() bool {
	if runtime.GOOS != "linux" || ForceTCG() {
		return false
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// FindAMD64Firmware returns the path to an x86_64 OVMF UEFI firmware image
// suitable for passing via qemu-system-x86_64 pflash, or "" if none is installed.
func FindAMD64Firmware() string {
	candidates := []string{
		"/usr/share/OVMF/OVMF_CODE_4M.fd",
		"/usr/share/OVMF/OVMF_CODE.fd",
		"/usr/share/ovmf/OVMF.fd",
		"/usr/share/edk2/x64/OVMF_CODE.4m.fd",
		"/usr/share/edk2/ovmf/OVMF_CODE.fd",
		"/usr/share/qemu/OVMF.fd",
		filepath.Join(InstallDir, "share", "qemu", "edk2-x86_64-code.fd"),
		"/opt/homebrew/share/qemu/edk2-x86_64-code.fd",
		"/usr/local/share/qemu/edk2-x86_64-code.fd",
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// FindARM64Firmware returns the path to an AArch64 UEFI firmware image
// (such as edk2-aarch64-code.fd or AAVMF_CODE.fd) suitable for passing via
// qemu-system-aarch64 -bios, or "" if none is installed.
func FindARM64Firmware() string {
	candidates := []string{
		filepath.Join(InstallDir, "share", "qemu", "edk2-aarch64-code.fd"),
	}
	if binPath, err := exec.LookPath(ResolveBin(ARM64Binary)); err == nil {
		if realBin, err := filepath.EvalSymlinks(binPath); err == nil {
			binPath = realBin
		}
		share := filepath.Join(filepath.Dir(binPath), "..", "share", "qemu")
		candidates = append(candidates,
			filepath.Join(share, "edk2-aarch64-code.fd"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/share/qemu/edk2-aarch64-code.fd",
		"/usr/local/share/qemu/edk2-aarch64-code.fd",
		"/usr/share/AAVMF/AAVMF_CODE.fd",
		"/usr/share/qemu/edk2-aarch64-code.fd",
		"/usr/share/edk2/aarch64/QEMU_EFI.fd",
		"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd",
	)
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// FindRISCV64Firmware returns the paths to a RISC-V 64-bit EDK2 UEFI code and
// variable-store firmware pair suitable for passing via qemu-system-riscv64
// pflash drives, or ("", "") if none is installed.
func FindRISCV64Firmware() (code, vars string) {
	type pair struct{ code, vars string }
	candidates := []pair{
		{
			filepath.Join(InstallDir, "share", "qemu", "edk2-riscv64-code.fd"),
			filepath.Join(InstallDir, "share", "qemu", "edk2-riscv64-vars.fd"),
		},
		{
			filepath.Join(InstallDir, "share", "qemu", "edk2-riscv-code.fd"),
			filepath.Join(InstallDir, "share", "qemu", "edk2-riscv-vars.fd"),
		},
	}
	if binPath, err := exec.LookPath(ResolveBin(RISCV64Binary)); err == nil {
		if realBin, err := filepath.EvalSymlinks(binPath); err == nil {
			binPath = realBin
		}
		share := filepath.Join(filepath.Dir(binPath), "..", "share", "qemu")
		candidates = append(candidates,
			pair{
				filepath.Join(share, "edk2-riscv64-code.fd"),
				filepath.Join(share, "edk2-riscv64-vars.fd"),
			},
			pair{
				filepath.Join(share, "edk2-riscv-code.fd"),
				filepath.Join(share, "edk2-riscv-vars.fd"),
			},
		)
	}
	candidates = append(candidates,
		pair{"/opt/homebrew/share/qemu/edk2-riscv64-code.fd", "/opt/homebrew/share/qemu/edk2-riscv64-vars.fd"},
		pair{"/opt/homebrew/share/qemu/edk2-riscv-code.fd", "/opt/homebrew/share/qemu/edk2-riscv-vars.fd"},
		pair{"/usr/local/share/qemu/edk2-riscv64-code.fd", "/usr/local/share/qemu/edk2-riscv64-vars.fd"},
		pair{"/usr/local/share/qemu/edk2-riscv-code.fd", "/usr/local/share/qemu/edk2-riscv-vars.fd"},
		pair{"/usr/share/qemu-efi-riscv64/RISCV_VIRT_CODE.fd", "/usr/share/qemu-efi-riscv64/RISCV_VIRT_VARS.fd"},
		pair{"/usr/share/edk2/riscv/RISCV_VIRT_CODE.fd", "/usr/share/edk2/riscv/RISCV_VIRT_VARS.fd"},
		pair{"/usr/share/qemu/edk2-riscv64-code.fd", "/usr/share/qemu/edk2-riscv64-vars.fd"},
		pair{"/usr/share/qemu/edk2-riscv-code.fd", "/usr/share/qemu/edk2-riscv-vars.fd"},
	)
	for _, c := range candidates {
		st1, err1 := os.Stat(c.code)
		st2, err2 := os.Stat(c.vars)
		if err1 == nil && !st1.IsDir() && err2 == nil && !st2.IsDir() {
			return c.code, c.vars
		}
	}
	return "", ""
}

// InstallHint returns a human-readable, OS-specific command to install QEMU.
func InstallHint(bin string) string {
	switch runtime.GOOS {
	case "darwin":
		return fmt.Sprintf("%s not found on PATH; install QEMU on macOS with: brew install qemu", bin)
	case "linux":
		return fmt.Sprintf("%s not found on PATH; install QEMU (e.g. sudo apt-get install qemu-system-x86 qemu-system-arm qemu-system-riscv qemu-system-s390x qemu-efi-aarch64 qemu-efi-riscv64 qemu-utils)", bin)
	default:
		return fmt.Sprintf("%s not found on PATH; install QEMU and ensure it is on PATH", bin)
	}
}
