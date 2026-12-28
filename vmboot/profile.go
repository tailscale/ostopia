// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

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
	THVDiskBus  DiskBus // optional disk bus override for thv (defaults to DiskBus)
	NICModel    NICModel
	KernelArgs  string
	THVPlatform string // e.g. "pci=off" for fast Linux microVMs on KVM
	THVHyperV   bool   // enable kvm_hyperv=on for Windows
	NitroGPU    bool   // enable headless_gpu=on for Android under Nitro
	Desktop     bool   // supports graphical desktop (always or on demand via --gui)
	NoSerial    bool   // guest does not emit a serial console

	// NitroSandbox reports whether this image has been verified to boot to SSH
	// on AWS Nitro Sandboxes via thv-nitro. When NitroSandbox is false,
	// NitroSandboxError must explain why (either a known failure/limitation or
	// that verification is pending).
	NitroSandbox      bool
	NitroSandboxError string
}

// SupportsBackend reports whether p includes be.
func (p Profile) SupportsBackend(be Backend) bool {
	return slices.Contains(p.Backends, be)
}

// SSHAuthMethods returns the SSH authentication methods configured for p.
func (p Profile) SSHAuthMethods() []ssh.AuthMethod {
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
		nitroOK := spec.Version == "2022"
		nitroErr := ""
		if !nitroOK {
			nitroErr = "unverified on Nitro Sandboxes (BYO image)"
		}
		return Profile{
			SSHUser:           "Administrator",
			SSHPassword:       "admin",
			PoweroffCmd:       "Stop-Computer -Force",
			RAMMB:             4096,
			CPUs:              4,
			SmokeCmds:         []string{`cmd /c ver`, `git --version`},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          BootBIOS,
			THVKVMBoot:        BootBIOS,
			THVNitro:          BootUEFI,
			DiskBus:           DiskVirtioSCSI,
			NICModel:          NICVirtioNet,
			THVHyperV:         true,
			Desktop:           true,
			NitroSandbox:      nitroOK,
			NitroSandboxError: nitroErr,
		}, true
	case "freebsd":
		qemuBoot := BootBIOS
		thvKVM := BootPVH
		kargs := "vfs.root.mountfrom=ufs:/dev/gpt/rootfs hint.atkbdc.0.disabled=1 hint.atkbd.0.disabled=1 hint.psm.0.disabled=1 hint.fdc.0.disabled=1"
		nitroOK := true
		nitroErr := ""
		if spec.Arch == "arm64" {
			qemuBoot = BootUEFI
			thvKVM = BootUEFI
			kargs = ""
			nitroOK = false
			nitroErr = "arm64 NitroBoot.efi not yet built/verified on brarmtro"
		}
		return Profile{
			SSHUser:           "freebsd",
			SSHPassword:       "admin",
			PoweroffCmd:       "sudo shutdown -p now",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         []string{"uname -a", "df -h /", "sudo true"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          qemuBoot,
			THVKVMBoot:        thvKVM,
			THVNitro:          BootUEFI,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			KernelArgs:        kargs,
			NitroSandbox:      nitroOK,
			NitroSandboxError: nitroErr,
		}, true
	case "openbsd":
		qemuBoot := BootBIOS
		thvKVM := BootBIOS
		nitroErr := "NitroBoot reports nothing to boot (MBR-only image without ESP)"
		if spec.Arch == "arm64" {
			qemuBoot = BootUEFI
			thvKVM = BootUEFI
			nitroErr = "arm64 NitroBoot.efi not yet built/verified on brarmtro"
		}
		return Profile{
			SSHUser:           "openbsd",
			SSHPassword:       "admin",
			PoweroffCmd:       "doas halt -p",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         []string{"uname -a", "df -h /"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          qemuBoot,
			THVKVMBoot:        thvKVM,
			THVNitro:          BootUEFI,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			NitroSandboxError: nitroErr,
		}, true
	case "dragonfly":
		return Profile{
			SSHUser:           "dragonfly",
			SSHPassword:       "admin",
			PoweroffCmd:       "sudo halt -p",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         []string{"uname -a", "df -h /", "git --version", "sudo true"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:          BootBIOS,
			THVKVMBoot:        BootBIOS,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			THVPlatform:       "virtio_transitional=on",
			NitroSandboxError: "DragonFly 6.4.2 vtblk only supports legacy VirtIO PCI (0x1001), not Nitro modern VirtIO 1.0 (0x1042)",
		}, true
	case "netbsd":
		nitroOK := spec.Arch == "amd64"
		nitroErr := ""
		if !nitroOK {
			nitroErr = "arm64 NitroBoot.efi not yet built/verified on brarmtro"
		}
		return Profile{
			SSHUser:           "netbsd",
			SSHPassword:       "admin",
			PoweroffCmd:       "/usr/pkg/bin/sudo /sbin/shutdown -p now",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         []string{"uname -a", "df -h /", "/usr/pkg/bin/git --version", "/usr/pkg/bin/sudo true"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          BootBIOS,
			THVKVMBoot:        BootUEFI,
			THVNitro:          BootUEFI,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			Desktop:           true,
			NitroSandbox:      nitroOK,
			NitroSandboxError: nitroErr,
		}, true
	case "illumos":
		return Profile{
			SSHUser:      "illumos",
			SSHPassword:  "admin",
			PoweroffCmd:  "sudo poweroff",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "df -h /", "sudo true"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootBIOS,
			THVKVMBoot:   BootUEFI,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			NitroSandbox: true,
		}, true
	case "plan9":
		bus := DiskVirtioSCSI
		smoke := []string{"/386/bin/cicheck"}
		nitroOK := false
		nitroErr := "9legacy stalls after 'i8042: kbdinit can't read ccc' on thv-nitro"
		if spec.Distro == "9front" {
			bus = DiskVirtioBlk
			smoke = []string{"/amd64/bin/cicheck"}
			nitroOK = true
			nitroErr = ""
		}
		return Profile{
			SSHUser:           "glenda",
			SSHPassword:       "glenda123",
			PoweroffCmd:       "fshalt",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         smoke,
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          BootMultiboot1,
			THVKVMBoot:        BootMultiboot1,
			THVNitro:          BootMultiboot1,
			DiskBus:           bus,
			NICModel:          NICVirtioNet,
			Desktop:           true,
			NitroSandbox:      nitroOK,
			NitroSandboxError: nitroErr,
		}, true
	case "android":
		return Profile{
			SSHUser:           "android",
			SSHPassword:       "admin",
			PoweroffCmd:       "reboot -p",
			RAMMB:             4096,
			CPUs:              4,
			SmokeCmds:         []string{"uname -a", "getprop ro.build.version.release"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          BootDirectKernel,
			THVKVMBoot:        BootDirectKernel,
			THVNitro:          BootDirectKernel,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			KernelArgs:        "ROOT=/dev/vda MESA_LLVMPIPE=1 VULKAN=pastel SETUPWIZARD=0 console=ttyS0,115200 androidboot.selinux=permissive audit=0 edd=off",
			NitroGPU:          true,
			Desktop:           true,
			NitroSandboxError: "Android enters autosuspend at ~46s before SSH comes up on thv-nitro",
		}, true
	case "haiku":
		return Profile{
			SSHUser:           "user",
			SSHPassword:       "admin",
			PoweroffCmd:       "shutdown",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         []string{"uname -a", "df -h /boot"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:          BootBIOS,
			THVKVMBoot:        BootUEFI,
			THVNitro:          BootUEFI,
			DiskBus:           DiskVirtioSCSI,
			NICModel:          NICVirtioNet,
			Desktop:           true,
			NitroSandboxError: "virtio_scsi interrupt setup failed on thv-nitro (drops to kdebug>)",
		}, true
	case "hurd":
		return Profile{
			SSHUser:           "hurd",
			SSHPassword:       "admin",
			PoweroffCmd:       "sudo poweroff",
			RAMMB:             2048,
			CPUs:              1,
			SmokeCmds:         []string{"uname -a", "df -h /", "git --version", "sudo true"},
			Backends:          []Backend{BackendQEMU},
			QEMUBoot:          BootBIOS,
			DiskBus:           DiskIDE,
			NICModel:          NICE1000,
			NitroSandboxError: "GNU/Hurd requires legacy IDE and e1000 (no modern VirtIO 1.0 drivers)",
		}, true
	case "reactos":
		return Profile{
			SSHUser:           "Administrator",
			SSHPassword:       "admin",
			PoweroffCmd:       "shutdown /s /t 0",
			RAMMB:             1024,
			CPUs:              2,
			SmokeCmds:         []string{"ver", "ipconfig"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:          BootBIOS,
			THVKVMBoot:        BootBIOS,
			DiskBus:           DiskIDE,
			NICModel:          NICVirtioNet,
			Desktop:           true,
			NitroSandboxError: "ReactOS 32-bit BIOS boot requires IDE disk (Nitro Sandboxes has no legacy BIOS or IDE)",
		}, true
	case "serenity":
		signer, _ := serenity.CISSHKeyPair()
		return Profile{
			SSHUser:           "anon",
			SSHSigner:         signer,
			PoweroffCmd:       "shutdown -n",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         []string{"uname -a", "id", "ls /"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:          BootMultiboot1,
			THVKVMBoot:        BootMultiboot1,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICE1000,
			KernelArgs:        "hello root=lun1:0:0 serial_debug graphics_subsystem_mode=off system_mode=text",
			THVPlatform:       "virtio_transitional=on",
			Desktop:           true,
			NitroSandboxError: "32-bit Multiboot1 ELF rejected by Nitro (needs 64-bit EFI loader) and Serenity VirtIO drivers match only transitional PCI IDs (0x1000/0x1001)",
		}, true
	case "macos":
		return Profile{
			SSHUser:           "admin",
			SSHPassword:       "admin",
			VNCPassword:       "admin",
			PoweroffCmd:       "sudo shutdown -h now",
			RAMMB:             8192,
			CPUs:              4,
			SmokeCmds:         []string{"sw_vers", "uname -a", "df -h /", "sudo true"},
			Backends:          []Backend{BackendMantsana},
			Desktop:           true,
			NoSerial:          true,
			NitroSandboxError: "macOS requires Apple Silicon Virtualization.framework (mantsana)",
		}, true
	case "fuchsia":
		signer, _ := fuchsia.CISSHKeyPair()
		kargs := "TERM=xterm-256color kernel.serial=legacy kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"
		nitroErr := "direct-kernel ZBI boot hangs with 0 serial output on thv-nitro (investigating with thv)"
		if spec.Arch == "arm64" {
			kargs = "TERM=xterm-256color kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"
			nitroErr = "arm64 Nitro EifLoaderBoot returns EFI_UNSUPPORTED (requires PE/COFF EFI-stub kernel, not raw Linux arm64 Image)"
		}
		return Profile{
			SSHUser:           "fuchsia",
			SSHSigner:         signer,
			PoweroffCmd:       "dm poweroff",
			RAMMB:             4096,
			CPUs:              4,
			SmokeCmds:         []string{"ls /", "ps"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:          BootDirectKernel,
			THVKVMBoot:        BootDirectKernel,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			KernelArgs:        kargs,
			NitroSandboxError: nitroErr,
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
			SSHUser:           "root",
			SSHPassword:       "admin",
			PoweroffCmd:       "poweroff",
			RAMMB:             ramMB,
			CPUs:              4,
			SmokeCmds:         []string{"uname -a", "git --version"},
			Backends:          []Backend{BackendQEMU, BackendTHVKVM},
			QEMUBoot:          BootBIOS,
			THVKVMBoot:        BootBIOS,
			DiskBus:           DiskIDE,
			THVDiskBus:        DiskVirtioBlk,
			NICModel:          NICE1000,
			Desktop:           desktop,
			NitroSandboxError: "Redox kernel disables COM1 (Nitro UART ignores MCR_LOOP) and does not yet handle Nitro's bus-1 PCI, 64-bit MMIO, and MSI-X vector 0 constraints",
		}, true
	case "aix":
		return Profile{
			SSHUser:           "root",
			SSHPassword:       "admin",
			PoweroffCmd:       "shutdown -F",
			RAMMB:             4096,
			CPUs:              4,
			SmokeCmds:         []string{"uname -a", "oslevel -s", "df -g /"},
			Backends:          []Backend{BackendQEMU},
			QEMUBoot:          BootSLOF,
			DiskBus:           DiskSpaprVSCSI,
			NICModel:          NICSpaprVLAN,
			NitroSandboxError: "ppc64 architecture is not supported by AWS Nitro Sandboxes",
		}, true
	default:
		return Profile{}, false
	}
}

func linuxProfile(spec image.Spec) Profile {
	if spec.Arch == "s390x" {
		return Profile{
			SSHUser:           "ubuntu",
			SSHPassword:       "admin",
			PoweroffCmd:       "sudo systemctl poweroff",
			RAMMB:             4096,
			CPUs:              4,
			SmokeCmds:         []string{"uname -a", "uname -m | grep -x s390x"},
			Backends:          []Backend{BackendQEMU},
			QEMUBoot:          BootDirectKernel,
			DiskBus:           DiskVirtioCCW,
			NICModel:          NICVirtioCCW,
			KernelArgs:        "root=/dev/vda1 rw rootwait console=ttysclp0",
			NitroSandboxError: "s390x architecture is not supported by AWS Nitro Sandboxes",
		}
	}
	if spec.Distro == "ubuntu" {
		console := "ttyS0"
		if spec.Arch == "arm64" {
			console = "ttyAMA0"
		}
		return Profile{
			SSHUser:      "ubuntu",
			SSHPassword:  "",
			PoweroffCmd:  "sudo poweroff -f",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "cat /etc/os-release | head -n 2", "df -h /", "sudo true"},
			Backends:     []Backend{BackendQEMU, BackendFirecracker, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootDirectKernel,
			THVKVMBoot:   BootDirectKernel,
			THVNitro:     BootDirectKernel,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			KernelArgs:   "console=" + console + " root=/dev/vda rw quiet ip=dhcp",
			THVPlatform:  "pci=off",
			NitroSandbox: true,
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
		if spec.Arch != "arm64" {
			thvKVM = BootBIOS
		}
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
	thvNitro := BootUEFI
	kargs := ""
	cpus := 2
	smokeCmds := []string{"uname -a", "df -h /"}
	nitroOK := false
	nitroErr := "unverified on Nitro Sandboxes"
	if spec.Distro == "rocky" && spec.Arch == "arm64" {
		// Rocky 8 arm64 ships an extracted uncompressed EFI-stub Image and
		// initramfs to bypass its old shim/grub2-efi-aa64 NX crash on modern
		// EDK2 firmware (CLOUDHV_EFI.fd and Fedora/Ubuntu 2025.11+ AAVMF).
		qemuBoot = BootDirectKernel
		thvKVM = BootDirectKernel
		thvNitro = BootDirectKernel
		kargs = "root=/dev/vda5 ro console=ttyAMA0,115200 net.ifnames=0"
	}
	switch spec.Arch {
	case "riscv64":
		backends = []Backend{BackendQEMU}
		qemuBoot = BootUEFI
		cpus = 4
		smokeCmds = append(smokeCmds, "uname -m | grep -x riscv64")
		nitroErr = "riscv64 architecture is not supported by AWS Nitro Sandboxes"
	case "arm64":
		nitroErr = "arm64 NitroBoot.efi not yet built/verified on brarmtro"
		if spec.Distro == "rocky" {
			nitroErr = "Linux 4.18 EFI stub predates Linux 5.7 LoadFile2 initrd protocol used by arm64 Nitro EifLoader (needs arm64 NitroBoot.efi)"
		}
	case "amd64":
		// All amd64 UEFI Linux images have been verified on bradtro thv-nitro.
		nitroOK = true
		nitroErr = ""
	}
	return Profile{
		SSHUser:           user,
		SSHPassword:       "admin",
		PoweroffCmd:       poweroff,
		RAMMB:             ramMB,
		CPUs:              cpus,
		SmokeCmds:         smokeCmds,
		Backends:          backends,
		QEMUBoot:          qemuBoot,
		THVKVMBoot:        thvKVM,
		THVNitro:          thvNitro,
		DiskBus:           DiskVirtioBlk,
		NICModel:          NICVirtioNet,
		KernelArgs:        kargs,
		Desktop:           desktop,
		NitroSandbox:      nitroOK,
		NitroSandboxError: nitroErr,
	}
}
