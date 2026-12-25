// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia/buildy"
	"golang.org/x/sync/errgroup"
)

// assembleExt4 creates a sparse ext4 root filesystem at rootfsPath, loop-mounts
// it with fast I/O options, extracts rootfs-base and all registered components
// concurrently, runs each component's Finalize step, configures swap-backed
// /tmp tmpfs and the sparse swap tail service, runs systemd update-done inside
// the chroot, unmounts, and appends the formatted sparse swap tail.
func assembleExt4(ctx context.Context, env *Env, tc *buildy.TargetContext, opts Options, baseImage, rootfsPath string, components []Component) error {
	t0 := time.Now()
	if err := os.MkdirAll(filepath.Dir(rootfsPath), 0755); err != nil {
		return err
	}
	_ = os.Remove(rootfsPath)

	ext4Bytes := int64(opts.Ext4GiB) << 30
	tc.Logf("assemble: mkfs.ext4 %dG -> %s", opts.Ext4GiB, rootfsPath)
	if err := tc.Command(ctx, "sudo", "mkfs.ext4", "-q", rootfsPath, fmt.Sprintf("%dG", opts.Ext4GiB)); err != nil {
		return err
	}

	mnt, err := os.MkdirTemp("", "ostopia-ext4-mnt-*")
	if err != nil {
		return err
	}
	mounted := false
	procMounted := false
	var swapLoop string
	defer func() {
		if swapLoop != "" {
			_ = exec.Command("sudo", "losetup", "-d", swapLoop).Run()
		}
		if procMounted {
			_ = exec.Command("sudo", "umount", filepath.Join(mnt, "proc")).Run()
		}
		if mounted {
			_ = exec.Command("sudo", "umount", mnt).Run()
		}
		_ = os.Remove(mnt)
	}()

	if err := tc.Command(ctx, "sudo", "mount", "-o", "loop,noatime,nobarrier,data=writeback,commit=600", rootfsPath, mnt); err != nil {
		return err
	}
	mounted = true

	if err := tc.Command(ctx, "sudo", "mkdir", "-p", filepath.Join(mnt, "home", "ubuntu", ".cache")); err != nil {
		return err
	}

	tc.Logf("assemble: extracting %s and %d components in parallel...", baseImage, len(components))
	eg, gctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		return extractRootfsBase(gctx, env, tc, baseImage, mnt)
	})
	for _, comp := range components {
		eg.Go(func() error {
			return comp.Extract(gctx, env, tc, mnt)
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}

	tc.Logf("assemble: finalizing...")
	if err := tc.Command(ctx, "sudo", "setcap", "cap_net_raw+ep", filepath.Join(mnt, "usr", "bin", "ping")); err != nil {
		return err
	}

	uidGid := fmt.Sprintf("%d:%d", GuestUbuntuUID, GuestUbuntuGID)
	homeUbuntu := filepath.Join(mnt, "home", "ubuntu")
	homeCache := filepath.Join(homeUbuntu, ".cache")
	if err := tc.Command(ctx, "sudo", "chown", uidGid, homeUbuntu, homeCache); err != nil {
		return err
	}
	if err := tc.Command(ctx, "sudo", "chmod", "0750", homeUbuntu); err != nil {
		return err
	}
	if err := tc.Command(ctx, "sudo", "chmod", "0755", homeCache); err != nil {
		return err
	}

	for _, comp := range components {
		if err := comp.Finalize(ctx, env, tc, mnt); err != nil {
			return fmt.Errorf("finalizing component %q: %w", comp.Name(), err)
		}
	}

	// Configure /tmp as swap-backed tmpfs so tests avoid virtio-blk I/O without
	// risking ENOSPC or OOM on large temporary writes.
	if !opts.DisableTmpfs && opts.TmpfsSize != "" {
		fstab := filepath.Join(mnt, "etc", "fstab")
		existing, _ := os.ReadFile(fstab)
		if !strings.Contains(string(existing), " /tmp ") {
			entry := fmt.Sprintf("# Keep /tmp in RAM with swap backing.\ntmpfs       /tmp        tmpfs     defaults,nosuid,nodev,size=%s  0 0\n", opts.TmpfsSize)
			if err := sudoAppendFile(ctx, tc, fstab, entry); err != nil {
				return err
			}
		}
	}

	// Install the boot-time service that attaches the sparse swap tail appended
	// after the ext4 filesystem with --direct-io=on.
	if !opts.DisableSwap && opts.SwapGiB > 0 {
		if err := installSwapTailService(ctx, tc, mnt, opts.Ext4GiB, ext4Bytes); err != nil {
			return err
		}
	}

	profile := `if [ -e /home/ubuntu/.nix-profile/etc/profile.d/nix.sh ]; then . /home/ubuntu/.nix-profile/etc/profile.d/nix.sh; fi
export PATH="$PATH:/home/ubuntu/bin"
if [ -n "$BASH_VERSION" ] && [ -f "$HOME/.bashrc" ]; then . "$HOME/.bashrc"; fi
`
	if err := sudoWriteFile(ctx, tc, filepath.Join(homeUbuntu, ".profile"), profile, uidGid, 0644); err != nil {
		return err
	}

	// Mount /proc inside the chroot because systemd 259+ (Ubuntu 26.04) opens
	// catalog files via O_PATH and /proc/self/fd during journalctl --update-catalog.
	tc.Logf("assemble: running systemd update-done tasks in chroot...")
	procDir := filepath.Join(mnt, "proc")
	if err := tc.Command(ctx, "sudo", "mount", "-t", "proc", "proc", procDir); err != nil {
		return err
	}
	procMounted = true
	for _, chrootArgs := range [][]string{
		{"ldconfig"},
		{"systemd-sysusers"},
		{"journalctl", "--update-catalog"},
	} {
		args := append([]string{"chroot", mnt}, chrootArgs...)
		if err := tc.Command(ctx, "sudo", args...); err != nil {
			return err
		}
	}
	if err := tc.Command(ctx, "sudo", "umount", procDir); err != nil {
		return err
	}
	procMounted = false
	usrStat, err := tc.CommandOutput(ctx, "stat", "-c", "%.9Y", filepath.Join(mnt, "usr"))
	if err != nil {
		return err
	}
	usrNsec := strings.ReplaceAll(strings.TrimSpace(usrStat), ".", "")
	for _, rel := range []string{"etc/.updated", "var/.updated"} {
		target := filepath.Join(mnt, rel)
		if err := sudoWriteFile(ctx, tc, target, "TIMESTAMP_NSEC="+usrNsec+"\n", "", 0644); err != nil {
			return err
		}
		if err := tc.Command(ctx, "sudo", "touch", "-r", filepath.Join(mnt, "usr"), target); err != nil {
			return err
		}
	}

	tc.Logf("assemble: unmounting ext4...")
	if err := tc.Command(ctx, "sudo", "umount", mnt); err != nil {
		return err
	}
	mounted = false

	// Append the sparse swap tail after the fixed-size ext4 filesystem so
	// tmpfs /tmp can spill cold pages out of RAM under heavy load.
	if !opts.DisableSwap && opts.SwapGiB > 0 {
		totalGiB := opts.Ext4GiB + opts.SwapGiB
		tc.Logf("assemble: appending %dG sparse swap tail (total %dG)...", opts.SwapGiB, totalGiB)
		if err := tc.Command(ctx, "sudo", "truncate", "-s", fmt.Sprintf("%dG", totalGiB), rootfsPath); err != nil {
			return err
		}
		loopDev, err := tc.CommandOutput(ctx, "sudo", "losetup", "--find", "--show", fmt.Sprintf("--offset=%d", ext4Bytes), rootfsPath)
		if err != nil {
			return err
		}
		swapLoop = strings.TrimSpace(loopDev)
		if err := tc.Command(ctx, "sudo", "mkswap", swapLoop); err != nil {
			return err
		}
		if err := tc.Command(ctx, "sudo", "losetup", "-d", swapLoop); err != nil {
			return err
		}
		swapLoop = ""
	}

	hostOwner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if err := tc.Command(ctx, "sudo", "chown", hostOwner, rootfsPath); err != nil {
		return err
	}

	tc.Logf("assemble: done in %v", time.Since(t0).Round(100*time.Millisecond))
	return nil
}

func installSwapTailService(ctx context.Context, tc *buildy.TargetContext, mnt string, ext4GiB int, ext4Bytes int64) error {
	script := fmt.Sprintf(`#!/bin/sh
# ciguestlet-swap-tail attaches the swap area appended after the %d GiB ext4
# rootfs via a direct-I/O loop device and enables it with swapon.
set -eu
rootdev=$(findmnt -n -o SOURCE /)
offset=%d
[ -b "$rootdev" ] || exit 0
[ "$(blockdev --getsize64 "$rootdev")" -gt "$offset" ] || exit 0
dev=$(losetup --find --show --direct-io=on --offset="$offset" "$rootdev")
swapon "$dev"
`, ext4GiB, ext4Bytes)

	scriptPath := filepath.Join(mnt, "usr", "local", "sbin", "ciguestlet-swap-tail")
	if err := tc.Command(ctx, "sudo", "mkdir", "-p", filepath.Dir(scriptPath)); err != nil {
		return err
	}
	if err := sudoWriteFile(ctx, tc, scriptPath, script, "", 0755); err != nil {
		return err
	}

	unit := `[Unit]
Description=Attach swap tail after ext4 rootfs
DefaultDependencies=no
After=local-fs-pre.target
Before=swap.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/ciguestlet-swap-tail

[Install]
WantedBy=swap.target
`
	unitPath := filepath.Join(mnt, "etc", "systemd", "system", "ciguestlet-swap-tail.service")
	if err := sudoWriteFile(ctx, tc, unitPath, unit, "", 0644); err != nil {
		return err
	}
	wantsDir := filepath.Join(mnt, "etc", "systemd", "system", "swap.target.wants")
	if err := tc.Command(ctx, "sudo", "mkdir", "-p", wantsDir); err != nil {
		return err
	}
	return tc.Command(ctx, "sudo", "ln", "-sf", "../ciguestlet-swap-tail.service", filepath.Join(wantsDir, "ciguestlet-swap-tail.service"))
}

func extractRootfsBase(ctx context.Context, env *Env, tc *buildy.TargetContext, baseImage, mnt string) error {
	cid, err := tc.CommandOutput(ctx, "docker", "create", baseImage, "/nonexistent")
	if err != nil {
		return fmt.Errorf("docker create %s: %w", baseImage, err)
	}
	defer func() { _ = exec.Command("docker", "rm", cid).Run() }()

	tarball := filepath.Join(env.ComponentsDir, "rootfs-base.tar.zst")
	if err := os.MkdirAll(env.ComponentsDir, 0755); err != nil {
		return err
	}
	defer os.Remove(tarball)

	if err := tc.Command(ctx, "docker", "cp", cid+":/rootfs-base.tar.zst", tarball); err != nil {
		return err
	}
	return tc.Command(ctx, "sudo", "tar", "--zstd", "--xattrs", "-xf", tarball, "-C", mnt)
}

func sudoWriteFile(ctx context.Context, tc *buildy.TargetContext, dst, content, chown string, mode os.FileMode) error {
	cmd := exec.CommandContext(ctx, "sudo", "tee", dst)
	cmd.Stdin = strings.NewReader(content)
	cmd.Stdout = io.Discard
	cmd.Stderr = tc.Output()
	if err := tc.RunCmd(ctx, cmd); err != nil {
		return err
	}
	if mode != 0 {
		if err := tc.Command(ctx, "sudo", "chmod", fmt.Sprintf("%04o", mode), dst); err != nil {
			return err
		}
	}
	if chown != "" {
		return tc.Command(ctx, "sudo", "chown", chown, dst)
	}
	return nil
}

func sudoAppendFile(ctx context.Context, tc *buildy.TargetContext, dst, content string) error {
	cmd := exec.CommandContext(ctx, "sudo", "tee", "-a", dst)
	cmd.Stdin = strings.NewReader(content)
	cmd.Stdout = io.Discard
	cmd.Stderr = tc.Output()
	return tc.RunCmd(ctx, cmd)
}
