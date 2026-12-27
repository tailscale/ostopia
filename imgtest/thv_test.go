// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package imgtest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tailscale/ostopia/image"
)

func TestBuildTHVArgsGUI(t *testing.T) {
	fwDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fwDir, "CLOUDHV.fd"), []byte("fw"), 0644); err != nil {
		t.Fatal(err)
	}

	spec := image.Spec{OS: "linux", Distro: "debian-desktop", Version: "13", Arch: "amd64"}
	prof, ok := ProfileFor(spec)
	if !ok {
		t.Fatalf("ProfileFor(%s) not found", spec)
	}
	img := &image.Image{Disk: "/tmp/disk.qcow2"}

	// Headless boot must not pass --display or oem_strings.
	headless := buildTHVArgs(spec, img, prof, Options{FirmwareDir: fwDir}, false, BootUEFI, "/tmp/nbd.sock", "tap0", "/tmp/ser.log", "")
	if slices.Contains(headless, "--display") {
		t.Errorf("headless args unexpectedly contain --display: %v", headless)
	}
	if slices.Contains(headless, "--platform") {
		t.Errorf("headless args unexpectedly contain --platform: %v", headless)
	}

	// GUI boot must pass SMBIOS Type 11 OEM string and yardparty --display socket.
	guiArgs := buildTHVArgs(spec, img, prof, Options{
		FirmwareDir:   fwDir,
		GUI:           true,
		DisplayWidth:  1920,
		DisplayHeight: 1080,
	}, false, BootUEFI, "/tmp/nbd.sock", "tap0", "/tmp/ser.log", "/tmp/yp.sock")

	wantPlatform := "oem_strings=[io.systemd.credential:ostopia.gui=1]"
	wantDisplay := "socket=/tmp/yp.sock,width=1920,height=1080"
	if got := argValue(guiArgs, "--platform"); got != wantPlatform {
		t.Errorf("--platform = %q, want %q (args: %v)", got, wantPlatform, guiArgs)
	}
	if got := argValue(guiArgs, "--display"); got != wantDisplay {
		t.Errorf("--display = %q, want %q (args: %v)", got, wantDisplay, guiArgs)
	}

	// Direct-kernel GUI boot must drop pci=off and append ostopia.gui=1.
	ubSpec := image.Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "amd64"}
	ubProf, _ := ProfileFor(ubSpec)
	ubImg := &image.Image{Disk: "/tmp/disk.qcow2", Kernel: "/tmp/vmlinux"}
	ubGUI := buildTHVArgs(ubSpec, ubImg, ubProf, Options{GUI: true}, false, BootDirectKernel, "/tmp/nbd.sock", "tap0", "/tmp/ser.log", "/tmp/yp.sock")
	if got := argValue(ubGUI, "--platform"); strings.Contains(got, "pci=off") {
		t.Errorf("GUI direct-kernel --platform kept pci=off: %q", got)
	}
	if got := argValue(ubGUI, "--cmdline"); !strings.Contains(got, "ostopia.gui=1") {
		t.Errorf("GUI direct-kernel --cmdline missing ostopia.gui=1: %q", got)
	}
	if got := argValue(ubGUI, "--display"); got != "socket=/tmp/yp.sock,width=1280,height=800" {
		t.Errorf("default --display = %q, want 1280x800", got)
	}
}

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}
