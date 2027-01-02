// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin

package vmboot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
)

// StartTHVTransport starts the host-side NBD and guestnet transports for thv on
// macOS (Unix socket NBD and a SOCK_DGRAM Unix socketpair passed as fd:3).
func StartTHVTransport(
	_ context.Context,
	tmpDir string,
	diskSrc guestbd.BaseImageSource,
	logf func(string, ...any),
) (nbdURI, tapSpec string, gn *guestnet.Net, extraFiles []*os.File, cleanups []func(), err error) {
	nbdSock := filepath.Join(tmpDir, "hd0-nbd.sock")
	cleanupBD, err := StartGuestBDUnix(nbdSock, diskSrc)
	if err != nil {
		return "", "", nil, nil, nil, err
	}
	cleanups = append(cleanups, cleanupBD)

	vmSide, hostLink, err := guestnet.NewSocketPairLink()
	if err != nil {
		return "", "", nil, nil, cleanups, fmt.Errorf("creating socketpair for guestnet: %w", err)
	}
	cleanups = append(cleanups, func() { _ = vmSide.Close() })

	gn, err = guestnet.New(guestnet.Config{
		Link: hostLink,
		Logf: func(format string, args ...any) {
			logf("guestnet: "+format, args...)
		},
	})
	if err != nil {
		_ = hostLink.Close()
		return "", "", nil, nil, cleanups, fmt.Errorf("starting guestnet: %w", err)
	}
	cleanups = append(cleanups, func() { _ = gn.Close() })
	return nbdSock, "fd:3", gn, []*os.File{vmSide}, cleanups, nil
}

// ResolveTHVDisplay returns the --display spec and socket/VNC paths for thv on macOS.
func ResolveTHVDisplay(tmpDir string, spec image.Spec, opts Options, nitro bool) (displaySpec, displaySocket, vncReadyAddr string, err error) {
	if nitro || spec.OS == "macos" {
		return "", "", "", nil
	}
	if opts.VNC != "" {
		return "vnc=" + opts.VNC, "", opts.VNC, nil
	}
	if opts.DisplaySocket != "" {
		return "socket=" + opts.DisplaySocket, opts.DisplaySocket, "", nil
	}
	if opts.GUI {
		return "gui=on", "", "", nil
	}
	if spec.OS == "android" {
		// Attach a headless display scanout so Android SurfaceFlinger finishes
		// booting without opening a native macOS window.
		sock := filepath.Join(tmpDir, "thv-display.sock")
		return sock, sock, "", nil
	}
	return "", "", "", nil
}
