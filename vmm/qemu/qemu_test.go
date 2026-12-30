// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package qemu

import "testing"

func TestBootDefaultsFor(t *testing.T) {
	cases := []struct {
		name        string
		hostOS      string
		hostArch    string
		hasKVM      bool
		guestArch   string
		wantBin     string
		wantMachine string
		wantCPU     string
	}{
		{"linux-amd64-kvm", "linux", "amd64", true, "amd64", "qemu-system-x86_64", "type=pc,accel=kvm", CPU},
		{"linux-amd64-nokvm", "linux", "amd64", false, "amd64", "qemu-system-x86_64", "type=pc,accel=tcg", "max"},
		{"linux-arm64-kvm", "linux", "arm64", true, "arm64", ARM64Binary, ARM64MachineKVM, "host"},
		{"linux-arm64-nokvm", "linux", "arm64", false, "arm64", ARM64Binary, ARM64MachineTCG, ARM64CPU},
		{"darwin-arm64-native", "darwin", "arm64", false, "arm64", ARM64Binary, ARM64MachineHVF, "host"},
		{"darwin-arm64-x86-tcg", "darwin", "arm64", false, "amd64", "qemu-system-x86_64", "type=pc,accel=tcg", "max"},
		{"darwin-arm64-386-tcg", "darwin", "arm64", false, "386", "qemu-system-x86_64", "type=pc,accel=tcg", "max"},
		{"darwin-amd64-hvf", "darwin", "amd64", false, "amd64", "qemu-system-x86_64", "type=pc,accel=hvf", "host"},
		{"darwin-arm64-s390x-tcg", "darwin", "arm64", false, "s390x", S390xBinary, "type=s390-ccw-virtio,accel=tcg", S390xCPU},
		{"linux-amd64-riscv64-tcg", "linux", "amd64", true, "riscv64", RISCV64Binary, RISCV64MachineTCG, RISCV64CPU},
		{"linux-riscv64-kvm", "linux", "riscv64", true, "riscv64", RISCV64Binary, RISCV64MachineKVM, "host"},
		{"darwin-arm64-riscv64-tcg", "darwin", "arm64", false, "riscv64", RISCV64Binary, RISCV64MachineTCG, RISCV64CPU},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin, mach, cpu := bootDefaultsFor(tc.hostOS, tc.hostArch, tc.hasKVM, tc.guestArch)
			if bin != tc.wantBin || mach != tc.wantMachine || cpu != tc.wantCPU {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", bin, mach, cpu, tc.wantBin, tc.wantMachine, tc.wantCPU)
			}
		})
	}
}

func TestForceTCG(t *testing.T) {
	t.Setenv("OSTOPIA_QEMU_TCG", "")
	if ForceTCG() {
		t.Fatal("ForceTCG() = true with empty env, want false")
	}
	t.Setenv("OSTOPIA_QEMU_TCG", "1")
	if !ForceTCG() {
		t.Fatal("ForceTCG() = false with OSTOPIA_QEMU_TCG=1, want true")
	}
	if hasOpenableKVM() {
		t.Fatal("hasOpenableKVM() = true with OSTOPIA_QEMU_TCG=1, want false")
	}
}
