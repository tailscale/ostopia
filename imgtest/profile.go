// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"slices"

	"github.com/tailscale/ostopia/guests/fuchsia"
	"github.com/tailscale/ostopia/guests/serenity"
	"github.com/tailscale/ostopia/image"
	"golang.org/x/crypto/ssh"
)

// BootMode describes how a VMM boots a guest OS image.
type BootMode string

const (
	BootDirectKernel BootMode = "direct-kernel"
	BootPVH          BootMode = "pvh"
	BootMultiboot1   BootMode = "multiboot1"
	BootBIOS         BootMode = "bios"
	BootUEFI         BootMode = "uefi"
	BootSLOF         BootMode = "slof"
)

// DiskBus identifies the guest storage controller expected by an OS image.
type DiskBus string

const (
	DiskVirtioBlk  DiskBus = "virtio-blk"
	DiskVirtioSCSI DiskBus = "virtio-scsi"
	DiskIDE        DiskBus = "ide"
	DiskVirtioCCW  DiskBus = "virtio-ccw"
	DiskSpaprVSCSI DiskBus = "spapr-vscsi"
)

// NICModel identifies the guest NIC model expected by an OS image.
type NICModel string

const (
	NICVirtioNet NICModel = "virtio-net"
	NICE1000     NICModel = "e1000"
	NICVirtioCCW NICModel = "virtio-ccw"
	NICSpaprVLAN NICModel = "spapr-vlan"
)

// Profile describes how to boot and smoke-test a specific guest OS image across
// QEMU, Firecracker, thv KVM, and thv Nitro Sandbox.
type Profile struct {
	SSHUser     string
	SSHPassword string
	SSHSigner   ssh.Signer // optional SSH key auth (used by guests such as Fuchsia that require publickey)
	VNCPassword string     // optional VNC password for guest Screen Sharing (RFB VncAuth)
	PoweroffCmd string
	RAMMB       int
	CPUs        int
	SmokeCmds   []string

	// Backends lists all backends expected to work for this image.
	Backends []Backend

	// Per-backend boot settings.
	QEMUBoot    BootMode
	THVKVMBoot  BootMode
	THVNitro    BootMode
	DiskBus     DiskBus
	NICModel    NICModel
	KernelArgs  string
	THVPlatform string // e.g. "pci=off" for fast Linux microVMs on KVM
	THVHyperV   bool   // enable kvm_hyperv=on for Windows
	NitroGPU    bool   // enable headless_gpu=on for Android under Nitro
	Desktop     bool   // supports graphical desktop (always or on demand via --gui)
	NoSerial    bool   // guest does not emit a serial console
}

// SupportsBackend reports whether p includes be.
func (p Profile) SupportsBackend(be Backend) bool {
	return slices.Contains(p.Backends, be)
}

func (p Profile) sshAuthMethods() []ssh.AuthMethod {
	if p.SSHSigner != nil {
		return []ssh.AuthMethod{ssh.PublicKeys(p.SSHSigner)}
	}
	return []ssh.AuthMethod{ssh.Password(p.SSHPassword)}
}

// ProfileFor returns the boot and smoke-test profile for spec.
func ProfileFor(spec image.Spec) (Profile, bool) {
	switch spec.OS {
	case "linux":
		return linuxProfile(spec), true
	case "windows":
		return Profile{
			SSHUser:     "Administrator",
			SSHPassword: "admin",
			PoweroffCmd: "Stop-Computer -Force",
			RAMMB:       4096,
			CPUs:        4,
			SmokeCmds:   []string{`cmd /c ver`, `git --version`},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootBIOS,
			THVKVMBoot:  BootBIOS,
			THVNitro:    BootUEFI,
			DiskBus:     DiskVirtioSCSI,
			NICModel:    NICVirtioNet,
			THVHyperV:   true,
			Desktop:     true,
		}, true
	case "freebsd":
		qemuBoot := BootBIOS
		thvKVM := BootPVH
		kargs := "vfs.root.mountfrom=ufs:/dev/gpt/rootfs hint.atkbdc.0.disabled=1 hint.atkbd.0.disabled=1 hint.psm.0.disabled=1 hint.fdc.0.disabled=1"
		if spec.Arch == "arm64" {
			qemuBoot = BootUEFI
			thvKVM = BootUEFI
			kargs = ""
		}
		return Profile{
			SSHUser:     "freebsd",
			SSHPassword: "admin",
			PoweroffCmd: "sudo shutdown -p now",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "df -h /", "sudo true"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    qemuBoot,
			THVKVMBoot:  thvKVM,
			THVNitro:    BootUEFI,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
			KernelArgs:  kargs,
		}, true
	case "openbsd":
		return Profile{
			SSHUser:     "openbsd",
			SSHPassword: "admin",
			PoweroffCmd: "doas halt -p",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "df -h /"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootBIOS,
			THVKVMBoot:  BootBIOS,
			THVNitro:    BootUEFI,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
		}, true
	case "dragonfly":
		return Profile{
			SSHUser:     "dragonfly",
			SSHPassword: "admin",
			PoweroffCmd: "sudo halt -p",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "df -h /", "git --version", "sudo true"},
			Backends:    []Backend{BackendQEMU},
			QEMUBoot:    BootBIOS,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
		}, true
	case "netbsd":
		return Profile{
			SSHUser:     "netbsd",
			SSHPassword: "admin",
			PoweroffCmd: "/usr/pkg/bin/sudo /sbin/shutdown -p now",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "df -h /", "/usr/pkg/bin/git --version", "/usr/pkg/bin/sudo true"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootBIOS,
			THVKVMBoot:  BootUEFI,
			THVNitro:    BootUEFI,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
			Desktop:     true,
		}, true
	case "illumos":
		return Profile{
			SSHUser:     "illumos",
			SSHPassword: "admin",
			PoweroffCmd: "sudo poweroff",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "df -h /", "sudo true"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootBIOS,
			THVKVMBoot:  BootUEFI,
			THVNitro:    BootUEFI,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
		}, true
	case "plan9":
		bus := DiskVirtioSCSI
		smoke := []string{"/386/bin/cicheck"}
		if spec.Distro == "9front" {
			bus = DiskVirtioBlk
			smoke = []string{"/amd64/bin/cicheck"}
		}
		return Profile{
			SSHUser:     "glenda",
			SSHPassword: "glenda123",
			PoweroffCmd: "fshalt",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   smoke,
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootMultiboot1,
			THVKVMBoot:  BootMultiboot1,
			THVNitro:    BootMultiboot1,
			DiskBus:     bus,
			NICModel:    NICVirtioNet,
			Desktop:     true,
		}, true
	case "android":
		return Profile{
			SSHUser:     "android",
			SSHPassword: "admin",
			PoweroffCmd: "reboot -p",
			RAMMB:       4096,
			CPUs:        4,
			SmokeCmds:   []string{"uname -a", "getprop ro.build.version.release"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootDirectKernel,
			THVKVMBoot:  BootDirectKernel,
			THVNitro:    BootDirectKernel,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
			KernelArgs:  "ROOT=/dev/vda MESA_LLVMPIPE=1 VULKAN=pastel SETUPWIZARD=0 console=ttyS0,115200 androidboot.selinux=permissive audit=0 edd=off",
			NitroGPU:    true,
			Desktop:     true,
		}, true
	case "haiku":
		return Profile{
			SSHUser:     "user",
			SSHPassword: "admin",
			PoweroffCmd: "shutdown",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "df -h /boot"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootBIOS,
			THVKVMBoot:  BootUEFI,
			THVNitro:    BootUEFI,
			DiskBus:     DiskVirtioSCSI,
			NICModel:    NICVirtioNet,
			Desktop:     true,
		}, true
	case "hurd":
		return Profile{
			SSHUser:     "hurd",
			SSHPassword: "admin",
			PoweroffCmd: "sudo poweroff",
			RAMMB:       2048,
			CPUs:        1,
			SmokeCmds:   []string{"uname -a", "df -h /", "git --version", "sudo true"},
			Backends:    []Backend{BackendQEMU},
			QEMUBoot:    BootBIOS,
			DiskBus:     DiskIDE,
			NICModel:    NICE1000,
		}, true
	case "reactos":
		return Profile{
			SSHUser:     "Administrator",
			SSHPassword: "admin",
			PoweroffCmd: "shutdown /s /t 0",
			RAMMB:       1024,
			CPUs:        2,
			SmokeCmds:   []string{"ver", "ipconfig"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:    BootBIOS,
			THVKVMBoot:  BootBIOS,
			DiskBus:     DiskIDE,
			NICModel:    NICVirtioNet,
			Desktop:     true,
		}, true
	case "serenity":
		signer, _ := serenity.CISSHKeyPair()
		return Profile{
			SSHUser:     "anon",
			SSHSigner:   signer,
			PoweroffCmd: "shutdown -n",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "id", "ls /"},
			Backends:    []Backend{BackendQEMU},
			QEMUBoot:    BootMultiboot1,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICE1000,
			KernelArgs:  "hello root=lun1:0:0 serial_debug graphics_subsystem_mode=off system_mode=text",
			Desktop:     true,
		}, true
	case "macos":
		return Profile{
			SSHUser:     "admin",
			SSHPassword: "admin",
			VNCPassword: "admin",
			PoweroffCmd: "sudo shutdown -h now",
			RAMMB:       8192,
			CPUs:        4,
			SmokeCmds:   []string{"sw_vers", "uname -a", "df -h /", "sudo true"},
			Backends:    []Backend{BackendMantsana},
			Desktop:     true,
			NoSerial:    true,
		}, true
	case "fuchsia":
		signer, _ := fuchsia.CISSHKeyPair()
		kargs := "TERM=xterm-256color kernel.serial=legacy kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"
		if spec.Arch == "arm64" {
			kargs = "TERM=xterm-256color kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"
		}
		return Profile{
			SSHUser:     "fuchsia",
			SSHSigner:   signer,
			PoweroffCmd: "dm poweroff",
			RAMMB:       4096,
			CPUs:        4,
			SmokeCmds:   []string{"ls /", "ps"},
			Backends:    []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:    BootDirectKernel,
			THVKVMBoot:  BootDirectKernel,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
			KernelArgs:  kargs,
		}, true
	case "redox":
		// The nightly's uutils cat crashes, so smoke commands avoid it.
		ramMB := 2048
		desktop := false
		if spec.Distro == "desktop" {
			ramMB = 4096
			desktop = true
		}
		return Profile{
			SSHUser:     "root",
			SSHPassword: "admin",
			PoweroffCmd: "poweroff",
			RAMMB:       ramMB,
			CPUs:        4,
			SmokeCmds:   []string{"uname -a", "git --version"},
			Backends:    []Backend{BackendQEMU},
			QEMUBoot:    BootBIOS,
			DiskBus:     DiskIDE,
			NICModel:    NICE1000,
			Desktop:     desktop,
		}, true
	case "aix":
		return Profile{
			SSHUser:     "root",
			SSHPassword: "admin",
			PoweroffCmd: "shutdown -F",
			RAMMB:       4096,
			CPUs:        4,
			SmokeCmds:   []string{"uname -a", "oslevel -s", "df -g /"},
			Backends:    []Backend{BackendQEMU},
			QEMUBoot:    BootSLOF,
			DiskBus:     DiskSpaprVSCSI,
			NICModel:    NICSpaprVLAN,
		}, true
	default:
		return Profile{}, false
	}
}

func linuxProfile(spec image.Spec) Profile {
	if spec.Arch == "s390x" {
		return Profile{
			SSHUser:     "ubuntu",
			SSHPassword: "admin",
			PoweroffCmd: "sudo systemctl poweroff",
			RAMMB:       4096,
			CPUs:        4,
			SmokeCmds:   []string{"uname -a", "uname -m | grep -x s390x"},
			Backends:    []Backend{BackendQEMU},
			QEMUBoot:    BootDirectKernel,
			DiskBus:     DiskVirtioCCW,
			NICModel:    NICVirtioCCW,
			KernelArgs:  "root=/dev/vda1 rw rootwait console=ttysclp0",
		}
	}
	if spec.Distro == "ubuntu" {
		console := "ttyS0"
		if spec.Arch == "arm64" {
			console = "ttyAMA0"
		}
		return Profile{
			SSHUser:     "ubuntu",
			SSHPassword: "",
			PoweroffCmd: "sudo poweroff -f",
			RAMMB:       2048,
			CPUs:        2,
			SmokeCmds:   []string{"uname -a", "cat /etc/os-release | head -n 2", "df -h /", "sudo true"},
			Backends:    []Backend{BackendQEMU, BackendFirecracker, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:    BootDirectKernel,
			THVKVMBoot:  BootDirectKernel,
			THVNitro:    BootDirectKernel,
			DiskBus:     DiskVirtioBlk,
			NICModel:    NICVirtioNet,
			KernelArgs:  "console=" + console + " root=/dev/vda rw quiet ip=dhcp",
			THVPlatform: "pci=off",
		}
	}

	user := spec.Distro
	poweroff := "sudo systemctl poweroff"
	thvKVM := BootUEFI
	ramMB := 2048
	desktop := false
	switch spec.Distro {
	case "alpine":
		poweroff = "sudo poweroff"
	case "chimera":
		poweroff = "doas poweroff"
	case "guix":
		poweroff = "sudo halt"
	case "amazonlinux":
		user = "ec2-user"
	case "openwrt":
		user = "root"
		poweroff = "poweroff"
	case "void", "void-musl":
		user = "void"
		poweroff = "sudo poweroff"
	case "rocky":
		thvKVM = BootBIOS
	case "debian-desktop":
		user = "debian"
		ramMB = 4096
		desktop = true
	case "ubuntu-desktop":
		user = "ubuntu"
		ramMB = 4096
		desktop = true
	}
	backends := []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro}
	qemuBoot := BootBIOS
	cpus := 2
	smokeCmds := []string{"uname -a", "df -h /"}
	if spec.Arch == "riscv64" {
		backends = []Backend{BackendQEMU}
		qemuBoot = BootUEFI
		cpus = 4
		smokeCmds = append(smokeCmds, "uname -m | grep -x riscv64")
	}
	return Profile{
		SSHUser:     user,
		SSHPassword: "admin",
		PoweroffCmd: poweroff,
		RAMMB:       ramMB,
		CPUs:        cpus,
		SmokeCmds:   smokeCmds,
		Backends:    backends,
		QEMUBoot:    qemuBoot,
		THVKVMBoot:  thvKVM,
		THVNitro:    BootUEFI,
		DiskBus:     DiskVirtioBlk,
		NICModel:    NICVirtioNet,
		Desktop:     desktop,
	}
}
