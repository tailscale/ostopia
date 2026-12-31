// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package vmboot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
	"github.com/tailscale/tb/guestnet"
)

// CreateEphemeralTAP creates a temporary TAP interface owned by the current
// user and returns its name along with a cleanup callback that deletes it.
func CreateEphemeralTAP(ctx context.Context) (name string, cleanup func(), err error) {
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

// StartTHVTransport starts the host-side NBD and guestnet transports for thv on
// Linux (Unix socket NBD and ephemeral TAP device).
func StartTHVTransport(
	ctx context.Context,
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

	tapName, cleanupTAP, err := CreateEphemeralTAP(ctx)
	if err != nil {
		return "", "", nil, nil, cleanups, fmt.Errorf("creating TAP for guestnet: %w", err)
	}
	cleanups = append(cleanups, cleanupTAP)

	if os.Getenv(guestnet.BestEffortIsolationEnv) == "" {
		_ = os.Setenv(guestnet.BestEffortIsolationEnv, "true")
	}
	tapLink, err := guestnet.NewTAPLink(tapName)
	if err != nil {
		return "", "", nil, nil, cleanups, fmt.Errorf("opening guestnet TAPLink on %s: %w", tapName, err)
	}
	gn, err = guestnet.New(guestnet.Config{
		Link: tapLink,
		Logf: func(format string, args ...any) {
			logf("guestnet: "+format, args...)
		},
	})
	if err != nil {
		tapLink.Close()
		return "", "", nil, nil, cleanups, fmt.Errorf("starting guestnet: %w", err)
	}
	cleanups = append(cleanups, func() { _ = gn.Close() })
	return nbdSock, tapName, gn, nil, cleanups, nil
}

// ResolveTHVDisplay returns the --display spec and socket/VNC paths for thv on Linux.
func ResolveTHVDisplay(tmpDir string, spec image.Spec, opts Options, nitro bool) (displaySpec, displaySocket, vncReadyAddr string, err error) {
	if nitro {
		return "", "", "", nil
	}
	if opts.VNC != "" {
		return "vnc=" + opts.VNC, "", opts.VNC, nil
	}
	wantGUI := opts.GUI || opts.DisplaySocket != ""
	if wantGUI || spec.OS == "android" {
		// Android requires a display device (/dev/dri/card0) for SurfaceFlinger
		// even when booting headless, matching QEMU's always-on virtio-vga.
		sock := opts.DisplaySocket
		if sock == "" {
			sock = filepath.Join(tmpDir, "thv-display.sock")
		}
		return sock, sock, "", nil
	}
	return "", "", "", nil
}
