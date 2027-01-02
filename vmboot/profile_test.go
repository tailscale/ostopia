// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tailscale/ostopia/guests/all"
	"github.com/tailscale/ostopia/image"
)

func TestEveryRegisteredGuestHasProfile(t *testing.T) {
	reg := all.NewRegistry(nil)
	for _, id := range reg.IDs() {
		b := reg.Lookup(id)
		prof, ok := ProfileFor(b.Spec())
		if !ok {
			t.Errorf("missing vmboot.Profile for registered image %q", id)
			continue
		}
		if !prof.NoSSH && prof.SSHUser == "" {
			t.Errorf("profile for %q has empty SSHUser", id)
		}
		if len(prof.Backends) == 0 {
			t.Errorf("profile for %q has no supported backends", id)
		}
		if !prof.NoSSH && len(prof.SmokeCmds) == 0 {
			t.Errorf("profile for %q has no smoke commands", id)
		}
		if prof.NitroSandbox && prof.NitroSandboxError != "" {
			t.Errorf("profile for %q sets both NitroSandbox=true and NitroSandboxError=%q", id, prof.NitroSandboxError)
		}
		if !prof.NitroSandbox && prof.NitroSandboxError == "" {
			t.Errorf("profile for %q has NitroSandbox=false without an explicit NitroSandboxError", id)
		}
	}
}

func TestParseBackend(t *testing.T) {
	for _, b := range AllBackends {
		got, err := ParseBackend(string(b))
		if err != nil || got != b {
			t.Fatalf("ParseBackend(%q) = (%q, %v)", b, got, err)
		}
	}
	if _, err := ParseBackend("bogus"); err == nil {
		t.Fatal("expected error for unknown backend")
	}
	for _, alias := range []string{"thv", "thv-whpx", "thv-hvf", "thv-vz"} {
		got, err := ParseBackend(alias)
		if err != nil || got != BackendTHVKVM {
			t.Errorf("ParseBackend(%q) = (%q, %v), want %q", alias, got, err, BackendTHVKVM)
		}
	}
}

func TestBuildTHVArgsNestedAndOverrides(t *testing.T) {
	fwDir := t.TempDir()
	spec := image.Spec{OS: "windows", Distro: "client", Version: "11", Arch: "arm64"}
	prof, ok := ProfileFor(spec)
	if !ok {
		t.Fatalf("ProfileFor(%s) = false", spec)
	}
	img := &image.Image{Disk: "/tmp/disk.qcow2"}

	fwPath := filepath.Join(fwDir, "CLOUDHV_EFI.fd")
	if err := os.WriteFile(fwPath, []byte("fw"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default (empty FirmwareDir) must pass --firmware uefi to use thv's
	// embedded UEFI firmware rather than scanning ~/.cache/thv/.
	defaultArgs := buildTHVArgsForOS("darwin", spec, img, prof, Options{
		CPUs:   8,
		RAMMB:  16384,
		Nested: true,
		GUI:    true,
	}, false, prof.THVKVMBoot, "/tmp/nbd.sock", "fd:3", "/tmp/ser.log", "gui=on")
	if i := slices.Index(defaultArgs, "--firmware"); i < 0 || i+1 >= len(defaultArgs) || defaultArgs[i+1] != "uefi" {
		t.Errorf("default --firmware = %v, want %q", defaultArgs, "uefi")
	}

	opts := Options{
		FirmwareDir: fwDir,
		CPUs:        8,
		RAMMB:       16384,
		Nested:      true,
		GUI:         true,
	}
	args := buildTHVArgsForOS("darwin", spec, img, prof, opts, false, prof.THVKVMBoot, "/tmp/nbd.sock", "fd:3", "/tmp/ser.log", "gui=on")
	if args == nil {
		t.Fatal("buildTHVArgsForOS returned nil")
	}
	checkArg := func(flag, want string) {
		t.Helper()
		i := slices.Index(args, flag)
		if i < 0 || i+1 >= len(args) || args[i+1] != want {
			t.Errorf("%s = %v, want %q", flag, args, want)
		}
	}
	checkArg("--cpus", "boot=8,kvm_hyperv=on,nested=on")
	checkArg("--memory", "size=16384M")
	checkArg("--display", "gui=on,width=1280,height=800")
	checkArg("--firmware", fwPath)

	// Linux arm64 --nested must NOT pass kvm_hyperv=on so ID registers stay unclamped.
	linSpec := image.Spec{OS: "linux", Distro: "debian", Version: "13", Arch: "arm64"}
	linProf, ok := ProfileFor(linSpec)
	if !ok {
		t.Fatalf("ProfileFor(%s) = false", linSpec)
	}
	linArgs := buildTHVArgsForOS("darwin", linSpec, img, linProf, Options{CPUs: 8, RAMMB: 16384, Nested: true}, false, linProf.THVKVMBoot, "/tmp/nbd.sock", "fd:3", "/tmp/ser.log", "")
	if i := slices.Index(linArgs, "--cpus"); i < 0 || i+1 >= len(linArgs) || linArgs[i+1] != "boot=8,nested=on" {
		t.Errorf("linux arm64 --nested --cpus = %v, want %q", linArgs, "boot=8,nested=on")
	}
}

func TestProfileExpectedBootConfig(t *testing.T) {
	tests := []struct {
		id             string
		wantDiskSpec   string
		wantQEMUBoot   BootMode
		wantQEMUCPU    string
		wantTHVKVM     BootMode
		wantTHVNitro   BootMode
		wantDisableCET bool
		wantDisableSSE bool
		wantKArgSub    string
		wantNoKArgSub  string
	}{
		{
			id:            "linux-debian-12-386",
			wantDiskSpec:  "linux-debian-12-386",
			wantQEMUBoot:  BootDirectKernel,
			wantTHVKVM:    BootDirectKernel,
			wantTHVNitro:  BootDirectKernel,
			wantKArgSub:   "no_timer_check",
			wantNoKArgSub: "nofxsr",
		},
		{
			id:             "linux-debian-softfloat-12-386",
			wantDiskSpec:   "linux-debian-12-386",
			wantQEMUBoot:   BootDirectKernel,
			wantQEMUCPU:    "pentium2",
			wantTHVKVM:     BootDirectKernel,
			wantDisableSSE: true,
			wantKArgSub:    "no_timer_check",
		},
		{
			id:             "windows-client-10-amd64",
			wantDiskSpec:   "windows-client-10-amd64",
			wantQEMUBoot:   BootUEFI,
			wantTHVKVM:     BootUEFI,
			wantTHVNitro:   BootUEFI,
			wantDisableCET: true,
		},
		{
			id:             "windows-client-11-amd64",
			wantDiskSpec:   "windows-client-11-amd64",
			wantQEMUBoot:   BootUEFI,
			wantTHVKVM:     BootUEFI,
			wantTHVNitro:   BootUEFI,
			wantDisableCET: false,
		},
		{
			id:           "macos-27-arm64",
			wantDiskSpec: "macos-27-arm64",
			wantTHVKVM:   BootMacOSVZ,
		},
		{
			id:           "android-aosp-11-amd64",
			wantDiskSpec: "android-aosp-11-amd64",
			wantQEMUBoot: BootDirectKernel,
			wantTHVKVM:   BootDirectKernel,
			wantTHVNitro: BootDirectKernel,
			wantKArgSub:  "no_timer_check",
		},
	}

	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			spec, err := image.ParseSpec(tc.id)
			if err != nil {
				t.Fatalf("ParseSpec(%q): %v", tc.id, err)
			}
			prof, ok := ProfileFor(spec)
			if !ok {
				t.Fatalf("ProfileFor(%q) = false", tc.id)
			}
			if got := DiskImageSpec(spec).ID(); got != tc.wantDiskSpec {
				t.Errorf("DiskImageSpec(%q) = %q, want %q", tc.id, got, tc.wantDiskSpec)
			}
			if prof.QEMUBoot != tc.wantQEMUBoot {
				t.Errorf("QEMUBoot = %q, want %q", prof.QEMUBoot, tc.wantQEMUBoot)
			}
			if prof.QEMUCPU != tc.wantQEMUCPU {
				t.Errorf("QEMUCPU = %q, want %q", prof.QEMUCPU, tc.wantQEMUCPU)
			}
			if prof.THVKVMBoot != tc.wantTHVKVM {
				t.Errorf("THVKVMBoot = %q, want %q", prof.THVKVMBoot, tc.wantTHVKVM)
			}
			if prof.THVNitro != tc.wantTHVNitro {
				t.Errorf("THVNitro = %q, want %q", prof.THVNitro, tc.wantTHVNitro)
			}
			if prof.DisableCET != tc.wantDisableCET {
				t.Errorf("DisableCET = %v, want %v", prof.DisableCET, tc.wantDisableCET)
			}
			if prof.DisableSSE != tc.wantDisableSSE {
				t.Errorf("DisableSSE = %v, want %v", prof.DisableSSE, tc.wantDisableSSE)
			}
			if tc.wantKArgSub != "" && !strings.Contains(prof.KernelArgs, tc.wantKArgSub) {
				t.Errorf("KernelArgs = %q, want substring %q", prof.KernelArgs, tc.wantKArgSub)
			}
			if tc.wantNoKArgSub != "" && strings.Contains(prof.KernelArgs, tc.wantNoKArgSub) {
				t.Errorf("KernelArgs = %q, unexpectedly contains %q", prof.KernelArgs, tc.wantNoKArgSub)
			}
			img := &image.Image{Disk: "/tmp/disk.qcow2", Kernel: "/tmp/kernel", Initrd: "/tmp/initrd.img"}
			if tc.wantQEMUCPU != "" {
				args := BuildQEMUArgs(spec, img, prof, "", "file=/tmp/disk.qcow2,if=none,id=hd0", "", 2222, "/tmp/ser.log", Options{})
				idx := slices.Index(args, "-cpu")
				if idx < 0 || idx+1 >= len(args) || args[idx+1] != tc.wantQEMUCPU {
					t.Errorf("QEMU -cpu arg = %v, want %q", args, tc.wantQEMUCPU)
				}
			}
			if tc.wantDisableSSE {
				args := buildTHVArgsForOS("linux", spec, img, prof, Options{}, false, prof.THVKVMBoot, "/tmp/nbd.sock", "tap0", "/tmp/ser.log", "")
				idx := slices.Index(args, "--cpus")
				if idx < 0 || idx+1 >= len(args) || !strings.Contains(args[idx+1], "sse=off") {
					t.Errorf("thv --cpus arg = %v, want sse=off", args)
				}
			}
		})
	}
}
