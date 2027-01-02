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
	BootMacOSVZ      BootMode = "macos-vz"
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
	NICNone      NICModel = "none"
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

	// ImageSpec, if non-zero, identifies the base image whose disk, kernel,
	// and initrd artifacts are loaded when booting this spec. This lets
	// multiple boot-flag or CPU variants (such as linux-debian-softfloat-12-386)
	// share one built disk image and OCI artifact while keeping distinct
	// profiles and bootcheck results.
	ImageSpec image.Spec

	// Per-backend boot settings.
	QEMUBoot    BootMode
	QEMUCPU     string // optional QEMU -cpu model override (e.g. "pentium2")
	THVKVMBoot  BootMode
	THVNitro    BootMode
	DiskBus     DiskBus
	THVDiskBus  DiskBus // optional disk bus override for thv (defaults to DiskBus)
	NICModel    NICModel
	KernelArgs  string
	THVPlatform string // e.g. "pci=off" for fast Linux microVMs on KVM
	THVHyperV   bool   // enable kvm_hyperv=on for Windows
	DisableCET  bool   // mask Intel CET (CET_SS/CET_IBT) for guests that fail on CET-capable hosts
	DisableSSE  bool   // mask FXSR/SSE/SSE2/AVX/modern SIMD features for legacy i686 softfloat testing
	NitroGPU    bool   // enable headless_gpu=on for Android under Nitro
	Desktop     bool   // supports graphical desktop (always or on demand via --gui)
	NoSerial    bool   // guest does not emit a serial console
	NoSSH       bool   // guest has no SSH server (interactive VNC console only)
	SerialReady string // optional serial output substring signaling boot readiness when NoSSH is set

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

// DiskImageSpec returns the image.Spec whose built disk and boot artifacts
// back spec. For standalone images this is spec itself; for boot-flag or CPU
// variants it is the profile's ImageSpec.
func DiskImageSpec(spec image.Spec) image.Spec {
	if prof, ok := ProfileFor(spec); ok && prof.ImageSpec.Valid() {
		return prof.ImageSpec
	}
	return spec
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
		qemuBoot := BootBIOS
		thvKVM := BootBIOS
		diskBus := DiskVirtioSCSI
		thvHyperV := true
		if spec.Version == "2025" || spec.Arch == "arm64" || spec.Distro == "client" {
			qemuBoot = BootUEFI
			thvKVM = BootUEFI
			diskBus = DiskVirtioBlk
		}
		if spec.Arch == "arm64" {
			thvHyperV = false
		}
		return Profile{
			SSHUser:      "Administrator",
			SSHPassword:  "admin",
			PoweroffCmd:  "Stop-Computer -Force",
			RAMMB:        4096,
			CPUs:         4,
			SmokeCmds: []string{
				`cmd /c ver`,
				`pwsh -NoProfile -Command "$PSVersionTable.PSVersion; Get-Service | Select-Object -First 1 | Out-Null; Get-CimInstance Win32_OperatingSystem | Out-Null"`,
				`git --version`,
			},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     qemuBoot,
			THVKVMBoot:   thvKVM,
			THVNitro:     BootUEFI,
			DiskBus:      diskBus,
			NICModel:     NICVirtioNet,
			THVHyperV:    thvHyperV,
			DisableCET:   spec.Distro == "client" && spec.Version == "10",
			Desktop:      true,
			NitroSandbox: true,
		}, true
	case "freebsd":
		if spec.Distro == "opnsense" {
			return Profile{
				SSHUser:      "root",
				SSHPassword:  "admin",
				PoweroffCmd:  "shutdown -p now",
				RAMMB:        2048,
				CPUs:         2,
				SmokeCmds:    []string{"uname -a", "opnsense-version", "pfctl -si | head -n 5", "df -h /"},
				Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
				QEMUBoot:     BootUEFI,
				THVKVMBoot:   BootUEFI,
				THVNitro:     BootUEFI,
				DiskBus:      DiskVirtioBlk,
				NICModel:     NICVirtioNet,
				NitroSandbox: true,
			}, true
		}
		qemuBoot := BootBIOS
		thvKVM := BootPVH
		kargs := "vfs.root.mountfrom=ufs:/dev/gpt/rootfs hint.atkbdc.0.disabled=1 hint.atkbd.0.disabled=1 hint.psm.0.disabled=1 hint.fdc.0.disabled=1"
		if spec.Arch == "arm64" {
			qemuBoot = BootUEFI
			thvKVM = BootUEFI
			kargs = ""
		}
		return Profile{
			SSHUser:      "freebsd",
			SSHPassword:  "admin",
			PoweroffCmd:  "sudo shutdown -p now",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "df -h /", "sudo true"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     qemuBoot,
			THVKVMBoot:   thvKVM,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			KernelArgs:   kargs,
			NitroSandbox: true,
		}, true
	case "openbsd":
		qemuBoot := BootBIOS
		thvKVM := BootBIOS
		if spec.Arch == "arm64" {
			qemuBoot = BootUEFI
			thvKVM = BootUEFI
		}
		return Profile{
			SSHUser:      "openbsd",
			SSHPassword:  "admin",
			PoweroffCmd:  "doas halt -p",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "df -h /"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     qemuBoot,
			THVKVMBoot:   thvKVM,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			NitroSandbox: true,
		}, true
	case "dragonfly":
		return Profile{
			SSHUser:      "dragonfly",
			SSHPassword:  "admin",
			PoweroffCmd:  "sudo halt -p",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "df -h /", "git --version", "sudo true"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootBIOS,
			THVKVMBoot:   BootBIOS,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			NitroSandbox: true,
		}, true
	case "netbsd":
		return Profile{
			SSHUser:      "netbsd",
			SSHPassword:  "admin",
			PoweroffCmd:  "/usr/pkg/bin/sudo /sbin/shutdown -p now",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "df -h /", "/usr/pkg/bin/git --version", "/usr/pkg/bin/sudo true"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootBIOS,
			THVKVMBoot:   BootUEFI,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			Desktop:      true,
			NitroSandbox: true,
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
	case "inferno":
		return Profile{
			SSHUser:      "inferno",
			SSHPassword:  "admin",
			PoweroffCmd:  "poweroff",
			RAMMB:        1024,
			CPUs:         1,
			SmokeCmds:    []string{"cat /dev/sysname", "cat /net/ipifc/0/status"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootMultiboot1,
			THVKVMBoot:   BootMultiboot1,
			THVNitro:     BootMultiboot1,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			Desktop:      true,
			NitroSandbox: true,
		}, true
	case "plan9":
		bus := DiskVirtioSCSI
		smoke := []string{"/386/bin/cicheck"}
		backends := []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro}
		qemuBoot := BootMultiboot1
		thvKVM := BootMultiboot1
		thvNitro := BootMultiboot1
		desktop := true
		nitroOK := true
		nitroErr := ""
		if spec.Distro == "9front" {
			bus = DiskVirtioBlk
			if spec.Arch == "arm64" {
				smoke = []string{"/arm64/bin/cicheck"}
				backends = []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro}
				qemuBoot = BootUEFI
				thvKVM = BootUEFI
				thvNitro = BootUEFI
				desktop = false
				nitroOK = true
				nitroErr = ""
			} else {
				smoke = []string{"/amd64/bin/cicheck"}
			}
		}
		return Profile{
			SSHUser:           "glenda",
			SSHPassword:       "glenda123",
			PoweroffCmd:       "fshalt",
			RAMMB:             2048,
			CPUs:              2,
			SmokeCmds:         smoke,
			Backends:          backends,
			QEMUBoot:          qemuBoot,
			THVKVMBoot:        thvKVM,
			THVNitro:          thvNitro,
			DiskBus:           bus,
			NICModel:          NICVirtioNet,
			Desktop:           desktop,
			NitroSandbox:      nitroOK,
			NitroSandboxError: nitroErr,
		}, true
	case "android":
		if spec.Distro == "aosp" {
			console := "ttyS0"
			if spec.Arch == "arm64" {
				console = "ttyAMA0"
			}
			if spec.Version == "8.1" {
				return Profile{
					SSHUser:      "android",
					SSHPassword:  "admin",
					PoweroffCmd:  "reboot -p",
					RAMMB:        2048,
					CPUs:         2,
					SmokeCmds:    []string{"uname -a", "getprop ro.build.version.release"},
					Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
					QEMUBoot:     BootDirectKernel,
					THVKVMBoot:   BootDirectKernel,
					THVNitro:     BootDirectKernel,
					DiskBus:      DiskVirtioBlk,
					NICModel:     NICVirtioNet,
					KernelArgs:   "console=" + console + ",115200 androidboot.console=" + console + " androidboot.hardware=ranchu androidboot.selinux=permissive rdinit=/preinit audit=0 panic=-1",
					NitroGPU:     true,
					Desktop:      true,
					NitroSandbox: true,
				}, true
			}
			if spec.Version == "11" {
				bootDevs := "pci0000:00/0000:00:01.0,pci0000:00/0000:00:02.0,pci0000:00/0000:00:03.0,pci0000:00/0000:00:04.0,pci0000:00/0000:00:05.0,pci0000:00/0000:00:06.0,pci0000:01/0000:01:00.0"
				archArgs := " no_timer_check"
				if spec.Arch == "arm64" {
					bootDevs = "4010000000.pcie,30000000.pci,pci0000:00/0000:00:01.0,pci0000:01/0000:01:00.0"
					archArgs = ""
				}
				return Profile{
					SSHUser:      "android",
					SSHPassword:  "admin",
					PoweroffCmd:  "reboot -p",
					RAMMB:        4096,
					CPUs:         4,
					SmokeCmds:    []string{"uname -a", "getprop ro.build.version.release"},
					Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
					QEMUBoot:     BootDirectKernel,
					THVKVMBoot:   BootDirectKernel,
					THVNitro:     BootDirectKernel,
					DiskBus:      DiskVirtioBlk,
					NICModel:     NICVirtioNet,
					KernelArgs:   "console=" + console + ",115200 androidboot.console=" + console + archArgs + " printk.devkmsg=on androidboot.force_normal_boot=1 androidboot.hardware=cutf_cvm androidboot.fstab_suffix=ext4 androidboot.slot_suffix=_a androidboot.selinux=permissive androidboot.boot_devices=" + bootDevs + " androidboot.hardware.egl=angle androidboot.hardware.vulkan=pastel androidboot.hardware.gralloc=minigbm androidboot.hardware.hwcomposer=ranchu androidboot.hardware.hwcomposer.mode=client androidboot.lcd_density=320 androidboot.opengles.version=196609 androidboot.cpuvulkan.version=4198400 androidboot.serialno=CUTTLEFISHAVD01 firmware_class.path=/vendor/etc/ init=/init audit=0 panic=-1",
					NitroGPU:     true,
					Desktop:      true,
					NitroSandbox: true,
				}, true
			}
			archArgs := ""
			if spec.Arch == "amd64" {
				// Cloud Hypervisor / WHPX does not wire a legacy 8254 PIT to IO-APIC pin 2.
				archArgs = " no_timer_check"
			}
			return Profile{
				SSHUser:      "android",
				SSHPassword:  "admin",
				PoweroffCmd:  "reboot -p",
				RAMMB:        4096,
				CPUs:         4,
				SmokeCmds:    []string{"uname -a", "getprop ro.build.version.release"},
				Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
				QEMUBoot:     BootDirectKernel,
				THVKVMBoot:   BootDirectKernel,
				THVNitro:     BootDirectKernel,
				DiskBus:      DiskVirtioBlk,
				NICModel:     NICVirtioNet,
				KernelArgs:   "console=" + console + ",115200 androidboot.console=" + console + archArgs + " printk.devkmsg=on firmware_class.path=/vendor/etc/ audit=0 panic=-1 loop.max_part=7 init=/init bootconfig",
				NitroGPU:     true,
				Desktop:      true,
				NitroSandbox: true,
			}, true
		}
		return Profile{
			SSHUser:      "android",
			SSHPassword:  "admin",
			PoweroffCmd:  "reboot -p",
			RAMMB:        4096,
			CPUs:         4,
			SmokeCmds:    []string{"uname -a", "getprop ro.build.version.release"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootDirectKernel,
			THVKVMBoot:   BootDirectKernel,
			THVNitro:     BootDirectKernel,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			KernelArgs:   "ROOT=/dev/vda MESA_LLVMPIPE=1 VULKAN=pastel SETUPWIZARD=0 console=ttyS0,115200 androidboot.selinux=permissive audit=0 edd=off",
			NitroGPU:     true,
			Desktop:      true,
			NitroSandbox: true,
		}, true
	case "haiku":
		return Profile{
			SSHUser:      "user",
			SSHPassword:  "admin",
			PoweroffCmd:  "shutdown",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "df -h /boot"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootBIOS,
			THVKVMBoot:   BootBIOS,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioSCSI,
			NICModel:     NICVirtioNet,
			Desktop:      true,
			NitroSandbox: true,
		}, true
	case "hurd":
		return Profile{
			SSHUser:      "hurd",
			SSHPassword:  "admin",
			PoweroffCmd:  "sudo poweroff",
			RAMMB:        2048,
			CPUs:         1,
			SmokeCmds:    []string{"uname -a", "df -h /", "git --version", "sudo true"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootUEFI,
			THVKVMBoot:   BootUEFI,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			NitroSandbox: true,
		}, true
	case "nuttx":
		return Profile{
			SSHUser:      "root",
			SSHPassword:  "admin",
			PoweroffCmd:  "reboot",
			RAMMB:        1024,
			CPUs:         1,
			SmokeCmds:    []string{"uname -a", "free", "ps"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootUEFI,
			THVKVMBoot:   BootUEFI,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			NitroSandbox: true,
		}, true
	case "reactos":
		return Profile{
			SSHUser:      "Administrator",
			SSHPassword:  "admin",
			PoweroffCmd:  "shutdown /s /t 0",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"ver", "ipconfig"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootUEFI,
			THVKVMBoot:   BootUEFI,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			Desktop:      true,
			NitroGPU:     true,
			NitroSandbox: true,
		}, true
	case "xnulinux":
		return Profile{
			SSHUser:     "darwin",
			SSHPassword: "admin",
			PoweroffCmd: "sudo systemctl poweroff",
			RAMMB:       6144,
			CPUs:        4,
			SmokeCmds: []string{
				"xnu-exec -wait-hello 480 -- /bin/sh -c 'uname -a'",
				"xnu-exec -- /bin/sh -c 'id; ls /'",
				"uname -a",
				"df -h /",
			},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootUEFI,
			THVKVMBoot:   BootUEFI,
			THVNitro:     BootUEFI,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			NitroSandbox: true,
		}, true
	case "freedos":
		return Profile{
			RAMMB:             64,
			CPUs:              1,
			Backends:          []Backend{BackendQEMU},
			QEMUBoot:          BootBIOS,
			DiskBus:           DiskIDE,
			NICModel:          NICNone,
			Desktop:           true,
			NoSerial:          true,
			NoSSH:             true,
			SerialReady:       "FREEDOS_READY",
			NitroSandboxError: "FreeDOS is 16-bit real-mode BIOS-only (no UEFI, VirtIO, or SSH)",
		}, true
	case "serenity":
		signer, _ := serenity.CISSHKeyPair()
		return Profile{
			SSHUser:      "anon",
			SSHSigner:    signer,
			PoweroffCmd:  "shutdown -n",
			RAMMB:        2048,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "id", "ls /"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootMultiboot1,
			THVKVMBoot:   BootMultiboot1,
			THVNitro:     BootDirectKernel,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			KernelArgs:   "hello root=lun1:0:0 serial_debug graphics_subsystem_mode=off system_mode=text",
			Desktop:      true,
			NitroSandbox: true,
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
			Backends:          []Backend{BackendMantsana, BackendTHVKVM},
			THVKVMBoot:        BootMacOSVZ,
			DiskBus:           DiskVirtioBlk,
			NICModel:          NICVirtioNet,
			Desktop:           true,
			NoSerial:          true,
			NitroSandboxError: "macOS requires Apple Silicon Virtualization.framework (mantsana or thv --macos-vz)",
		}, true
	case "fuchsia":
		signer, _ := fuchsia.CISSHKeyPair()
		kargs := "TERM=xterm-256color kernel.serial=legacy kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"
		thvKVM := BootDirectKernel
		thvNitro := BootDirectKernel
		if spec.Arch == "arm64" {
			kargs = "TERM=xterm-256color kernel.entropy-mixin=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef kernel.halt-on-panic=true"
			thvKVM = BootUEFI
			thvNitro = BootUEFI
		}
		return Profile{
			SSHUser:      "fuchsia",
			SSHSigner:    signer,
			PoweroffCmd:  "dm poweroff",
			RAMMB:        4096,
			CPUs:         4,
			SmokeCmds:    []string{"ls /", "ps"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootDirectKernel,
			THVKVMBoot:   thvKVM,
			THVNitro:     thvNitro,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			KernelArgs:   kargs,
			NitroSandbox: true,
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
			SSHUser:      "root",
			SSHPassword:  "admin",
			PoweroffCmd:  "poweroff",
			RAMMB:        ramMB,
			CPUs:         4,
			SmokeCmds:    []string{"uname -a", "git --version"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootBIOS,
			THVKVMBoot:   BootBIOS,
			THVNitro:     BootUEFI,
			DiskBus:      DiskIDE,
			THVDiskBus:   DiskVirtioBlk,
			NICModel:     NICE1000,
			Desktop:      desktop,
			NitroSandbox: true,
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
	if spec.Arch == "386" && (spec.Distro == "debian" || spec.Distro == "debian-softfloat") {
		if spec.Distro == "debian-softfloat" {
			return Profile{
				SSHUser:           "debian",
				SSHPassword:       "admin",
				PoweroffCmd:       "sudo systemctl poweroff",
				RAMMB:             1024,
				CPUs:              2,
				SmokeCmds:         []string{"uname -a", "uname -m | grep -x i686", "! grep -qw sse2 /proc/cpuinfo", "df -h /", "git --version", "sudo true"},
				Backends:          []Backend{BackendQEMU, BackendTHVKVM},
				ImageSpec:         image.Spec{OS: "linux", Distro: "debian", Version: spec.Version, Arch: "386"},
				QEMUBoot:          BootDirectKernel,
				QEMUCPU:           "pentium2",
				THVKVMBoot:        BootDirectKernel,
				DisableSSE:        true,
				DiskBus:           DiskVirtioBlk,
				NICModel:          NICVirtioNet,
				KernelArgs:        "console=ttyS0,115200 root=/dev/vda rw rootwait no_timer_check",
				NitroSandbox:      false,
				NitroSandboxError: "AWS Nitro exposes host CPUID directly and cannot mask SSE/SSE2 for softfloat i686 testing",
			}
		}
		return Profile{
			SSHUser:      "debian",
			SSHPassword:  "admin",
			PoweroffCmd:  "sudo systemctl poweroff",
			RAMMB:        1024,
			CPUs:         2,
			SmokeCmds:    []string{"uname -a", "uname -m | grep -x i686", "grep -qw sse2 /proc/cpuinfo", "df -h /", "git --version", "sudo true"},
			Backends:     []Backend{BackendQEMU, BackendTHVKVM, BackendTHVNitro},
			QEMUBoot:     BootDirectKernel,
			THVKVMBoot:   BootDirectKernel,
			THVNitro:     BootDirectKernel,
			DiskBus:      DiskVirtioBlk,
			NICModel:     NICVirtioNet,
			KernelArgs:   "console=ttyS0,115200 root=/dev/vda rw rootwait no_timer_check",
			NitroSandbox: true,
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
	case "flatcar":
		user = "core"
	case "openwrt":
		user = "root"
		poweroff = "poweroff"
	case "void", "void-musl":
		user = "void"
		poweroff = "sudo poweroff"
	case "rocky":
		if spec.Version == "8" && spec.Arch != "arm64" {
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
	if (spec.Distro == "rocky" && spec.Version != "8") || spec.Distro == "opensuse" || spec.Distro == "flatcar" || spec.Distro == "gentoo" || (spec.Distro == "arch" && spec.Arch == "arm64") {
		// Rocky Linux 9/10, openSUSE Leap 16.1/Tumbleweed, Flatcar Container
		// Linux, Gentoo Linux, and Arch Linux ARM images are GPT UEFI images.
		qemuBoot = BootUEFI
	}
	if spec.Distro == "rocky" && spec.Version == "8" && spec.Arch == "arm64" {
		// Rocky 8 arm64 ships an extracted uncompressed EFI-stub Image and
		// initramfs for QEMU and thv-kvm to bypass its old shim/grub2-efi-aa64
		// NX crash on modern EDK2 firmware (CLOUDHV_EFI.fd and 2025.11+ AAVMF).
		// On Nitro Sandboxes, embedded NitroBoot-aarch64.efi boots Rocky 8 via
		// UEFI cleanly (Linux 4.18's EFI stub predates LoadFile2 initrd).
		qemuBoot = BootDirectKernel
		thvKVM = BootDirectKernel
		thvNitro = BootUEFI
		kargs = "root=/dev/vda5 ro console=ttyAMA0,115200 net.ifnames=0"
	}
	switch spec.Arch {
	case "riscv64":
		backends = []Backend{BackendQEMU}
		qemuBoot = BootUEFI
		cpus = 4
		smokeCmds = append(smokeCmds, "uname -m | grep -x riscv64")
		nitroErr = "riscv64 architecture is not supported by AWS Nitro Sandboxes"
	case "amd64", "arm64":
		// All amd64 and arm64 UEFI Linux images have been verified on bradtro/brarmtro thv-nitro.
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
