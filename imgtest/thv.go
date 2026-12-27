// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package imgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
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

func runTHV(ctx context.Context, img *image.Image, imgDir string, diskSrc guestbd.BaseImageSource, prof Profile, opts Options, nitro bool, res *Result, logf func(string, ...any)) error {
	tmpDir, err := os.MkdirTemp("", "ostopia-test-thv-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Start in-process guestbd NBD server backed by either a lazy OCI disk or
	// the local read-only disk.qcow2.
	nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
	var beRec *bootExtentRecorder
	bdSrc := diskSrc
	if bdSrc == nil {
		bdSrc = guestbd.FileSource(img.Disk)
		if opts.RecordBootExtents {
			beRec = newBootExtentRecorder(img.Disk)
			bdSrc = beRec.Source()
		}
	}
	cleanupBD, err := startGuestBDUnix(nbdSock, bdSrc)
	if err != nil {
		return err
	}
	defer cleanupBD()

	// Create an ephemeral TAP device for guestnet.
	tapName, cleanupTAP, err := createEphemeralTAP(ctx)
	if err != nil {
		return fmt.Errorf("creating TAP for guestnet: %w", err)
	}
	defer cleanupTAP()

	// Allow best-effort isolation in dev/test environments whose kernel lacks
	// clsact/matchall tc filters.
	if os.Getenv(guestnet.BestEffortIsolationEnv) == "" {
		_ = os.Setenv(guestnet.BestEffortIsolationEnv, "true")
	}
	tapLink, err := guestnet.NewTAPLink(tapName)
	if err != nil {
		return fmt.Errorf("opening guestnet TAPLink on %s: %w", tapName, err)
	}
	gn, err := guestnet.New(guestnet.Config{
		Link: tapLink,
		Logf: func(format string, args ...any) {
			logf("guestnet: "+format, args...)
		},
	})
	if err != nil {
		tapLink.Close()
		return fmt.Errorf("starting guestnet: %w", err)
	}
	defer gn.Close()

	wantGUI := opts.GUI || opts.DisplaySocket != ""
	if nitro && wantGUI {
		return fmt.Errorf("thv-nitro does not support --gui; use --backend=thv-kvm or --backend=qemu")
	}
	displaySock := ""
	if wantGUI {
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

	args := buildTHVArgs(res.Spec, img, prof, opts, nitro, bootMode, nbdSock, tapName, serialLog, displaySock)
	if args == nil {
		return fmt.Errorf("missing required firmware or kernel for %s (%s)", res.ImageID, bootMode)
	}
	logf("running: %s %s", opts.THVBin, strings.Join(args, " "))

	cmd := exec.CommandContext(ctx, opts.THVBin, args...)
	var vmmLog *os.File
	vmmLogPath := filepath.Join(tmpDir, "thv.log")
	if f, err := os.Create(vmmLogPath); err == nil {
		vmmLog = f
		cmd.Stdout = f
		cmd.Stderr = f
		defer f.Close()
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting thv: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	err = dialAndRunChecks(ctx, start, func(dctx context.Context) (net.Conn, error) {
		select {
		case werr := <-done:
			return nil, fmt.Errorf("thv exited early: %v", werr)
		default:
		}
		return gn.DialGuest(dctx, 22)
	}, prof, res, logf)
	if err != nil {
		_ = cmd.Process.Kill()
		if opts.Verbose {
			for _, ev := range gn.Events.Recent() {
				logf("guestnet event: %+v", ev)
			}
			for _, fl := range gn.Flows.Recent() {
				logf("guestnet flow: %+v", fl)
			}
			if vmmTail := readSerialTail(vmmLogPath, 2000); vmmTail != "" {
				logf("thv log:\n%s", vmmTail)
			}
		}
		tail := readSerialTail(serialLog, 1500)
		if tail == "" && vmmLog != nil {
			tail = readSerialTail(vmmLogPath, 1500)
		}
		res.SerialTail = tail
		return err
	}
	if beRec != nil {
		p, err := beRec.WriteArchive(imgDir, img, res.BootToSSH, logf)
		if err != nil {
			return err
		}
		res.BootExtentsPath = p
	}
	return nil
}

func buildTHVArgs(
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
		// pci=off when starting a graphical session.
		if !wantGUI && prof.THVPlatform != "" && spec.Arch == "amd64" {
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
	switch prof.DiskBus {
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
		if nitro && spec.Arch == "arm64" && img.EFIKernel != "" {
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
			} else if cmdline != "" {
				cmdline += " ostopia.gui=1"
			}
		}
		if cmdline != "" {
			args = append(args, "--cmdline", cmdline)
		}
	case BootBIOS:
		fw := findFirmware(opts.FirmwareDir, "bios-256k.bin")
		if fw == "" {
			return nil
		}
		args = append(args, "--firmware", fw)
	case BootUEFI:
		if nitro {
			// On Nitro Sandbox, omit --kernel and let thv use --firmware if found
			// (or auto-discover NitroBoot.efi in its default search paths).
			if fw := findFirmware(opts.FirmwareDir, "NitroBoot.efi"); fw != "" {
				args = append(args, "--firmware", fw)
			}
		} else {
			fwName := "CLOUDHV.fd"
			if spec.Arch == "arm64" {
				fwName = "CLOUDHV_EFI.fd"
			}
			fw := findFirmware(opts.FirmwareDir, fwName)
			if fw == "" {
				return nil
			}
			args = append(args, "--firmware", fw)
		}
	}
	return args
}

func findFirmware(dir, name string) string {
	candidates := []string{}
	if dir != "" {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	home := userHome()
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
		if fileExists(p) {
			return p
		}
	}
	return ""
}

func createEphemeralTAP(ctx context.Context) (name string, cleanup func(), err error) {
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
	cleanupBD, err := startGuestBDUnix(nbdSock, diskSrc)
	if err != nil {
		runCleanups()
		return nil, err
	}
	cleanups = append(cleanups, cleanupBD)

	tapName, cleanupTAP, err := createEphemeralTAP(bootCtx)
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
	if wantGUI {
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
	args := buildTHVArgs(spec, img, prof, opts, nitro, bootMode, nbdSock, tapName, serialLog, displaySock)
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

	sc, bootDur, err := dialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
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
			gracefulPoweroff(sc, prof.PoweroffCmd)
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

func serveTCPForward(ln net.Listener, dial func(context.Context) (net.Conn, error)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(src net.Conn) {
			defer src.Close()
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			dst, err := dial(dctx)
			cancel()
			if err != nil {
				return
			}
			defer dst.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(dst, src); done <- struct{}{} }()
			go func() { _, _ = io.Copy(src, dst); done <- struct{}{} }()
			<-done
		}(c)
	}
}
