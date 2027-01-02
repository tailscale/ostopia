// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux || windows || darwin

package vmboot

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
	"golang.org/x/crypto/ssh"
)

// BuildTHVArgs constructs the thv command-line arguments for booting img on
// either thv-kvm / Windows WHPX (nitro == false) or thv-nitro (nitro == true).
//
// nbdSock may be either a bare Unix socket path (prefixed with "nbd+unix://")
// or an explicit NBD URI such as "nbd://127.0.0.1:10809". displaySock may be
// either a bare Unix deskipc socket path (prefixed with "socket=") or an
// explicit thv --display mode fragment such as "vnc=127.0.0.1:5901" or "gui=on".
func BuildTHVArgs(
	spec image.Spec,
	img *image.Image,
	prof Profile,
	opts Options,
	nitro bool,
	bootMode BootMode,
	nbdSock, tapName, serialLog, displaySock string,
) []string {
	return buildTHVArgsForOS(runtime.GOOS, spec, img, prof, opts, nitro, bootMode, nbdSock, tapName, serialLog, displaySock)
}

func buildTHVArgsForOS(
	hostOS string,
	spec image.Spec,
	img *image.Image,
	prof Profile,
	opts Options,
	nitro bool,
	bootMode BootMode,
	nbdSock, tapName, serialLog, displaySock string,
) []string {
	cpus := prof.CPUs
	if opts.CPUs > 0 {
		cpus = opts.CPUs
	}
	ramMB := prof.RAMMB
	if opts.RAMMB > 0 {
		ramMB = opts.RAMMB
	}
	if bootMode == BootMacOSVZ {
		if hostOS != "darwin" || nitro || img == nil || img.Disk == "" {
			return nil
		}
		diskArg := "path=nbd+unix://" + nbdSock
		if strings.HasPrefix(nbdSock, "nbd://") || strings.HasPrefix(nbdSock, "nbd+unix://") {
			diskArg = "path=" + nbdSock
		}
		return []string{
			"--macos-vz", "dir=" + filepath.Dir(img.Disk),
			"--cpus", fmt.Sprintf("boot=%d", cpus),
			"--memory", fmt.Sprintf("size=%dM", ramMB),
			"--disk", diskArg,
			"--net", fmt.Sprintf("tap=%s,mac=%s", tapName, guestnet.DefaultGuestMAC.String()),
			"--console", "off",
			"--serial", "file=" + serialLog,
		}
	}

	isWindows := hostOS == "windows"
	if isWindows && !nitro && spec.OS == "freebsd" && spec.Arch == "amd64" && bootMode == BootPVH {
		// FreeBSD's xen_start32 PVH stub hangs early under Hyper-V WHPX, while
		// UEFI (CLOUDHV.fd) boots cleanly.
		bootMode = BootUEFI
	}

	wantGUI := !nitro && (opts.GUI || opts.VNC != "" || displaySock != "")
	var args []string
	if nitro {
		nitroOpt := ""
		if prof.NitroGPU {
			nitroOpt = "headless_gpu=on"
		}
		if nitroOpt != "" {
			args = append(args, "--nitro-sandbox="+nitroOpt)
		} else {
			args = append(args, "--nitro-sandbox")
		}
	}

	if nitro && cpus%2 != 0 {
		cpus++
	}
	if nitro && cpus < 2 {
		cpus = 2
	}
	cpuArg := fmt.Sprintf("boot=%d", cpus)
	if !nitro && (prof.THVHyperV || (spec.OS == "windows" && opts.Nested)) {
		cpuArg += ",kvm_hyperv=on"
	}
	if !nitro && prof.DisableCET && (spec.Arch == "amd64" || spec.Arch == "386") {
		cpuArg += ",cet=off"
	}
	if !nitro && prof.DisableSSE && (spec.Arch == "amd64" || spec.Arch == "386") {
		cpuArg += ",sse=off"
	}
	if !nitro && opts.Nested {
		cpuArg += ",nested=on"
	}
	args = append(args,
		"--cpus", cpuArg,
		"--memory", fmt.Sprintf("size=%dM", ramMB),
	)
	if !nitro {
		args = append(args, "--guest-reset-action=exit-vmm")
		var platformParts []string
		// GUI mode requires PCI for bochs-display and virtio-input, and Windows
		// WHPX hangs on x86_64 virtio-mmio (pci=off), so omit pci=off in both
		// cases while preserving flags such as virtio_transitional=on.
		omitPCIOff := wantGUI || isWindows
		if prof.THVPlatform != "" && spec.Arch == "amd64" && (!omitPCIOff || prof.THVPlatform != "pci=off") {
			platformParts = append(platformParts, prof.THVPlatform)
		}
		if wantGUI {
			platformParts = append(platformParts, "oem_strings=[io.systemd.credential:ostopia.gui=1]")
		}
		if len(platformParts) > 0 {
			args = append(args, "--platform", strings.Join(platformParts, ","))
		}
		if displaySock != "" {
			w := opts.DisplayWidth
			if w <= 0 {
				w = 1280
			}
			h := opts.DisplayHeight
			if h <= 0 {
				h = 800
			}
			dispSpec := displaySock
			if !strings.Contains(dispSpec, "=") {
				dispSpec = "socket=" + dispSpec
			}
			args = append(args, "--display", fmt.Sprintf("%s,width=%d,height=%d", dispSpec, w, h))
		}
	}

	diskArg := "path=nbd+unix://" + nbdSock
	if strings.HasPrefix(nbdSock, "nbd://") || strings.HasPrefix(nbdSock, "nbd+unix://") {
		diskArg = "path=" + nbdSock
	}
	diskBus := prof.THVDiskBus
	if diskBus == "" {
		diskBus = prof.DiskBus
	}
	switch diskBus {
	case DiskVirtioSCSI:
		diskArg += ",scsi=on"
	case DiskIDE:
		diskArg += ",ide=on"
	}
	args = append(args,
		"--disk", diskArg,
		"--net", fmt.Sprintf("tap=%s,mac=%s", tapName, guestnet.DefaultGuestMAC.String()),
		"--console", "off",
		"--serial", "file="+serialLog,
	)

	switch bootMode {
	case BootDirectKernel, BootPVH, BootMultiboot1:
		k := img.Kernel
		if nitro && img.EFIKernel != "" && (spec.Arch == "arm64" || spec.OS == "serenity") {
			k = img.EFIKernel
		}
		if k == "" {
			return nil
		}
		args = append(args, "--kernel", k)
		if img.Initrd != "" {
			args = append(args, "--initramfs", img.Initrd)
		}
		cmdline := prof.KernelArgs
		if nitro && spec.Arch == "arm64" {
			// ARM64 Nitro Sandboxes expose ttyS0 UART.
			cmdline = strings.ReplaceAll(cmdline, "console=ttyAMA0", "console=ttyS0")
		}
		if wantGUI {
			if spec.OS == "plan9" {
				cmdline = strings.TrimSpace(cmdline + " ostopiagui=1 vgasize=1280x800x32 monitor=vesa mouseport=ps2")
			} else if spec.OS == "inferno" {
				cmdline = strings.TrimSpace(cmdline + " ostopiagui=1 vgasize=1280x800x32")
			} else if spec.OS == "serenity" {
				// Unlike QEMU (which adds qemu-xhci ahead of virtio-blk-pci in GUI
				// mode), thv keeps virtio-blk at lun1:0:0 when --display is attached.
				cmdline = strings.ReplaceAll(cmdline, "graphics_subsystem_mode=off ", "")
				cmdline = strings.ReplaceAll(cmdline, "system_mode=text", "system_mode=graphical")
			} else if cmdline != "" {
				cmdline += " ostopia.gui=1"
			}
		}
		if cmdline != "" {
			args = append(args, "--cmdline", cmdline)
		}
	case BootBIOS:
		fw := findFirmwareForTHV(opts.FirmwareDir, opts.THVBin, "bios-256k.bin")
		if fw == "" {
			return nil
		}
		args = append(args, "--firmware", fw)
	case BootUEFI:
		if nitro {
			// thv embeds NitroBoot.efi (x86_64 and AArch64) directly, so omit
			// --firmware and let thv use its built-in image.
		} else if opts.FirmwareDir != "" {
			fwName := "CLOUDHV.fd"
			if spec.Arch == "arm64" {
				fwName = "CLOUDHV_EFI.fd"
			}
			fw := filepath.Join(opts.FirmwareDir, fwName)
			if !FileExists(fw) {
				return nil
			}
			args = append(args, "--firmware", fw)
		} else {
			// thv embeds CLOUDHV.fd (x86_64) and CLOUDHV_EFI.fd (aarch64)
			// directly so no external UEFI firmware files are needed by default.
			args = append(args, "--firmware", "uefi")
		}
	}
	return args
}

// FindFirmware searches dir and common host directories for firmware file name.
func FindFirmware(dir, name string) string {
	return findFirmwareForTHV(dir, "", name)
}

func findFirmwareForTHV(dir, thvBin, name string) string {
	var candidates []string
	if dir != "" {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	if thvBin != "" {
		thvDir := filepath.Dir(thvBin)
		candidates = append(candidates,
			filepath.Join(thvDir, name),
			filepath.Join(thvDir, "firmware", name),
		)
		// Also check the repo root when thvBin lives under target/release/thv.
		if repoRoot := filepath.Dir(filepath.Dir(thvDir)); repoRoot != "" && repoRoot != thvDir {
			candidates = append(candidates,
				filepath.Join(repoRoot, name),
				filepath.Join(repoRoot, "firmware", name),
			)
		}
	}
	home := UserHome()
	candidates = append(candidates,
		filepath.Join(home, ".cache", "thv", name),
		filepath.Join(home, "src", "github.com", "tailscale", "thv", name),
		filepath.Join(home, "src", "github.com", "tailscale", "thv", "firmware", name),
		filepath.Join(home, "src", "thv", name),
		filepath.Join(home, "src", "thv", "firmware", name),
		filepath.Join(home, "src", "nitrosand", "efi", name),
		filepath.Join("/opt/homebrew/share/thv", name),
		filepath.Join("/opt/homebrew/share/cloud-hypervisor", name),
		filepath.Join("/usr/local/share/thv", name),
		filepath.Join("/usr/share/seabios", name),
		filepath.Join("/usr/share/thv", name),
		filepath.Join("/usr/share/cloud-hypervisor", name),
		filepath.Join("/opt/nitro-sandbox", name),
	)
	for _, p := range candidates {
		if FileExists(p) {
			return p
		}
	}
	return ""
}

func bootTHV(
	bootCtx context.Context,
	spec image.Spec,
	img *image.Image,
	diskSrc guestbd.BaseImageSource,
	wantSSHPort int,
	hooks *BootHooks,
	prof Profile,
	opts Options,
	nitro bool,
	logf func(string, ...any),
) (*RunningVM, error) {
	tmpDir, err := os.MkdirTemp("", "ostopia-boot-thv-*")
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

	if diskSrc == nil {
		diskSrc = guestbd.FileSource(img.Disk)
	}
	nbdURI, tapSpec, gn, extraFiles, transportCleanups, err := StartTHVTransport(bootCtx, tmpDir, diskSrc, logf)
	cleanups = append(cleanups, transportCleanups...)
	if err != nil {
		runCleanups()
		return nil, err
	}

	wantGUI := opts.GUI || opts.VNC != "" || opts.DisplaySocket != ""
	if nitro && wantGUI {
		runCleanups()
		return nil, fmt.Errorf("thv-nitro does not support --gui; use --backend=thv-kvm or --backend=qemu")
	}
	displaySpec, displaySock, vncReadyAddr, err := ResolveTHVDisplay(tmpDir, spec, opts, nitro)
	if err != nil {
		runCleanups()
		return nil, err
	}

	serialLog := filepath.Join(tmpDir, "serial.log")
	bootMode := prof.THVKVMBoot
	if nitro {
		bootMode = prof.THVNitro
	}
	args := BuildTHVArgs(spec, img, prof, opts, nitro, bootMode, nbdURI, tapSpec, serialLog, displaySpec)
	if args == nil {
		runCleanups()
		if !nitro && bootMode == BootUEFI {
			fwName := "CLOUDHV.fd"
			if spec.Arch == "arm64" {
				fwName = "CLOUDHV_EFI.fd"
			}
			return nil, fmt.Errorf("missing required UEFI firmware %s for %s (pass --firmware-dir or place %s in ~/.cache/thv/)", fwName, spec.ID(), fwName)
		}
		if !nitro && bootMode == BootBIOS {
			return nil, fmt.Errorf("missing required BIOS firmware bios-256k.bin for %s (pass --firmware-dir or place bios-256k.bin in ~/.cache/thv/)", spec.ID())
		}
		return nil, fmt.Errorf("missing required firmware or kernel for %s (%s)", spec.ID(), bootMode)
	}
	logf("running: %s %s", opts.THVBin, strings.Join(args, " "))

	cmd := exec.Command(opts.THVBin, args...)
	if len(extraFiles) > 0 {
		cmd.ExtraFiles = extraFiles
	}
	vmmLogPath := filepath.Join(tmpDir, "thv.log")
	if f, err := os.Create(vmmLogPath); err == nil {
		cmd.Stdout = f
		cmd.Stderr = f
		cleanups = append(cleanups, func() { _ = f.Close() })
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		runCleanups()
		return nil, fmt.Errorf("starting thv: %w", err)
	}
	if hooks != nil && hooks.OnSerialLog != nil {
		hooks.OnSerialLog(serialLog)
	}
	if vncReadyAddr != "" && hooks != nil && hooks.OnVNCReady != nil {
		hooks.OnVNCReady(vncReadyAddr)
	}

	exited := make(chan error, 1)
	dialCtx, cancelDial := context.WithCancel(bootCtx)
	defer cancelDial()
	go func() {
		exited <- cmd.Wait()
		cancelDial()
	}()

	var (
		sc      *ssh.Client
		bootDur time.Duration
	)
	if prof.NoSSH {
		bootDur, err = WaitForSerialReady(dialCtx, start, serialLog, prof.SerialReady)
	} else {
		sc, bootDur, err = DialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
			return gn.DialGuest(dctx, 22)
		}, prof, logf)
	}
	if err != nil {
		stopTHVProcess(cmd.Process, exited, 500*time.Millisecond)
		runCleanups()
		return nil, err
	}

	sshPort := 0
	if !prof.NoSSH {
		// Expose a localhost TCP forwarder to guest :22 so standard ssh/scp/mote
		// work on thv-kvm, Windows WHPX, and thv-nitro identically to QEMU.
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", wantSSHPort))
		if err != nil {
			_ = sc.Close()
			stopTHVProcess(cmd.Process, exited, 500*time.Millisecond)
			runCleanups()
			return nil, fmt.Errorf("listening local SSH forwarder: %w", err)
		}
		sshPort = ln.Addr().(*net.TCPAddr).Port
		cleanups = append(cleanups, func() { _ = ln.Close() })
		go serveTCPForward(ln, func(dctx context.Context) (net.Conn, error) {
			return gn.DialGuest(dctx, 22)
		})
	}

	be := BackendTHVKVM
	if nitro {
		be = BackendTHVNitro
	}
	return &RunningVM{
		Spec:          spec,
		Profile:       prof,
		Backend:       be,
		BootToSSH:     bootDur,
		SSHPort:       sshPort,
		SSHClient:     sc,
		DisplaySocket: displaySock,
		closeFn: func() error {
			if sc != nil {
				GracefulPoweroff(sc, prof.PoweroffCmd)
				_ = sc.Close()
				select {
				case <-exited:
				case <-time.After(10 * time.Second):
					stopTHVProcess(cmd.Process, exited, 500*time.Millisecond)
				}
			} else {
				stopTHVProcess(cmd.Process, exited, 500*time.Millisecond)
			}
			runCleanups()
			return nil
		},
	}, nil
}

// stopTHVProcess asks a running thv process to shut down cleanly with SIGINT
// on Unix so it can flush vCPU shutdown state and logs, falling back to Kill
// if it does not exit within grace.
func stopTHVProcess(proc *os.Process, exited <-chan error, grace time.Duration) {
	if runtime.GOOS != "windows" && grace > 0 {
		_ = proc.Signal(os.Interrupt)
		select {
		case <-exited:
			return
		case <-time.After(grace):
		}
	}
	_ = proc.Kill()
	<-exited
}
