// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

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
	"github.com/tailscale/ostopia/oci"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/guestbd"
	"golang.org/x/crypto/ssh"
)

// RunOCI opens an OCI VM image reference (for example,
// "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable"), fetches only the small
// boot files and verified blockhashes index (plus streaming boot-extents.tar.zst
// in the background), and runs smoke tests across every backend in
// opts.Backends (or auto-detected backends) via in-process guestbd NBD.
func RunOCI(ctx context.Context, refStr string, opts Options) ([]Result, error) {
	opts = opts.normalized()
	spec, img, lazy, oimg, err := openOCIImage(ctx, refStr, opts, nil)
	if err != nil {
		return nil, err
	}
	defer lazy.Close()

	prof, ok := ProfileFor(spec)
	if !ok {
		return nil, fmt.Errorf("no test profile for image spec %q", spec.ID())
	}

	backends := opts.Backends
	if len(backends) == 0 {
		backends = DetectBackends(opts)
	}
	if len(backends) == 0 {
		return nil, fmt.Errorf("no VMM backends detected on this host; pass --backends explicitly")
	}

	diskSrc := lazyDiskSource(lazy)
	results := make([]Result, 0, len(backends))
	for _, be := range backends {
		beforeFetches := lazy.PhysicalReader().RangeFetches.Load()
		beforeHits := lazy.PhysicalReader().CacheHits.Load()

		res := runOneBackend(ctx, spec, img, oimg.Ref.String(), diskSrc, prof, be, opts)

		fetches := lazy.PhysicalReader().RangeFetches.Load() - beforeFetches
		hits := lazy.PhysicalReader().CacheHits.Load() - beforeHits
		if res.Status == StatusPass {
			fmt.Fprintf(opts.LogWriter, "    oci lazy disk: %d range fetches, %d cache hits (block=%d KiB, boot_extents=%v)\n",
				fetches, hits, oimg.BlockSize>>10, oimg.BootExtents != nil)
		}
		results = append(results, res)
	}
	return results, nil
}

func openOCIImage(ctx context.Context, refStr string, opts Options, hooks *BootHooks) (image.Spec, *image.Image, *oci.LazyDisk, *oci.Image, error) {
	cli := opts.OCIClient
	if cli == nil {
		cli = &oci.Client{}
	}
	if hooks != nil && hooks.OnPhase != nil {
		hooks.OnPhase("opening OCI manifest " + refStr + "...")
	} else {
		fmt.Fprintf(opts.LogWriter, "==> Opening OCI image %s...\n", refStr)
	}
	oimg, err := cli.Open(ctx, refStr, oci.OpenOptions{Arch: opts.OCIArch})
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("opening OCI ref %q: %w", refStr, err)
	}
	spec := oimg.Manifest.Spec()
	if spec.ID() == "" && oimg.Manifest.ID != "" {
		if parsed, err := image.ParseSpec(oimg.Manifest.ID); err == nil {
			spec = parsed
		}
	}
	if hooks != nil && hooks.OnSpec != nil {
		hooks.OnSpec(spec)
	}

	var onBootFileProgress func(name string, done, total int64)
	if hooks != nil && hooks.OnPhase != nil {
		onBootFileProgress = func(name string, done, total int64) {
			hooks.OnPhase(fmt.Sprintf("fetching %s (%.1f/%.1f MiB)...", name, float64(done)/(1<<20), float64(total)/(1<<20)))
		}
	}
	bootImg, err := oimg.FetchBootFilesProgress(ctx, opts.OCICacheDir, onBootFileProgress)
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("fetching OCI boot files for %s: %w", refStr, err)
	}
	if hooks != nil && hooks.OnPhase != nil {
		hooks.OnPhase("loading verified blockhashes and starting boot-extents prefetch...")
	}
	lazy, err := oimg.OpenLazyDisk(ctx, opts.OCICacheDir)
	if err != nil {
		return image.Spec{}, nil, nil, nil, fmt.Errorf("opening lazy OCI disk for %s: %w", refStr, err)
	}
	if hooks != nil && hooks.OnLazyDisk != nil {
		hooks.OnLazyDisk(lazy)
	}
	return spec, bootImg, lazy, oimg, nil
}

// lazyDiskSource wraps lazy as a guestbd.BaseImageSource whose Close is a
// no-op so caller owns lazy.Close() and can inspect stats / flush the bitset.
func lazyDiskSource(lazy *oci.LazyDisk) guestbd.BaseImageSource {
	return func() (guestbd.BaseImage, error) {
		return &lazyBaseImage{LazyDisk: lazy}, nil
	}
}

type lazyBaseImage struct {
	*oci.LazyDisk
}

func (*lazyBaseImage) Close() error      { return nil }
func (*lazyBaseImage) BaseImageKey() any { return nil }

// RunningVM is a booted VM ready for SSH commands, interactive shells, or
// external TCP connections on 127.0.0.1:SSHPort.
type RunningVM struct {
	Spec          image.Spec
	Profile       Profile
	Backend       Backend
	BootToSSH     time.Duration
	SSHPort       int
	SSHClient     *ssh.Client
	DisplaySocket string        // non-empty when thv --display yardparty deskipc server is active
	LazyDisk      *oci.LazyDisk // non-nil when booted lazily from an OCI ref
	OCIImage      *oci.Image    // non-nil when booted lazily from an OCI ref

	closeFn func() error
}

// RunSSH executes cmd over the VM's SSH connection and returns combined output.
func (vm *RunningVM) RunSSH(cmd string) (string, error) {
	return runSSHCmd(vm.SSHClient, cmd)
}

// Close gracefully powers off the guest, terminates the VMM, removes temporary
// files, and flushes/closes any lazy OCI disk cache.
func (vm *RunningVM) Close() error {
	if vm.closeFn != nil {
		return vm.closeFn()
	}
	return nil
}

// BootHooks receives live progress callbacks during [Boot] so callers (such as
// an inline terminal progress UI) can display download progress, live OCI block
// stats, and guest serial output without coupling imgtest to terminal control.
type BootHooks struct {
	OnSpec      func(spec image.Spec)
	OnBackend   func(be Backend)
	OnPhase     func(status string)
	OnProgress  func(pct int)
	OnLazyDisk  func(d *oci.LazyDisk)
	OnSerialLog func(path string)
	OnVNCReady  func(vncAddr string)
}

// BootTarget identifies either a local image directory or an OCI image ref to
// boot via [Boot].
type BootTarget struct {
	ImageDir string     // local version directory containing manifest.json
	OCIRef   string     // OCI image reference, e.g. "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable"
	SSHPort  int        // optional fixed localhost port to forward to guest :22 (0 = auto)
	Hooks    *BootHooks // optional live progress hooks
}

// Boot launches a single VM from target on the selected backend (first entry in
// opts.Backends, or first supported auto-detected backend), waits for SSH
// readiness, and returns a live [*RunningVM]. Callers must call Close.
func Boot(ctx context.Context, target BootTarget, opts Options) (*RunningVM, error) {
	opts = opts.normalized()

	var (
		spec    image.Spec
		img     *image.Image
		diskSrc guestbd.BaseImageSource
		lazy    *oci.LazyDisk
		oimg    *oci.Image
		err     error
	)
	if target.OCIRef != "" {
		spec, img, lazy, oimg, err = openOCIImage(ctx, target.OCIRef, opts, target.Hooks)
		if err != nil {
			return nil, err
		}
		diskSrc = lazyDiskSource(lazy)
	} else {
		img, err = image.LoadDir(target.ImageDir)
		if err != nil {
			return nil, fmt.Errorf("loading image dir %s: %w", target.ImageDir, err)
		}
		spec = img.Manifest.Spec()
		if spec.ID() == "" && img.Manifest.ID != "" {
			if parsed, err := image.ParseSpec(img.Manifest.ID); err == nil {
				spec = parsed
			}
		}
		if target.Hooks != nil && target.Hooks.OnSpec != nil {
			target.Hooks.OnSpec(spec)
		}
	}

	cleanupLazy := func() {
		if lazy != nil {
			_ = lazy.Close()
		}
	}

	prof, ok := ProfileFor(spec)
	if !ok {
		cleanupLazy()
		return nil, fmt.Errorf("no test profile for image spec %q", spec.ID())
	}

	be, err := pickBootBackend(spec, prof, diskSrc != nil, opts)
	if err != nil {
		cleanupLazy()
		return nil, err
	}
	if target.Hooks != nil && target.Hooks.OnBackend != nil {
		target.Hooks.OnBackend(be)
	}

	logf := func(format string, args ...any) {
		if opts.Verbose {
			fmt.Fprintf(opts.LogWriter, "[%s/%s] %s\n", spec.ID(), be, fmt.Sprintf(format, args...))
		}
	}
	if target.Hooks != nil && target.Hooks.OnPhase != nil {
		target.Hooks.OnPhase("waiting for SSH...")
	} else {
		fmt.Fprintf(opts.LogWriter, "==> Booting %s on %s...\n", spec.ID(), be)
	}

	bootCtx, cancelBoot := context.WithTimeout(ctx, opts.Timeout)
	defer cancelBoot()

	var rvm *RunningVM
	switch be {
	case BackendQEMU:
		rvm, err = bootQEMU(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, logf)
	case BackendTHVKVM:
		rvm, err = bootTHV(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, false, logf)
	case BackendTHVNitro:
		rvm, err = bootTHV(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, true, logf)
	case BackendMantsana:
		rvm, err = bootMantsana(bootCtx, spec, img, diskSrc, target.SSHPort, target.Hooks, prof, opts, logf)
	default:
		err = fmt.Errorf("boot does not support backend %q", be)
	}
	if err != nil {
		cleanupLazy()
		return nil, err
	}

	rvm.LazyDisk = lazy
	rvm.OCIImage = oimg
	origClose := rvm.closeFn
	rvm.closeFn = func() error {
		err1 := origClose()
		var err2 error
		if lazy != nil {
			err2 = lazy.Close()
		}
		if err1 != nil {
			return err1
		}
		return err2
	}
	return rvm, nil
}

func pickBootBackend(spec image.Spec, prof Profile, isOCI bool, opts Options) (Backend, error) {
	candidates := opts.Backends
	if len(candidates) == 0 {
		candidates = DetectBackends(opts)
	}
	if len(candidates) == 0 {
		bin, _, _ := qemu.BootDefaultsForArch(spec.Arch)
		return "", fmt.Errorf("no VMM backend found: %s", qemu.InstallHint(bin))
	}
	var lastReason string
	for _, be := range candidates {
		if isOCI && be == BackendFirecracker {
			continue
		}
		if !prof.SupportsBackend(be) {
			continue
		}
		if reason := hostPrereqSkip(spec, be, opts); reason != "" {
			lastReason = reason
			if len(opts.Backends) == 1 {
				return "", fmt.Errorf("backend %s unavailable: %s", be, reason)
			}
			continue
		}
		return be, nil
	}
	if lastReason != "" {
		return "", fmt.Errorf("no usable backend for %s: %s", spec.ID(), lastReason)
	}
	return "", fmt.Errorf("no usable backend for %s (requested=%v)", spec.ID(), opts.Backends)
}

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
	tmpDir, err := shortSocketTempDir("ost-qemu-")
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
		cleanupBD, err := startGuestBDUnix(nbdSock, diskSrc)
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
	if sshPort <= 0 {
		sshPort, err = qemubuild.FreeTCPPort()
		if err != nil {
			runCleanups()
			return nil, err
		}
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

	args := buildQEMUArgs(spec, img, prof, overlay, diskDriveArg, ideDriveArg, sshPort, serialLog, opts)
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

	addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	sc, bootDur, err := dialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, "tcp", addr)
	}, prof, logf)
	if err != nil {
		select {
		case qerr := <-exited:
			err = formatQEMUEarlyExit(qerr, qemuOut.String())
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
			gracefulPoweroff(sc, prof.PoweroffCmd)
			_ = sc.Close()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				vm.Kill()
				<-exited
			}
			runCleanups()
			return nil
		},
	}, nil
}

func buildQEMUArgs(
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
	if spec.OS == "redox" {
		// Redox's ided (PCI IDE) driver is broken on the 0.9.0 nightlies:
		// the root filesystem mounts but the boot stalls before services
		// start. It boots fine on q35, where the same -drive if=ide lands
		// on the ich9 AHCI controller instead.
		machine = strings.Replace(machine, "type=pc,", "type=q35,", 1)
	}
	if spec.OS == "android" {
		machine += ",vmport=off"
	}
	if spec.OS == "fuchsia" && spec.Arch == "arm64" {
		// Zircon arm64 requires GICv3 and a low-memory PCIe ECAM window
		// (matching Fuchsia's ffx emulator_flags.json.template).
		if !strings.Contains(machine, "gic-version=") {
			machine += ",gic-version=3"
		}
		machine += ",highmem-ecam=off"
	}
	args := []string{
		"-name", "ostopia-" + spec.ID(),
		"-machine", machine,
		"-cpu", cpu,
		"-smp", strconv.Itoa(prof.CPUs),
		"-m", strconv.Itoa(prof.RAMMB),
		"-nodefaults",
	}
	hasRNG := false
	if spec.OS == "android" {
		hasRNG = true
		args = append(args,
			"-device", "virtio-vga",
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
	if spec.OS == "reactos" {
		// ReactOS always needs VGA (Bochs VBE) even when running headless.
		args = append(args, "-device", "VGA")
	}
	if (spec.Arch == "arm64" || spec.Arch == "riscv64") && !hasRNG {
		// Provide hardware entropy for UEFI and Linux under TCG emulation.
		hasRNG = true
		args = append(args, "-device", "virtio-rng-pci")
	}

	wantGUI := opts.GUI || opts.VNC != ""
	if wantGUI && spec.Arch != "s390x" && spec.Arch != "ppc64" && spec.Arch != "riscv64" {
		if spec.OS != "plan9" {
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
		case "reactos":
			// ReactOS configures VGA above and attaches piix3-usb-uhci after
			// virtio-net-pci below so PCI slot numbering stays stable.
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
				// Redox's consoles render in VGA text mode via vesad, which
				// virtio-vga does not feed to the VNC display; a standard VGA
				// adapter shows them. The bootloader bootsplash before the
				// kernel also only reads keys through BIOS int16, so it needs
				// the i8042 PS/2 keyboard that -nodefaults removed (VNC input
				// reaches it; the USB keyboard stays for the running OS).
				gpuDev = "VGA"
				args = append(args,
					"-device", gpuDev,
					"-device", "i8042",
				)
				if !hasRNG {
					args = append(args, "-device", "virtio-rng-pci")
				}
				args = append(args,
					"-device", "qemu-xhci",
					"-device", "usb-kbd",
					"-device", "usb-tablet",
				)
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
		args = append(args,
			"-drive", diskDriveArg,
			"-device", "virtio-blk-pci,drive=hd0",
		)
	}

	switch prof.NICModel {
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
		if spec.OS == "reactos" {
			// Match thv-kvm's VirtIO 1.0 Modern PCI device ID (1af4:1041).
			nicDev = "virtio-net-pci,netdev=net0,disable-legacy=on"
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
			args = append(args, "-initrd", img.Initrd)
		}
		kargs := prof.KernelArgs
		if wantGUI {
			if spec.OS == "plan9" {
				kargs = strings.TrimSpace(kargs + " ostopiagui=1 vgasize=1280x800x32 monitor=vesa mouseport=ps2")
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

func dialSSHReady(
	ctx context.Context,
	startTime time.Time,
	dialFn func(context.Context) (net.Conn, error),
	prof Profile,
	logf func(string, ...any),
) (*ssh.Client, time.Duration, error) {
	sshCfg := &ssh.ClientConfig{
		User:            prof.SSHUser,
		Auth:            prof.sshAuthMethods(),
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         30 * time.Second,
	}
	var lastErr error
	for {
		if ctx.Err() != nil {
			return nil, 0, fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		}
		nc, err := dialFn(ctx)
		if err == nil {
			_ = nc.SetDeadline(time.Now().Add(30 * time.Second))
			c, chans, reqs, serr := ssh.NewClientConn(nc, "guest:22", sshCfg)
			if serr == nil {
				_ = nc.SetDeadline(time.Time{})
				sc := ssh.NewClient(c, chans, reqs)
				dur := time.Since(startTime)
				logf("SSH connected in %v", dur.Round(10*time.Millisecond))
				return sc, dur, nil
			}
			nc.Close()
			lastErr = serr
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, 0, fmt.Errorf("SSH not ready before timeout (last error: %v)", lastErr)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func gracefulPoweroff(sc *ssh.Client, poweroffCmd string) {
	if sc == nil || poweroffCmd == "" {
		return
	}
	poDone := make(chan struct{})
	go func() {
		defer close(poDone)
		_, _ = runSSHCmd(sc, poweroffCmd)
	}()
	select {
	case <-poDone:
	case <-time.After(2 * time.Second):
	}
}

// shortSocketTempDir creates a temporary directory with a short path so Unix
// domain sockets (like hd0-nbd.sock) stay well below macOS's 104-byte sun_path
// limit even when $TMPDIR is under /var/folders/...
func shortSocketTempDir(prefix string) (string, error) {
	if len(os.TempDir()) > 40 {
		if st, err := os.Stat("/tmp"); err == nil && st.IsDir() {
			return os.MkdirTemp("/tmp", prefix+"*")
		}
	}
	return os.MkdirTemp("", prefix+"*")
}

func formatQEMUEarlyExit(qerr error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return fmt.Errorf("QEMU exited early: %v", qerr)
	}
	hint := ""
	switch {
	case strings.Contains(msg, "unsupported machine type") || strings.Contains(msg, "Property") && strings.Contains(msg, "not found"):
		hint = "\nHint: your QEMU installation may be too old (on macOS, try: brew upgrade qemu)"
	case strings.Contains(msg, "x-aix-vscsi-id") || strings.Contains(msg, "aix-compat"):
		hint = "\nHint: AIX 7.3 requires OStopia's patched qemu-system-ppc64 (built via vmm/qemu/Dockerfile.qemu)"
	case strings.Contains(msg, "Could not access KVM"):
		hint = "\nHint: /dev/kvm is not accessible; check permissions or add your user to the kvm group"
	}
	return fmt.Errorf("QEMU exited early (%v): %s%s", qerr, msg, hint)
}
