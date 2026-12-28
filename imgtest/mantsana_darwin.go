// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && arm64

package imgtest

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/ostopia/vmm/mantsana"
	"github.com/tailscale/ostopia/vmm/mantsana/vzvm"
	"github.com/tailscale/tb/guestbd"
)

func runMantsana(ctx context.Context, img *image.Image, imgDir string, diskSrc guestbd.BaseImageSource, prof vmboot.Profile, opts Options, res *Result, logf func(string, ...any)) error {
	tmpDir, err := vmboot.ShortSocketTempDir("ost-m-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	var beRec *bootExtentRecorder
	bdSrc := diskSrc
	if bdSrc == nil && opts.RecordBootExtents {
		beRec = newBootExtentRecorder(img.Disk)
		bdSrc = beRec.Source()
	}

	serialLog := filepath.Join(tmpDir, "serial.log")
	serialFile, err := os.Create(serialLog)
	if err != nil {
		return err
	}
	defer serialFile.Close()

	start := time.Now()
	vm, err := mantsana.Start(ctx, mantsana.Config{
		Name:        res.Spec.ID(),
		TartDir:     filepath.Dir(img.Disk),
		DiskSource:  bdSrc,
		CPUs:        prof.CPUs,
		MemoryBytes: uint64(prof.RAMMB) << 20,
		Dir:         filepath.Join(tmpDir, "vm"),
		Backend:     &vzvm.Backend{},
		Console:     serialFile,
		Logf:        logf,
	})
	if err != nil {
		return fmt.Errorf("starting mantsana VM: %w", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		vm.Stop(sctx)
	}()

	err = dialAndRunChecks(ctx, start, func(dctx context.Context) (net.Conn, error) {
		select {
		case <-vm.Done():
			return nil, fmt.Errorf("mantsana VM exited early: %v", vm.Err())
		default:
		}
		return vm.Net().DialGuest(dctx, 22)
	}, prof, res, logf)
	if err != nil {
		res.SerialTail = vmboot.ReadSerialTail(serialLog, 2048)
		if res.SerialTail != "" {
			logf("serial tail:\n%s", res.SerialTail)
		}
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
