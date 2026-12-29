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
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/guestbd"
)

func runQEMU(ctx context.Context, img *image.Image, imgDir string, diskSrc guestbd.BaseImageSource, prof vmboot.Profile, opts Options, res *Result, logf func(string, ...any)) error {
	tmpDir, err := vmboot.ShortSocketTempDir("ost-test-qemu-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	var (
		diskDriveArg string
		ideDriveArg  string
		beRec        *bootExtentRecorder
		overlay      string
	)
	if diskSrc != nil || opts.RecordBootExtents {
		// Serve the logical disk via an in-process guestbd NBD Unix socket so
		// guestbd provides an ephemeral writable snapshot over either a lazy
		// OCI disk or a local disk (with optional boot-extents recording).
		src := diskSrc
		if src == nil {
			beRec = newBootExtentRecorder(img.Disk)
			src = beRec.Source()
		}
		nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
		cleanupBD, err := vmboot.StartGuestBDUnix(nbdSock, src)
		if err != nil {
			return err
		}
		defer cleanupBD()
		diskDriveArg = fmt.Sprintf("driver=nbd,server.type=unix,server.path=%s,if=none,id=hd0,cache=writeback", nbdSock)
		ideDriveArg = fmt.Sprintf("driver=nbd,server.type=unix,server.path=%s,if=ide,cache=writeback", nbdSock)
	} else {
		// Always boot from an ephemeral COW overlay so the built disk.qcow2 is never modified.
		overlay = filepath.Join(tmpDir, "overlay.qcow2")
		qemuImg := qemu.ResolveBin("qemu-img")
		if out, err := exec.CommandContext(ctx, qemuImg, "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", img.Disk, overlay).CombinedOutput(); err != nil {
			return fmt.Errorf("creating COW overlay: %w (%s)", err, string(out))
		}
		diskDriveArg = fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", overlay)
		ideDriveArg = fmt.Sprintf("file=%s,format=qcow2,if=ide,cache=writeback", overlay)
	}

	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "serial.log")

	bin, _, _ := qemu.BootDefaultsForArch(res.Spec.Arch)
	if opts.QEMUBin != "" && (res.Spec.Arch == "amd64" || res.Spec.Arch == "386") {
		bin = opts.QEMUBin
	}
	if _, err := exec.LookPath(qemu.ResolveBin(bin)); err != nil {
		return fmt.Errorf("%s", qemu.InstallHint(bin))
	}

	args := vmboot.BuildQEMUArgs(res.Spec, img, prof, overlay, diskDriveArg, ideDriveArg, sshPort, serialLog, opts.Options)

	start := time.Now()
	var qemuOut bytes.Buffer
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, &qemuOut, logf)
	if err != nil {
		return err
	}

	// Fail fast if QEMU exits unexpectedly before SSH checks finish.
	checkCtx, cancelCheck := context.WithCancel(ctx)
	defer cancelCheck()
	exited := make(chan error, 1)
	go func() {
		exited <- <-vm.Done
		cancelCheck()
	}()
	defer func() {
		select {
		case <-exited:
		default:
			vm.Kill()
			<-exited
		}
	}()

	if prof.NoSSH {
		dur, werr := vmboot.WaitForSerialReady(checkCtx, start, serialLog, prof.SerialReady)
		if werr != nil {
			if ctx.Err() == nil {
				select {
				case qerr := <-exited:
					exited <- qerr
					werr = vmboot.FormatQEMUEarlyExit(qerr, qemuOut.String())
				default:
				}
			}
			res.SerialTail = vmboot.ReadSerialTail(serialLog, 2048)
			return werr
		}
		res.BootToSSH = dur
		res.Uname = prof.SerialReady
		if beRec != nil {
			p, berr := beRec.WriteArchive(imgDir, img, res.BootToSSH, logf)
			if berr != nil {
				return berr
			}
			res.BootExtentsPath = p
		}
		return nil
	}

	addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	err = dialAndRunChecks(checkCtx, start, func(dctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, "tcp", addr)
	}, prof, res, logf)
	if err != nil {
		if ctx.Err() == nil {
			select {
			case qerr := <-exited:
				exited <- qerr
				err = vmboot.FormatQEMUEarlyExit(qerr, qemuOut.String())
			default:
			}
		}
		res.SerialTail = vmboot.ReadSerialTail(serialLog, 2048)
		if res.SerialTail != "" {
			logf("serial tail:\n%s", res.SerialTail)
		}
		return err
	}
	select {
	case qerr := <-exited:
		exited <- qerr
	case <-time.After(15 * time.Second):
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
