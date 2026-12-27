// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && arm64

package imgtest

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmm/mantsana"
	"github.com/tailscale/ostopia/vmm/mantsana/vzvm"
	"github.com/tailscale/tb/guestbd"
)

// Default NBD read denominators used to report macOS boot progress before the
// first completed boot calibrates the exact byte count for an image.
const (
	defaultMacOSBootSSHBytes = 700 << 20
	defaultMacOSBootVNCBytes = 1820 << 20
)

// macOSBootBytesCache remembers the observed NBD bytes read during boot for
// each (disk path, wantVNC) key so subsequent boots have an accurate progress
// denominator across both kernel/SSH and WindowServer/Screen Sharing stages.
var macOSBootBytesCache sync.Map // macOSBootCacheKey -> int64 (bytes)

type macOSBootCacheKey struct {
	disk    string
	wantVNC bool
}

func expectedMacOSBootBytes(diskPath string, wantVNC bool) int64 {
	if v, ok := macOSBootBytesCache.Load(macOSBootCacheKey{disk: diskPath, wantVNC: wantVNC}); ok {
		if n, ok := v.(int64); ok && n > 64<<20 {
			return n
		}
	}
	if wantVNC {
		return defaultMacOSBootVNCBytes
	}
	return defaultMacOSBootSSHBytes
}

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

	// Stream calibrated boot progress driven by total guestbd NBD bytes read
	// across both Stage 1 (kernel/launchd -> SSH) and Stage 2 (WindowServer /
	// Screen Sharing -> RFB banner).
	wantVNC := opts.VNC != ""
	expectedBytes := expectedMacOSBootBytes(img.Disk, wantVNC)
	var stage2 atomic.Bool
	if hooks != nil && (hooks.OnPhase != nil || hooks.OnProgress != nil) {
		go func() {
			tick := time.NewTicker(200 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-dialCtx.Done():
					return
				case <-tick.C:
					nb := readCounter.Bytes.Load()
					elapsed := time.Since(start).Seconds()
					pct := int((nb * 99) / expectedBytes)
					if pct < 2 {
						pct = 2
					}
					if pct > 99 {
						pct = 99
					}
					if hooks.OnProgress != nil {
						hooks.OnProgress(pct)
					}
					if hooks.OnPhase != nil {
						if !stage2.Load() {
							if nb > 0 {
								hooks.OnPhase(fmt.Sprintf("Booting macOS... %.0f / %.0f MiB (%.1fs)",
									float64(nb)/(1<<20), float64(expectedBytes)/(1<<20), elapsed))
							} else {
								hooks.OnPhase(fmt.Sprintf("Starting macOS VM... (%.1fs)", elapsed))
							}
						} else {
							hooks.OnPhase(fmt.Sprintf("SSH ready; starting desktop & Screen Sharing... %.0f / %.0f MiB (%.1fs)",
								float64(nb)/(1<<20), float64(expectedBytes)/(1<<20), elapsed))
						}
					}
				}
			}
		}()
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
	if nb := readCounter.Bytes.Load(); nb > 64<<20 {
		macOSBootBytesCache.Store(macOSBootCacheKey{disk: img.Disk, wantVNC: false}, nb)
	}

	// Proxy VNC (guest Screen Sharing on :5900) over the requested Unix socket
	// or TCP address. Wait for screensharingd to actually emit an RFB banner
	// before firing OnVNCReady; launchd socket-activates :5900 early, so letting
	// noVNC connect before screensharingd is ready causes a 10s handshake stall.
	if wantVNC {
		stage2.Store(true)
		cleanupVNC, err := startVNCForward(opts.VNC, prof.VNCPassword, func(dctx context.Context) (net.Conn, error) {
			return vm.Net().DialGuest(dctx, 5900)
		})
		if err != nil {
			_ = sc.Close()
			sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			vm.Stop(sctx)
			cancel()
			runCleanups()
			return nil, err
		}
		cleanups = append(cleanups, cleanupVNC)

		vncCtx, cancelVNC := context.WithTimeout(dialCtx, 30*time.Second)
		waitForGuestRFBBanner(vncCtx, vm, logf)
		cancelVNC()
		if nb := readCounter.Bytes.Load(); nb > 64<<20 {
			macOSBootBytesCache.Store(macOSBootCacheKey{disk: img.Disk, wantVNC: true}, nb)
		}

		if hooks != nil {
			if hooks.OnProgress != nil {
				hooks.OnProgress(100)
			}
			if hooks.OnVNCReady != nil {
				hooks.OnVNCReady(opts.VNC)
			}
		}
	} else if hooks != nil && hooks.OnProgress != nil {
		hooks.OnProgress(100)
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

// waitForGuestRFBBanner polls guest port 5900 until screensharingd responds
// with an "RFB " protocol banner or ctx expires.
func waitForGuestRFBBanner(ctx context.Context, vm *mantsana.VM, logf func(string, ...any)) {
	for ctx.Err() == nil {
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		c, err := vm.Net().DialGuest(dctx, 5900)
		cancel()
		if err == nil {
			_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
			var hdr [4]byte
			_, rerr := io.ReadFull(c, hdr[:])
			_ = c.Close()
			if rerr == nil && string(hdr[:]) == "RFB " {
				if logf != nil {
					logf("macOS Screen Sharing RFB banner ready")
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}
