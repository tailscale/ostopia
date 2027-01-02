// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux || windows

package vmboot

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
	headless := BuildTHVArgs(spec, img, prof, Options{FirmwareDir: fwDir}, false, BootUEFI, "/tmp/nbd.sock", "tap0", "/tmp/ser.log", "")
	if slices.Contains(headless, "--display") {
		t.Errorf("headless args unexpectedly contain --display: %v", headless)
	}
	if slices.Contains(headless, "--platform") {
		t.Errorf("headless args unexpectedly contain --platform: %v", headless)
	}

	// GUI boot must pass SMBIOS Type 11 OEM string and yardparty --display socket.
	guiArgs := BuildTHVArgs(spec, img, prof, Options{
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
	ubGUI := BuildTHVArgs(ubSpec, ubImg, ubProf, Options{GUI: true}, false, BootDirectKernel, "/tmp/nbd.sock", "tap0", "/tmp/ser.log", "/tmp/yp.sock")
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

func TestBuildTHVArgsWindowsWHPX(t *testing.T) {
	thvDir := t.TempDir()
	fwDir := filepath.Join(thvDir, "firmware")
	if err := os.MkdirAll(fwDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fwDir, "CLOUDHV.fd"), []byte("fw"), 0o644); err != nil {
		t.Fatal(err)
	}
	thvBin := filepath.Join(thvDir, "thv.exe")

	// Ubuntu 24.04 amd64 on Windows WHPX must omit pci=off, pass TCP NBD + TCP
	// net link, and format explicit gui=on and vnc= display specs cleanly.
	ubSpec := image.Spec{OS: "linux", Distro: "ubuntu", Version: "24.04", Arch: "amd64"}
	ubProf, ok := ProfileFor(ubSpec)
	if !ok {
		t.Fatalf("ProfileFor(%s) not found", ubSpec)
	}
	ubImg := &image.Image{Disk: "disk.qcow2", Kernel: "vmlinux"}

	headless := buildTHVArgsForOS("windows", ubSpec, ubImg, ubProf, Options{THVBin: thvBin}, false, BootDirectKernel, "nbd://127.0.0.1:10809", "tcp:127.0.0.1:12345", "ser.log", "")
	if got := argValue(headless, "--platform"); strings.Contains(got, "pci=off") {
		t.Errorf("Windows WHPX ubuntu --platform kept pci=off: %q", got)
	}
	if got := argValue(headless, "--disk"); got != "path=nbd://127.0.0.1:10809" {
		t.Errorf("Windows WHPX --disk = %q, want path=nbd://127.0.0.1:10809", got)
	}
	if got := argValue(headless, "--net"); got != "tap=tcp:127.0.0.1:12345,mac=02:76:7a:00:00:02" {
		t.Errorf("Windows WHPX --net = %q", got)
	}

	gui := buildTHVArgsForOS("windows", ubSpec, ubImg, ubProf, Options{THVBin: thvBin, GUI: true}, false, BootDirectKernel, "nbd://127.0.0.1:10809", "tcp:127.0.0.1:12345", "ser.log", "gui=on")
	if got := argValue(gui, "--display"); got != "gui=on,width=1280,height=800" {
		t.Errorf("Windows WHPX GUI --display = %q, want gui=on,width=1280,height=800", got)
	}

	vnc := buildTHVArgsForOS("windows", ubSpec, ubImg, ubProf, Options{THVBin: thvBin, VNC: "127.0.0.1:5901"}, false, BootDirectKernel, "nbd://127.0.0.1:10809", "tcp:127.0.0.1:12345", "ser.log", "vnc=127.0.0.1:5901")
	if got := argValue(vnc, "--display"); got != "vnc=127.0.0.1:5901,width=1280,height=800" {
		t.Errorf("Windows WHPX VNC --display = %q, want vnc=127.0.0.1:5901,width=1280,height=800", got)
	}

	// FreeBSD 15.2 amd64 on Windows WHPX must boot via embedded UEFI
	// (--firmware uefi) by default instead of BootPVH, and honor an explicit
	// FirmwareDir override when set.
	fbSpec := image.Spec{OS: "freebsd", Version: "15.2", Arch: "amd64"}
	fbProf, ok := ProfileFor(fbSpec)
	if !ok {
		t.Fatalf("ProfileFor(%s) not found", fbSpec)
	}
	fbImg := &image.Image{Disk: "disk.qcow2", Kernel: "kernel"}
	fbArgs := buildTHVArgsForOS("windows", fbSpec, fbImg, fbProf, Options{THVBin: thvBin}, false, fbProf.THVKVMBoot, "nbd://127.0.0.1:10809", "tcp:127.0.0.1:12345", "ser.log", "")
	if got := argValue(fbArgs, "--firmware"); got != "uefi" {
		t.Errorf("Windows WHPX FreeBSD default --firmware = %q, want %q (args: %v)", got, "uefi", fbArgs)
	}
	if slices.Contains(fbArgs, "--kernel") {
		t.Errorf("Windows WHPX FreeBSD unexpectedly passed --kernel: %v", fbArgs)
	}
	fbOverride := buildTHVArgsForOS("windows", fbSpec, fbImg, fbProf, Options{THVBin: thvBin, FirmwareDir: fwDir}, false, fbProf.THVKVMBoot, "nbd://127.0.0.1:10809", "tcp:127.0.0.1:12345", "ser.log", "")
	if got := argValue(fbOverride, "--firmware"); got != filepath.Join(fwDir, "CLOUDHV.fd") {
		t.Errorf("Windows WHPX FreeBSD explicit FirmwareDir --firmware = %q, want %q (args: %v)", got, filepath.Join(fwDir, "CLOUDHV.fd"), fbOverride)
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
