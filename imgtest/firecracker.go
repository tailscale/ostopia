// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package imgtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmboot"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/guestnet"
)

func runFirecracker(ctx context.Context, img *image.Image, prof vmboot.Profile, opts Options, res *Result, logf func(string, ...any)) error {
	if img.Kernel == "" {
		return fmt.Errorf("firecracker requires a direct-boot kernel in %s", res.ImageDir)
	}
	tmpDir, err := os.MkdirTemp("", "ostopia-test-fc-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Firecracker expects a raw ext4 block device; convert qcow2 into a sparse
	// temporary raw file so disk.qcow2 stays untouched.
	rawRoot := filepath.Join(tmpDir, "rootfs.raw")
	qemuImg := qemu.ResolveBin("qemu-img")
	if out, err := exec.CommandContext(ctx, qemuImg, "convert", "-f", "qcow2", "-O", "raw", img.Disk, rawRoot).CombinedOutput(); err != nil {
		return fmt.Errorf("converting disk.qcow2 to raw for firecracker: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	tapName, cleanupTAP, err := vmboot.CreateEphemeralTAP(ctx)
	if err != nil {
		return fmt.Errorf("creating TAP for firecracker: %w", err)
	}
	defer cleanupTAP()

	if os.Getenv(guestnet.BestEffortIsolationEnv) == "" {
		_ = os.Setenv(guestnet.BestEffortIsolationEnv, "true")
	}
	tapLink, err := guestnet.NewTAPLink(tapName)
	if err != nil {
		return fmt.Errorf("opening guestnet TAPLink: %w", err)
	}
	gn, err := guestnet.New(guestnet.Config{Link: tapLink})
	if err != nil {
		tapLink.Close()
		return fmt.Errorf("starting guestnet: %w", err)
	}
	defer gn.Close()

	fcCfg := map[string]any{
		"boot-source": map[string]any{
			"kernel_image_path": img.Kernel,
			"boot_args":         prof.KernelArgs,
		},
		"drives": []map[string]any{{
			"drive_id":       "rootfs",
			"path_on_host":   rawRoot,
			"is_root_device": true,
			"is_read_only":   false,
		}},
		"network-interfaces": []map[string]any{{
			"iface_id":      "eth0",
			"guest_mac":     guestnet.DefaultGuestMAC.String(),
			"host_dev_name": tapName,
		}},
		"machine-config": map[string]any{
			"vcpu_count":   prof.CPUs,
			"mem_size_mib": prof.RAMMB,
		},
	}
	cfgBytes, err := json.MarshalIndent(fcCfg, "", "  ")
	if err != nil {
		return err
	}
	cfgPath := filepath.Join(tmpDir, "fc-config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0644); err != nil {
		return err
	}

	serialLog := filepath.Join(tmpDir, "serial.log")
	serialFile, err := os.Create(serialLog)
	if err != nil {
		return err
	}
	defer serialFile.Close()

	cmd := exec.CommandContext(ctx, opts.FirecrackerBin, "--no-api", "--config-file", cfgPath)
	cmd.Stdout = serialFile
	cmd.Stderr = serialFile

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting firecracker: %w", err)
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
			return nil, fmt.Errorf("firecracker exited early: %v", werr)
		default:
		}
		return gn.DialGuest(dctx, 22)
	}, prof, res, logf)
	if err != nil {
		_ = cmd.Process.Kill()
		res.SerialTail = vmboot.ReadSerialTail(serialLog, 2048)
		return err
	}
	return nil
}
