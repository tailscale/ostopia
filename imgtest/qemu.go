// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
)

func runQEMU(ctx context.Context, img *image.Image, prof Profile, opts Options, res *Result, logf func(string, ...any)) error {
	tmpDir, err := os.MkdirTemp("", "ostopia-test-qemu-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Always boot from an ephemeral COW overlay so the built disk.qcow2 is never modified.
	overlay := filepath.Join(tmpDir, "overlay.qcow2")
	qemuImg := qemu.ResolveBin("qemu-img")
	if out, err := exec.CommandContext(ctx, qemuImg, "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", img.Disk, overlay).CombinedOutput(); err != nil {
		return fmt.Errorf("creating COW overlay: %w (%s)", err, string(out))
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

	args := []string{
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
		args = append(args, "-drive", fmt.Sprintf("file=%s,format=qcow2,if=ide,cache=writeback", overlay))
	case DiskVirtioSCSI:
		args = append(args,
			"-device", "virtio-scsi-pci,id=scsi0",
			"-device", "scsi-hd,drive=hd0,bus=scsi0.0",
			"-drive", fmt.Sprintf("id=hd0,file=%s,format=qcow2,if=none,cache=writeback", overlay),
		)
	case DiskVirtioCCW:
		args = append(args,
			"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", overlay),
			"-device", "virtio-blk-ccw,drive=hd0",
		)
	default:
		args = append(args,
			"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", overlay),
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

	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, nil, logf)
	if err != nil {
		return err
	}
	defer func() {
		_ = vm.Wait(5 * time.Second)
	}()

	addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	err = dialAndRunChecks(ctx, start, func(dctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dctx, "tcp", addr)
	}, prof, res, logf)
	if err != nil {
		vm.Kill()
		res.SerialTail = readSerialTail(serialLog, 2048)
		return err
	}
	return nil
}
