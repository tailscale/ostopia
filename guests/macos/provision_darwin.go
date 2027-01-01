// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && arm64

package macos

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/mantsana"
	"github.com/tailscale/ostopia/vmm/mantsana/vzvm"
	"golang.org/x/crypto/ssh"
)

const provisionScript = `
set -eu
mkdir -p /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

grep -q 'GOCACHEPROG=' /etc/zshenv 2>/dev/null || \
  printf '\nexport GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' >> /etc/zshenv
grep -q 'GOCACHEPROG=' /etc/profile 2>/dev/null || \
  printf '\nexport GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' >> /etc/profile

# Enable Apple Screen Sharing with legacy VNC password auth (RFB security type
# 2 / VncAuth) so noVNC in "ostopia web" can connect without Apple DH auth.
# Writing the preferences directly avoids kickstart, which drops SSH sessions
# on macOS 15 Sequoia. The hex string is "admin" padded with NUL bytes to 16
# bytes and XORed with Apple's fixed VNCSettings key
# (1734516E8BA8C5E2FF1C39567390ADCA).
defaults write /Library/Preferences/com.apple.RemoteManagement VNCLegacyConnectionsEnabled -bool true
printf '76503C07E5A8C5E2FF1C39567390ADCA\n' > /Library/Preferences/com.apple.VNCSettings.txt
chmod 600 /Library/Preferences/com.apple.VNCSettings.txt
launchctl enable system/com.apple.screensharing 2>/dev/null || true
launchctl load -w /System/Library/LaunchDaemons/com.apple.screensharing.plist 2>/dev/null || true
launchctl kickstart -k system/com.apple.screensharing 2>/dev/null || true

sw_vers
uname -a
df -h /
`

func provisionMacOS(ctx context.Context, tc *buildy.TargetContext, spec image.Spec, vmDir, cacherBin string) error {
	runDir, err := os.MkdirTemp("", "ost-mb-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runDir)

	tc.Logf("booting %s writable via mantsana for provisioning...", spec.ID())
	vm, err := mantsana.Start(ctx, mantsana.Config{
		Name:      spec.ID() + "-build",
		TartDir:   vmDir,
		WriteDisk: true,
		Dir:       filepath.Join(runDir, "vm"),
		Backend:   &vzvm.Backend{},
		Logf:      tc.Logf,
	})
	if err != nil {
		return fmt.Errorf("starting mantsana VM for provisioning: %w", err)
	}
	stopped := false
	defer func() {
		if !stopped {
			sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			vm.Stop(sctx)
		}
	}()

	tc.Logf("waiting for SSH on guest :22 as admin...")
	sc, err := waitForGuestSSH(ctx, vm, "admin", "admin", 5*time.Minute)
	if err != nil {
		return fmt.Errorf("waiting for macOS SSH: %w (console: %q)", err, string(vm.Console()))
	}
	defer sc.Close()
	tc.Logf("SSH connected to macOS guest")

	if err := qemubuild.SSHCopy(sc, cacherBin, "/tmp/cigocacher"); err != nil {
		return fmt.Errorf("copying cigocacher: %w", err)
	}
	tc.Logf("running macOS provisioning script...")
	if err := qemubuild.SSHRunStdin(sc, "sudo sh -eu", provisionScript, tc.Logf); err != nil {
		return fmt.Errorf("provisioning macOS guest: %w", err)
	}

	tc.Logf("shutting down macOS guest cleanly...")
	_ = qemubuild.SSHRun(sc, "sudo shutdown -h now", tc.Logf)
	_ = sc.Close()

	select {
	case <-vm.Done():
		stopped = true
		if err := vm.Err(); err != nil {
			tc.Logf("macOS guest exited with: %v", err)
		}
	case <-time.After(2 * time.Minute):
		tc.Logf("macOS guest did not power off within 2m; stopping")
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		vm.Stop(sctx)
		cancel()
		stopped = true
	}
	return nil
}

func waitForGuestSSH(ctx context.Context, vm *mantsana.VM, user, password string, timeout time.Duration) (*ssh.Client, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-vm.Done():
			return nil, fmt.Errorf("guest exited early: %v", vm.Err())
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, err := vm.Net().DialGuest(dctx, 22)
		cancel()
		if err == nil {
			cfg := &ssh.ClientConfig{
				User:            user,
				Auth:            []ssh.AuthMethod{ssh.Password(password)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(),
				Timeout:         15 * time.Second,
			}
			c, chans, reqs, serr := ssh.NewClientConn(conn, "guest:22", cfg)
			if serr == nil {
				return ssh.NewClient(c, chans, reqs), nil
			}
			_ = conn.Close()
			lastErr = serr
		} else {
			lastErr = err
		}
		select {
		case <-vm.Done():
			return nil, fmt.Errorf("guest exited early: %v", vm.Err())
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("SSH not ready after %v: %w", timeout, lastErr)
}
