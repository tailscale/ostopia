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
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
)

func runQEMU(ctx context.Context, img *image.Image, imgDir string, prof Profile, opts Options, res *Result, logf func(string, ...any)) error {
	tmpDir, err := os.MkdirTemp("", "ostopia-test-qemu-*")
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
	if opts.RecordBootExtents {
		// Serve the logical disk via an in-process guestbd NBD Unix socket so
		// guestbd provides an ephemeral writable snapshot while recording
		// every 4 KiB base-image page read during boot.
		beRec = newBootExtentRecorder(img.Disk)
		nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
		cleanupBD, err := startGuestBDUnix(nbdSock, beRec.Source())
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

	bin, machine, cpu := qemu.DefaultsForArch(res.Spec.Arch)
	if opts.QEMUBin != "" && (res.Spec.Arch == "amd64" || res.Spec.Arch == "386") {
		bin = opts.QEMUBin
	}

	var args []string
	if res.Spec.OS == "aix" && res.Spec.Arch == "ppc64" {
		if opts.RecordBootExtents {
			// Replace the -drive arg in aix.QEMUArgs with our NBD drive.
			args = aix.QEMUArgs("ostopia-test-"+res.ImageID, img.Disk, qemu.AIX73VSCSIID, prof.RAMMB, prof.CPUs, sshPort, "file:"+serialLog)
			for i := range args {
				if i > 0 && args[i-1] == "-drive" && strings.Contains(args[i], "id=hd0") {
					args[i] = diskDriveArg
				}
			}
		} else {
			args = aix.QEMUArgs("ostopia-test-"+res.ImageID, overlay, qemu.AIX73VSCSIID, prof.RAMMB, prof.CPUs, sshPort, "file:"+serialLog)
		}
	} else {
		args = []string{
			"-name", "ostopia-test-" + res.ImageID,
			"-machine", machine,
			"-cpu", cpu,
			"-smp", strconv.Itoa(prof.CPUs),
			"-m", strconv.Itoa(prof.RAMMB),
			"-nodefaults",
		}

		// Disk attachment.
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

		// NIC attachment with SLIRP SSH forwarding.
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
			args = append(args,
				"-device", "virtio-net-pci,netdev=net0",
				"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
			)
		}

		// Direct kernel / initrd / cmdline when configured.
		if (prof.QEMUBoot == BootDirectKernel || prof.QEMUBoot == BootMultiboot1) && img.Kernel != "" {
			args = append(args, "-kernel", img.Kernel)
			if img.Initrd != "" {
				args = append(args, "-initrd", img.Initrd)
			}
			if prof.KernelArgs != "" {
				args = append(args, "-append", prof.KernelArgs)
			}
		}

		// Serial console.
		if res.Spec.Arch == "s390x" {
			args = append(args,
				"-device", "sclpconsole,chardev=con0",
				"-chardev", "file,id=con0,path="+serialLog,
			)
		} else {
			args = append(args, "-serial", "file:"+serialLog)
		}
		args = append(args, "-display", "none")
	}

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

	addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	err = dialAndRunChecks(checkCtx, start, func(dctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, "tcp", addr)
	}, prof, res, logf)
	if err != nil {
		select {
		case qerr := <-exited:
			exited <- qerr
			msg := strings.TrimSpace(qemuOut.String())
			if msg != "" {
				err = fmt.Errorf("QEMU exited early (%v): %s", qerr, msg)
			} else {
				err = fmt.Errorf("QEMU exited early: %v", qerr)
			}
		default:
		}
		res.SerialTail = readSerialTail(serialLog, 2048)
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
