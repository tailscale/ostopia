// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package vmboot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
)

// BuildTHVArgs constructs the thv command-line arguments for booting img on
// either thv-kvm (nitro == false) or thv-nitro (nitro == true).
func BuildTHVArgs(
	spec image.Spec,
	img *image.Image,
	prof Profile,
	opts Options,
	nitro bool,
	bootMode BootMode,
	nbdSock, tapName, serialLog, displaySock string,
) []string {
	wantGUI := !nitro && (opts.GUI || displaySock != "")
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

	cpus := prof.CPUs
	if nitro && cpus%2 != 0 {
		cpus++
	}
	if nitro && cpus < 2 {
		cpus = 2
	}
	cpuArg := fmt.Sprintf("boot=%d", cpus)
	if !nitro && prof.THVHyperV {
		cpuArg += ",kvm_hyperv=on"
	}
	args = append(args,
		"--cpus", cpuArg,
		"--memory", fmt.Sprintf("size=%dM", prof.RAMMB),
	)
	if !nitro {
		args = append(args, "--guest-reset-action=exit-vmm")
		var platformParts []string
		// GUI mode requires PCI for bochs-display and virtio-input, so omit
		// pci=off when starting a graphical session, while preserving other
		// platform flags such as virtio_transitional=on.
		if prof.THVPlatform != "" && spec.Arch == "amd64" && (!wantGUI || prof.THVPlatform != "pci=off") {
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
			args = append(args, "--display", fmt.Sprintf("socket=%s,width=%d,height=%d", displaySock, w, h))
		}
	}

	diskArg := "path=nbd+unix://" + nbdSock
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
				cmdline = strings.ReplaceAll(cmdline, "root=lun1:0:0", "root=lun2:0:0")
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
		fw := FindFirmware(opts.FirmwareDir, "bios-256k.bin")
		if fw == "" {
			return nil
		}
		args = append(args, "--firmware", fw)
	case BootUEFI:
		if nitro {
			// thv embeds NitroBoot.efi (x86_64 and AArch64) directly, so omit
			// --firmware and let thv use its built-in image.
		} else {
			fwName := "CLOUDHV.fd"
			if spec.Arch == "arm64" {
				fwName = "CLOUDHV_EFI.fd"
			}
			fw := FindFirmware(opts.FirmwareDir, fwName)
			if fw == "" {
				return nil
			}
			args = append(args, "--firmware", fw)
		}
	}
	return args
}

// FindFirmware searches dir and common host directories for firmware file name.
func FindFirmware(dir, name string) string {
	candidates := []string{}
	if dir != "" {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	home := UserHome()
	candidates = append(candidates,
		filepath.Join(home, ".cache", "thv", name),
		filepath.Join(home, "src", "nitrosand", "efi", name),
		filepath.Join("/usr/share/seabios", name),
		filepath.Join("/usr/share/thv", name),
		filepath.Join("/usr/share/cloud-hypervisor", name),
		filepath.Join("/usr/local/share/thv", name),
		filepath.Join(home, "src", "thv", name),
		filepath.Join(home, "src", "thv", "firmware", name),
		filepath.Join("/opt/nitro-sandbox", name),
	)
	for _, p := range candidates {
		if FileExists(p) {
			return p
		}
	}
	return ""
}

// CreateEphemeralTAP creates a temporary TAP interface owned by the current
// user and returns its name along with a cleanup callback that deletes it.
func CreateEphemeralTAP(ctx context.Context) (name string, cleanup func(), err error) {
	var rb [4]byte
	_, _ = rand.Read(rb[:])
	name = "ost" + hex.EncodeToString(rb[:])[:8]

	uid := strconv.Itoa(os.Getuid())
	run := func(args ...string) error {
		if out, err := exec.CommandContext(ctx, "sudo", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("sudo %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := run("ip", "tuntap", "add", "dev", name, "mode", "tap", "user", uid, "vnet_hdr"); err != nil {
		return "", nil, err
	}
	if err := run("ip", "link", "set", name, "up"); err != nil {
		_ = exec.Command("sudo", "ip", "link", "del", name).Run()
		return "", nil, err
	}
	cleanup = func() {
		_ = exec.Command("sudo", "ip", "link", "del", name).Run()
	}
	return name, cleanup, nil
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
	nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
	cleanupBD, err := StartGuestBDUnix(nbdSock, diskSrc)
	if err != nil {
		runCleanups()
		return nil, err
	}
	cleanups = append(cleanups, cleanupBD)

	tapName, cleanupTAP, err := CreateEphemeralTAP(bootCtx)
	if err != nil {
		runCleanups()
		return nil, fmt.Errorf("creating TAP for guestnet: %w", err)
	}
	cleanups = append(cleanups, cleanupTAP)

	if os.Getenv(guestnet.BestEffortIsolationEnv) == "" {
		_ = os.Setenv(guestnet.BestEffortIsolationEnv, "true")
	}
	tapLink, err := guestnet.NewTAPLink(tapName)
	if err != nil {
		runCleanups()
		return nil, fmt.Errorf("opening guestnet TAPLink on %s: %w", tapName, err)
	}
	gn, err := guestnet.New(guestnet.Config{
		Link: tapLink,
		Logf: func(format string, args ...any) {
			logf("guestnet: "+format, args...)
		},
	})
	if err != nil {
		tapLink.Close()
		runCleanups()
		return nil, fmt.Errorf("starting guestnet: %w", err)
	}
	cleanups = append(cleanups, func() { _ = gn.Close() })

	wantGUI := opts.GUI || opts.DisplaySocket != ""
	if nitro && wantGUI {
		runCleanups()
		return nil, fmt.Errorf("thv-nitro does not support --gui; use --backend=thv-kvm or --backend=qemu")
	}
	displaySock := ""
	if wantGUI || (!nitro && spec.OS == "android") {
		// Android requires a display device (/dev/dri/card0) for SurfaceFlinger
		// even when booting headless, matching QEMU's always-on virtio-vga.
		displaySock = opts.DisplaySocket
		if displaySock == "" {
			displaySock = filepath.Join(tmpDir, "thv-display.sock")
		}
	}

	serialLog := filepath.Join(tmpDir, "serial.log")
	bootMode := prof.THVKVMBoot
	if nitro {
		bootMode = prof.THVNitro
	}
	args := BuildTHVArgs(spec, img, prof, opts, nitro, bootMode, nbdSock, tapName, serialLog, displaySock)
	if args == nil {
		runCleanups()
		return nil, fmt.Errorf("missing required firmware or kernel for %s (%s)", spec.ID(), bootMode)
	}
	logf("running: %s %s", opts.THVBin, strings.Join(args, " "))

	cmd := exec.Command(opts.THVBin, args...)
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
	exited := make(chan error, 1)
	dialCtx, cancelDial := context.WithCancel(bootCtx)
	defer cancelDial()
	go func() {
		exited <- cmd.Wait()
		cancelDial()
	}()

	sc, bootDur, err := DialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
		return gn.DialGuest(dctx, 22)
	}, prof, logf)
	if err != nil {
		_ = cmd.Process.Kill()
		<-exited
		runCleanups()
		return nil, err
	}

	// Expose a localhost TCP forwarder to guest :22 so standard ssh/scp/mote
	// work on thv-kvm and thv-nitro identically to QEMU.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", wantSSHPort))
	if err != nil {
		_ = sc.Close()
		_ = cmd.Process.Kill()
		<-exited
		runCleanups()
		return nil, fmt.Errorf("listening local SSH forwarder: %w", err)
	}
	sshPort := ln.Addr().(*net.TCPAddr).Port
	cleanups = append(cleanups, func() { _ = ln.Close() })
	go serveTCPForward(ln, func(dctx context.Context) (net.Conn, error) {
		return gn.DialGuest(dctx, 22)
	})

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
			GracefulPoweroff(sc, prof.PoweroffCmd)
			_ = sc.Close()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-exited
			}
			runCleanups()
			return nil
		},
	}, nil
}
