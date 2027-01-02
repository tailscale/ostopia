// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/ostopia/guests/aix"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/guestbd"
	"golang.org/x/crypto/ssh"
)

func bootQEMU(
	bootCtx context.Context,
	spec image.Spec,
	img *image.Image,
	diskSrc guestbd.BaseImageSource,
	wantSSHPort int,
	hooks *BootHooks,
	prof Profile,
	opts Options,
	logf func(string, ...any),
) (*RunningVM, error) {
	tmpDir, err := ShortSocketTempDir("ost-qemu-")
	if err != nil {
		return nil, err
	}

	var cleanups []func()
	runCleanups := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
		_ = os.RemoveAll(tmpDir)
	}

	var (
		diskDriveArg string
		ideDriveArg  string
		overlay      string
	)
	if diskSrc != nil {
		nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
		cleanupBD, err := StartGuestBDUnix(nbdSock, diskSrc)
		if err != nil {
			runCleanups()
			return nil, err
		}
		cleanups = append(cleanups, cleanupBD)
		diskDriveArg = fmt.Sprintf("driver=nbd,server.type=unix,server.path=%s,if=none,id=hd0,cache=writeback", nbdSock)
		ideDriveArg = fmt.Sprintf("driver=nbd,server.type=unix,server.path=%s,if=ide,cache=writeback", nbdSock)
	} else {
		overlay = filepath.Join(tmpDir, "overlay.qcow2")
		qemuImg := qemu.ResolveBin("qemu-img")
		if out, err := exec.CommandContext(bootCtx, qemuImg, "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", img.Disk, overlay).CombinedOutput(); err != nil {
			runCleanups()
			return nil, fmt.Errorf("creating COW overlay: %w (%s)", err, string(out))
		}
		diskDriveArg = fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", overlay)
		ideDriveArg = fmt.Sprintf("file=%s,format=qcow2,if=ide,cache=writeback", overlay)
	}

	sshPort := wantSSHPort
	if !prof.NoSSH && sshPort <= 0 {
		sshPort, err = qemubuild.FreeTCPPort()
		if err != nil {
			runCleanups()
			return nil, err
		}
	}
	if prof.NoSSH {
		sshPort = 0
	}
	serialLog := filepath.Join(tmpDir, "serial.log")

	bin, machine, _ := qemu.BootDefaultsForArch(spec.Arch)
	if opts.QEMUBin != "" && (spec.Arch == "amd64" || spec.Arch == "386") {
		bin = opts.QEMUBin
	}
	if _, err := exec.LookPath(qemu.ResolveBin(bin)); err != nil {
		runCleanups()
		return nil, fmt.Errorf("%s", qemu.InstallHint(bin))
	}
	if strings.Contains(machine, "accel=tcg") && hooks != nil && hooks.OnPhase != nil {
		hooks.OnPhase("waiting for SSH (emulating " + spec.Arch + " via QEMU TCG)...")
	}

	args := BuildQEMUArgs(spec, img, prof, overlay, diskDriveArg, ideDriveArg, sshPort, serialLog, opts)
	logf("running: %s %s", bin, strings.Join(args, " "))

	start := time.Now()
	var qemuOut bytes.Buffer
	vm, err := qemubuild.StartRawVM(context.Background(), bin, args, serialLog, &qemuOut, logf)
	if err != nil {
		runCleanups()
		return nil, err
	}
	if hooks != nil && hooks.OnSerialLog != nil {
		hooks.OnSerialLog(serialLog)
	}
	if opts.VNC != "" && hooks != nil && hooks.OnVNCReady != nil {
		hooks.OnVNCReady(opts.VNC)
	}

	exited := make(chan error, 1)
	dialCtx, cancelDial := context.WithCancel(bootCtx)
	defer cancelDial()
	go func() {
		exited <- <-vm.Done
		cancelDial()
	}()

	var (
		sc      *ssh.Client
		bootDur time.Duration
	)
	if prof.NoSSH {
		bootDur, err = WaitForSerialReady(dialCtx, start, serialLog, prof.SerialReady)
	} else {
		addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
		sc, bootDur, err = DialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "tcp", addr)
		}, prof, logf)
	}
	if err != nil {
		select {
		case qerr := <-exited:
			err = FormatQEMUEarlyExit(qerr, qemuOut.String())
		default:
			vm.Kill()
			<-exited
		}
		runCleanups()
		return nil, err
	}

	return &RunningVM{
		Spec:      spec,
		Profile:   prof,
		Backend:   BackendQEMU,
		BootToSSH: bootDur,
		SSHPort:   sshPort,
		SSHClient: sc,
		closeFn: func() error {
			if sc != nil {
				GracefulPoweroff(sc, prof.PoweroffCmd)
				_ = sc.Close()
				select {
				case <-exited:
				case <-time.After(10 * time.Second):
					vm.Kill()
					<-exited
				}
			} else {
				vm.Kill()
				<-exited
			}
			runCleanups()
			return nil
		},
	}, nil
}

// NeedsTCGOnDarwinHVF reports whether spec cannot run under Apple Silicon
// Hypervisor.framework and must fall back to QEMU TCG software emulation.
// Rocky Linux 8 arm64 ships a 64 KiB page-size kernel (CONFIG_ARM64_64K_PAGES),
// which Apple Silicon HVF does not support.
func NeedsTCGOnDarwinHVF(spec image.Spec) bool {
	return spec.OS == "linux" && spec.Distro == "rocky" && spec.Version == "8" && spec.Arch == "arm64"
}

// BuildQEMUArgs constructs the QEMU command-line arguments for booting img
// according to spec, prof, and opts.
func BuildQEMUArgs(
	spec image.Spec,
	img *image.Image,
	prof Profile,
	overlay, diskDriveArg, ideDriveArg string,
	sshPort int,
	serialLog string,
	opts Options,
) []string {
	if spec.OS == "aix" && spec.Arch == "ppc64" {
		if overlay != "" {
			return aix.QEMUArgs("ostopia-"+spec.ID(), overlay, qemu.AIX73VSCSIID, prof.RAMMB, prof.CPUs, sshPort, "file:"+serialLog)
		}
		args := aix.QEMUArgs("ostopia-"+spec.ID(), img.Disk, qemu.AIX73VSCSIID, prof.RAMMB, prof.CPUs, sshPort, "file:"+serialLog)
		for i := range args {
			if i > 0 && args[i-1] == "-drive" && strings.Contains(args[i], "id=hd0") {
				args[i] = diskDriveArg
			}
		}
		return args
	}

	_, machine, cpu := qemu.BootDefaultsForArch(spec.Arch)
	if NeedsTCGOnDarwinHVF(spec) && strings.Contains(machine, "accel=hvf") {
		machine = qemu.ARM64MachineTCG
		cpu = qemu.ARM64CPU
	}
	if spec.OS == "redox" {
		// Redox's ided (PCI IDE) driver is broken on the 0.9.0 nightlies:
		// the root filesystem mounts but the boot stalls before services
		// start. It boots fine on q35, where the same -drive if=ide lands
		// on the ich9 AHCI controller instead. Keep vmport enabled so q35's
		// built-in vmmouse provides 1:1 absolute pointer coordinates to
		// Redox's ps2d driver in VNC.
		machine = strings.Replace(machine, "type=pc,", "type=q35,", 1)
	}
	if spec.OS == "android" && spec.Arch == "amd64" {
		machine += ",vmport=off"
	}
	if spec.OS == "android" && spec.Arch == "arm64" && !strings.Contains(machine, "gic-version=") {
		machine += ",gic-version=3"
	}
	if (spec.OS == "fuchsia" || spec.OS == "plan9") && spec.Arch == "arm64" {
		// Zircon arm64 and 9front's 9qemu kernel both require GICv3 and a
		// low-memory PCIe ECAM window. Under Linux KVM, QEMU's emulated GICv3
		// ITS breaks Zircon's FDT PCI virtio-blk interrupt delivery, so disable
		// ITS there and let Zircon use PCIe INTx SPIs.
		if !strings.Contains(machine, "gic-version=") {
			machine += ",gic-version=3"
		}
		if spec.OS == "fuchsia" && strings.Contains(machine, "accel=kvm") {
			machine += ",its=off"
		}
		machine += ",highmem-ecam=off"
	}
	if spec.OS == "xnulinux" && cpu == qemu.ARM64CPU {
		// xnulinux requires ARMv8.3 Pointer Authentication (PAC), which
		// neoverse-n1 lacks; -cpu max hangs EDK2 2025.11 on QEMU 10.2, while
		// neoverse-v1 provides ARMv8.4 with fast impdef PAC under TCG.
		cpu = "neoverse-v1,pauth-impdef=on"
	}
	if prof.QEMUCPU != "" {
		cpu = prof.QEMUCPU
	}
	cpus := prof.CPUs
	if opts.CPUs > 0 {
		cpus = opts.CPUs
	}
	ramMB := prof.RAMMB
	if opts.RAMMB > 0 {
		ramMB = opts.RAMMB
	}
	if spec.OS == "reactos" {
		if strings.Contains(machine, "accel=tcg") {
			// Under TCG (e.g. OSTOPIA_QEMU_TCG=1 on nested-KVM CI runners or
			// macOS arm64 hosts), use qemu64 and a single vCPU matching
			// ReactOS's UP APIC HAL (both 386 and amd64 boot under 64-bit OVMF).
			cpu = "qemu64"
			cpus = 1
		} else if strings.Contains(machine, "accel=kvm") {
			// Avoid Intel-only Skylake-Server-v3 so KVM works on both Intel
			// and bare-metal AMD hosts.
			cpu = "host"
		}
	}
	if prof.DisableCET && (spec.Arch == "amd64" || spec.Arch == "386") {
		cpu += ",-cet-ss,-cet-ibt"
	}
	args := []string{
		"-name", "ostopia-" + spec.ID(),
		"-machine", machine,
		"-cpu", cpu,
		"-smp", strconv.Itoa(cpus),
		"-m", strconv.Itoa(ramMB),
		"-nodefaults",
	}
	hasRNG := false
	if spec.OS == "android" {
		hasRNG = true
		gpuDev := "virtio-vga"
		if spec.Arch == "arm64" {
			gpuDev = "virtio-gpu-pci,disable-legacy=on"
		}
		args = append(args,
			"-device", gpuDev,
			"-device", "virtio-rng-pci",
			"-device", "qemu-xhci",
			"-device", "usb-wacom-tablet",
			"-device", "usb-kbd",
		)
	}
	if spec.OS == "haiku" {
		hasRNG = true
		args = append(args,
			"-device", "VGA",
			"-device", "virtio-rng-pci",
		)
	}
	if spec.OS == "reactos" || spec.OS == "freedos" {
		// ReactOS and FreeDOS always need standard VGA even when running headless.
		args = append(args, "-device", "VGA")
	}
	if (spec.Arch == "arm64" || spec.Arch == "riscv64") && !hasRNG {
		// Provide hardware entropy for UEFI and Linux under TCG emulation.
		hasRNG = true
		args = append(args, "-device", "virtio-rng-pci")
	}

	wantGUI := opts.GUI || opts.VNC != ""
	if wantGUI && spec.Arch != "s390x" && spec.Arch != "ppc64" && spec.Arch != "riscv64" {
		if spec.OS != "plan9" && spec.OS != "inferno" {
			args = append(args, "-smbios", "type=11,value=io.systemd.credential:ostopia.gui=1")
		}
		switch spec.OS {
		case "android":
			// Android already configures virtio-vga and USB tablet/keyboard above.
		case "haiku":
			// Haiku already configures VGA above; add USB tablet/keyboard for VNC.
			args = append(args,
				"-device", "qemu-xhci",
				"-device", "usb-kbd",
				"-device", "usb-tablet",
			)
		case "freedos":
			// FreeDOS uses standard VGA (configured above) and pc's built-in PS/2 keyboard and mouse.
		case "reactos":
			// ReactOS configures VGA above and attaches piix3-usb-uhci after
			// virtio-net-pci below so PCI slot numbering stays stable.
		case "inferno":
			// Inferno's vgabochs driver drives Bochs VBE DISPI VGA (1234:1111)
			// alongside pc's built-in PS/2 keyboard and mouse.
			args = append(args, "-device", "VGA")
		case "plan9":
			// Plan 9's aux/vga vesa driver binds standard Bochs/VESA VGA (1234:1111).
			args = append(args,
				"-device", "VGA",
				"-device", "qemu-xhci",
				"-device", "usb-kbd",
				"-device", "usb-tablet",
			)
		case "netbsd":
			// NetBSD's viogpu lacks wsfb mmap and virtio-gpu-pci exposes
			// PixelBltOnly GOP on arm64 UEFI; standard Bochs VGA / bochs-display
			// (1234:1111) provides a real linear framebuffer for Xorg on both arches.
			gpuDev := "VGA"
			if spec.Arch == "arm64" {
				gpuDev = "ramfb"
			}
			args = append(args, "-device", gpuDev)
			if !hasRNG {
				args = append(args, "-device", "virtio-rng-pci")
			}
			args = append(args,
				"-device", "qemu-xhci",
				"-device", "usb-kbd",
				"-device", "usb-tablet",
			)
		default:
			gpuDev := "virtio-gpu-pci"
			if spec.Arch == "amd64" || spec.Arch == "386" {
				// virtio-vga exposes both legacy BIOS/VGA text output and Linux
				// DRM/KMS Wayland graphics in VNC.
				gpuDev = "virtio-vga"
			}
			if spec.OS == "redox" {
				// Redox renders its framebuffer via VBE/vesad on standard VGA
				// (virtio-vga does not work). Keyboard and mouse use q35's
				// built-in i8042 PS/2 controller (adding a second -device
				// i8042 duplicates the controller and breaks input, and Redox's
				// usbhidd does not scale usb-tablet coordinates to the display
				// while spinning a CPU).
				args = append(args, "-device", "VGA")
				if !hasRNG {
					args = append(args, "-device", "virtio-rng-pci")
				}
			} else {
				args = append(args, "-device", gpuDev)
				if !hasRNG {
					args = append(args, "-device", "virtio-rng-pci")
				}
				args = append(args,
					"-device", "qemu-xhci",
					"-device", "usb-kbd",
					"-device", "usb-tablet",
				)
			}
		}
	}

	switch prof.DiskBus {
	case DiskIDE:
		args = append(args, "-drive", ideDriveArg)
	case DiskVirtioSCSI:
		args = append(args,
			"-device", "virtio-scsi-pci,id=scsi0",
			"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
			"-drive", diskDriveArg,
		)
	case DiskVirtioCCW:
		args = append(args,
			"-drive", diskDriveArg,
			"-device", "virtio-blk-ccw,drive=hd0",
		)
	default:
		blkDev := "virtio-blk-pci,drive=hd0"
		if spec.OS == "plan9" && spec.Arch == "arm64" {
			// 9front's 9qemu arm64 kernel requires modern non-transitional VirtIO PCI.
			blkDev = "virtio-blk-pci-non-transitional,drive=hd0"
		} else if spec.OS == "inferno" {
			// Match thv-kvm and Nitro's VirtIO 1.0 Modern PCI device ID (1af4:1042).
			blkDev = "virtio-blk-pci,drive=hd0,disable-legacy=on"
		} else if spec.OS == "reactos" || spec.OS == "hurd" {
			// Match thv-kvm and Nitro's VirtIO 1.0 Modern PCI device ID (1af4:1042)
			// and mark the disk bootable for OVMF.
			blkDev = "virtio-blk-pci,drive=hd0,disable-legacy=on,bootindex=1"
		} else if (spec.Arch == "amd64" || spec.Arch == "386") && prof.QEMUBoot == BootUEFI {
			// Mark the VirtIO disk bootable so OVMF boots it before EFI Shell.
			blkDev = "virtio-blk-pci,drive=hd0,bootindex=1"
		}
		args = append(args,
			"-drive", diskDriveArg,
			"-device", blkDev,
		)
	}

	switch prof.NICModel {
	case NICNone:
		// Guest does not require a network interface.
	case NICE1000:
		args = append(args,
			"-device", "e1000,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		)
	case NICVirtioCCW:
		args = append(args,
			"-device", "virtio-net-ccw,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		)
	default:
		nicDev := "virtio-net-pci,netdev=net0"
		if spec.OS == "reactos" || spec.OS == "hurd" || spec.OS == "inferno" {
			// Match thv-kvm's VirtIO 1.0 Modern PCI device ID (1af4:1041).
			nicDev = "virtio-net-pci,netdev=net0,disable-legacy=on"
		} else if spec.OS == "plan9" && spec.Arch == "arm64" {
			nicDev = "virtio-net-pci-non-transitional,netdev=net0"
		}
		args = append(args,
			"-device", nicDev,
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		)
	}
	if spec.OS == "reactos" {
		// Attach UHCI USB 1.1 HID keyboard and absolute tablet after
		// virtio-net-pci so the NIC keeps the same PCI slot as Stage 2 setup.
		args = append(args,
			"-device", "piix3-usb-uhci",
			"-device", "usb-kbd",
			"-device", "usb-tablet",
		)
	}

	if (prof.QEMUBoot == BootDirectKernel || prof.QEMUBoot == BootMultiboot1) && img.Kernel != "" {
		args = append(args, "-kernel", img.Kernel)
		if img.Initrd != "" {
			if spec.OS == "plan9" && spec.Arch == "arm64" {
				// 9front's 9qemu kernel reads plan9.ini from CONFADDR (0x40010000)
				// instead of an FDT initrd.
				args = append(args, "-device", fmt.Sprintf("loader,file=%s,addr=0x40010000", img.Initrd))
			} else {
				args = append(args, "-initrd", img.Initrd)
			}
		}
		kargs := prof.KernelArgs
		if wantGUI {
			if spec.OS == "plan9" {
				kargs = strings.TrimSpace(kargs + " ostopiagui=1 vgasize=1280x800x32 monitor=vesa mouseport=ps2")
			} else if spec.OS == "inferno" {
				kargs = strings.TrimSpace(kargs + " ostopiagui=1 vgasize=1280x800x32")
			} else if spec.OS == "serenity" {
				// Adding qemu-xhci in GUI mode claims storage controller 1
				// before virtio-blk-pci, shifting the root LUN from 1 to 2.
				kargs = strings.ReplaceAll(kargs, "root=lun1:0:0", "root=lun2:0:0")
				kargs = strings.ReplaceAll(kargs, "graphics_subsystem_mode=off ", "")
				kargs = strings.ReplaceAll(kargs, "system_mode=text", "system_mode=graphical")
			} else if kargs != "" {
				kargs += " ostopia.gui=1"
			}
		}
		if kargs != "" {
			args = append(args, "-append", kargs)
		}
	} else if (spec.Arch == "amd64" || spec.Arch == "386") && prof.QEMUBoot == BootUEFI {
		if fw := qemu.FindAMD64Firmware(); fw != "" {
			args = append(args, "-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", fw))
		}
	} else if spec.Arch == "arm64" {
		if fw := qemu.FindARM64Firmware(); fw != "" {
			args = append(args, "-bios", fw)
		}
	} else if spec.Arch == "riscv64" {
		if code, vars := qemu.FindRISCV64Firmware(); code != "" && vars != "" {
			args = append(args,
				"-drive", fmt.Sprintf("if=pflash,format=raw,unit=0,readonly=on,file=%s", code),
				"-drive", fmt.Sprintf("if=pflash,format=raw,unit=1,snapshot=on,file=%s", vars),
			)
		}
	}

	if spec.Arch == "s390x" {
		args = append(args,
			"-device", "sclpconsole,chardev=con0",
			"-chardev", "file,id=con0,path="+serialLog,
		)
	} else {
		args = append(args, "-serial", "file:"+serialLog)
	}
	if opts.VNC != "" {
		args = append(args, "-vnc", opts.VNC)
	} else {
		args = append(args, "-display", "none")
	}
	return args
}
