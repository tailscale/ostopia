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
	"github.com/tailscale/ostopia/vmm/mantsana"
	"github.com/tailscale/ostopia/vmm/mantsana/vzvm"
	"github.com/tailscale/tb/guestbd"
)

func runMantsana(ctx context.Context, img *image.Image, imgDir string, diskSrc guestbd.BaseImageSource, prof Profile, opts Options, res *Result, logf func(string, ...any)) error {
	tmpDir, err := shortSocketTempDir("ost-m-")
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
		res.SerialTail = readSerialTail(serialLog, 2048)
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

func bootMantsana(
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
	tmpDir, err := shortSocketTempDir("ost-m-")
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

	serialLog := filepath.Join(tmpDir, "serial.log")
	serialFile, err := os.Create(serialLog)
	if err != nil {
		runCleanups()
		return nil, err
	}
	cleanups = append(cleanups, func() { _ = serialFile.Close() })

	bdSrc := diskSrc
	if bdSrc == nil {
		bdSrc = guestbd.FileSource(img.Disk)
	}
	var readCounter diskReadCounter
	bdSrc = readCounter.Wrap(bdSrc)

	start := time.Now()
	vm, err := mantsana.Start(bootCtx, mantsana.Config{
		Name:        spec.ID(),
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
		runCleanups()
		return nil, fmt.Errorf("starting mantsana VM: %w", err)
	}
	if hooks != nil && hooks.OnSerialLog != nil {
		hooks.OnSerialLog(serialLog)
	}

	dialCtx, cancelDial := context.WithCancel(bootCtx)
	defer cancelDial()
	go func() {
		select {
		case <-vm.Done():
			cancelDial()
		case <-dialCtx.Done():
		}
	}()

	// Stream host-side guestbd NBD read progress while macOS boots so the UI
	// shows live activity even without an early kernel serial console.
	if hooks != nil && hooks.OnPhase != nil {
		go func() {
			tick := time.NewTicker(250 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-dialCtx.Done():
					return
				case <-tick.C:
					nb := readCounter.Bytes.Load()
					nr := readCounter.Reads.Load()
					elapsed := time.Since(start).Seconds()
					if nb > 0 {
						hooks.OnPhase(fmt.Sprintf("booting macOS... %.0f MiB read (%d ops, %.1fs)", float64(nb)/(1<<20), nr, elapsed))
					} else {
						hooks.OnPhase(fmt.Sprintf("starting macOS VM... (%.1fs)", elapsed))
					}
				}
			}
		}()
	}

	// Proxy VNC (guest Screen Sharing on :5900) over the requested Unix socket
	// or TCP address so ostopia web's noVNC client can connect directly.
	if opts.VNC != "" {
		cleanupVNC, err := startVNCForward(opts.VNC, prof.VNCPassword, func(dctx context.Context) (net.Conn, error) {
			return vm.Net().DialGuest(dctx, 5900)
		})
		if err != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			vm.Stop(sctx)
			cancel()
			runCleanups()
			return nil, err
		}
		cleanups = append(cleanups, cleanupVNC)
		if hooks != nil && hooks.OnVNCReady != nil {
			go func() {
				tick := time.NewTicker(time.Second)
				defer tick.Stop()
				for {
					dctx, cancel := context.WithTimeout(dialCtx, 2*time.Second)
					c, derr := vm.Net().DialGuest(dctx, 5900)
					cancel()
					if derr == nil {
						_ = c.Close()
						hooks.OnVNCReady(opts.VNC)
						return
					}
					select {
					case <-dialCtx.Done():
						return
					case <-tick.C:
					}
				}
			}()
		}
	}

	sc, bootDur, err := dialSSHReady(dialCtx, start, func(dctx context.Context) (net.Conn, error) {
		return vm.Net().DialGuest(dctx, 22)
	}, prof, logf)
	if err != nil {
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		vm.Stop(sctx)
		cancel()
		runCleanups()
		return nil, err
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", wantSSHPort))
	if err != nil {
		_ = sc.Close()
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		vm.Stop(sctx)
		cancel()
		runCleanups()
		return nil, fmt.Errorf("listening local SSH forwarder: %w", err)
	}
	sshPort := ln.Addr().(*net.TCPAddr).Port
	cleanups = append(cleanups, func() { _ = ln.Close() })
	go serveTCPForward(ln, func(dctx context.Context) (net.Conn, error) {
		return vm.Net().DialGuest(dctx, 22)
	})

	return &RunningVM{
		Spec:      spec,
		Profile:   prof,
		Backend:   BackendMantsana,
		BootToSSH: bootDur,
		SSHPort:   sshPort,
		SSHClient: sc,
		closeFn: func() error {
			_ = sc.Close()
			sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			vm.Stop(sctx)
			runCleanups()
			return nil
		},
	}, nil
}
