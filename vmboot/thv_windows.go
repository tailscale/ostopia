// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package vmboot

import (
	"context"
	"fmt"
	"net"
	"os"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
)

// StartTHVTransport starts the host-side NBD and guestnet transports for thv.exe
// on Windows (loopback TCP NBD and TCP-framed Ethernet link).
func StartTHVTransport(
	_ context.Context,
	_ string,
	diskSrc guestbd.BaseImageSource,
	logf func(string, ...any),
) (nbdURI, tapSpec string, gn *guestnet.Net, extraFiles []*os.File, cleanups []func(), err error) {
	nbdAddr, cleanupBD, err := StartGuestBDTCP(diskSrc)
	if err != nil {
		return "", "", nil, nil, nil, err
	}
	cleanups = append(cleanups, cleanupBD)

	link, err := newTCPFrameLink()
	if err != nil {
		return "", "", nil, nil, cleanups, err
	}
	gn, err = guestnet.New(guestnet.Config{
		Link: link,
		Logf: func(format string, args ...any) {
			logf("guestnet: "+format, args...)
		},
	})
	if err != nil {
		_ = link.Close()
		return "", "", nil, nil, cleanups, fmt.Errorf("starting guestnet: %w", err)
	}
	cleanups = append(cleanups, func() { _ = gn.Close() })
	return "nbd://" + nbdAddr, "tcp:" + link.Addr(), gn, nil, cleanups, nil
}

// ResolveTHVDisplay returns the --display spec and socket/VNC paths for thv.exe on Windows.
func ResolveTHVDisplay(_ string, spec image.Spec, opts Options, nitro bool) (displaySpec, displaySocket, vncReadyAddr string, err error) {
	if nitro {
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
		// Attach a headless bochs-display/VNC scanout so Android SurfaceFlinger
		// finishes booting without opening a Win32 window.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", "", "", fmt.Errorf("allocating ephemeral Android VNC port: %w", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		return "vnc=" + addr, "", "", nil
	}
	return "", "", "", nil
}
