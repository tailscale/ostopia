// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package imgtest

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
)

func runTHV(ctx context.Context, img *image.Image, imgDir string, diskSrc guestbd.BaseImageSource, prof vmboot.Profile, opts Options, nitro bool, res *Result, logf func(string, ...any)) error {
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
	cleanupBD, err := vmboot.StartGuestBDUnix(nbdSock, bdSrc)
	if err != nil {
		return err
	}
	defer cleanupBD()

	// Create an ephemeral TAP device for guestnet.
	tapName, cleanupTAP, err := vmboot.CreateEphemeralTAP(ctx)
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
	if wantGUI || (!nitro && res.Spec.OS == "android") {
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

	args := vmboot.BuildTHVArgs(res.Spec, img, prof, opts.Options, nitro, bootMode, nbdSock, tapName, serialLog, displaySock)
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
			if vmmTail := vmboot.ReadSerialTail(vmmLogPath, 2000); vmmTail != "" {
				logf("thv log:\n%s", vmmTail)
			}
		}
		tail := vmboot.ReadSerialTail(serialLog, 1500)
		if tail == "" && vmmLog != nil {
			tail = vmboot.ReadSerialTail(vmmLogPath, 1500)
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
