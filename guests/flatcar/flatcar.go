// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package flatcar builds Flatcar Container Linux (amd64 and arm64) UEFI QCOW2
// images provisioned via Ignition on first boot.
//
// Flatcar ships an immutable read-only /usr with systemd-networkd,
// systemd-resolved, and Ignition, so CI helpers (cigocacher) are installed
// under /opt/bin (Flatcar's standard writable executable directory).
package flatcar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

const (
	flatcarVersion     = "rolling"
	flatcarFullVersion = "4757.2.6"
	flatcarImageName   = "flatcar_production_qemu_uefi_image.img"
	flatcarAMD64URL    = "https://stable.release.flatcar-linux.net/amd64-usr/" + flatcarFullVersion + "/" + flatcarImageName
	flatcarAMD64SHA512 = "6c5b90e19f3afffa9f55b469e9ed9afc2f4fe8d70e243e8eb3ec0a5825da9e4087eb234f1ad118765868ccda153e710fbe09b6f2383b8c64a60598666de3469f"
	flatcarARM64URL    = "https://stable.release.flatcar-linux.net/arm64-usr/" + flatcarFullVersion + "/" + flatcarImageName
	flatcarARM64SHA512 = "3e8c2f30f35f9aa681d8ef9fc89154f254ac75ff8b844bfc6f885f5a288a9a7ebe6d299d557b459744c360bc9ac6153788d66f86f29e372ceaf2cf268468a6bf"
	flatcarGuestUser   = "core"
	flatcarGuestPass   = "admin"
)

type variant struct {
	spec    image.Spec
	aliases []string
	url     string
	sha512  string
}

var (
	amd64Variant = variant{
		spec:    image.Spec{OS: "linux", Distro: "flatcar", Version: flatcarVersion, Arch: "amd64"},
		aliases: []string{"flatcar"},
		url:     flatcarAMD64URL,
		sha512:  flatcarAMD64SHA512,
	}
	arm64Variant = variant{
		spec:    image.Spec{OS: "linux", Distro: "flatcar", Version: flatcarVersion, Arch: "arm64"},
		aliases: []string{"flatcar-arm64"},
		url:     flatcarARM64URL,
		sha512:  flatcarARM64SHA512,
	}
)

type builder struct{ v variant }

// New returns the builder for the Flatcar Container Linux amd64 CI guest image.
func New() ostopia.Builder { return builder{amd64Variant} }

// NewARM64 returns the builder for the Flatcar Container Linux arm64 CI guest image.
func NewARM64() ostopia.Builder { return builder{arm64Variant} }

func (b builder) Spec() image.Spec  { return b.v.spec }
func (b builder) Aliases() []string { return b.v.aliases }
func (b builder) Desc() string {
	return "Flatcar Container Linux " + flatcarFullVersion + " (immutable /usr + Ignition)"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	cachePath := filepath.Join(cfg.CacheRoot, "flatcar-image", flatcarFullVersion, b.v.spec.Arch, flatcarImageName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec: b.v.spec,
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:   cachePath,
				URL:    b.v.url,
				SHA512: b.v.sha512,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       b.v.spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return b.buildImage(ctx, tc, cfg, cachePath, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildIgnitionJSON(pubKey string) ([]byte, error) {
	dataURI := func(s string) string {
		return "data:," + url.PathEscape(s)
	}
	sshdConf := "PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n"
	wiredNet := "[Match]\nType=ether\n\n[Network]\nDHCP=yes\n"
	cfg := map[string]any{
		"ignition": map[string]any{"version": "3.3.0"},
		"passwd": map[string]any{
			"users": []map[string]any{
				{
					"name":              flatcarGuestUser,
					"sshAuthorizedKeys": []string{pubKey},
				},
			},
		},
		"storage": map[string]any{
			"files": []map[string]any{
				{
					"path":      "/etc/hostname",
					"mode":      0o644,
					"overwrite": true,
					"contents":  map[string]any{"source": dataURI("flatcar-ci\n")},
				},
				{
					"path":      "/etc/ssh/sshd_config.d/10-ci.conf",
					"mode":      0o644,
					"overwrite": true,
					"contents":  map[string]any{"source": dataURI(sshdConf)},
				},
				{
					"path":      "/etc/systemd/network/20-wired.network",
					"mode":      0o644,
					"overwrite": true,
					"contents":  map[string]any{"source": dataURI(wiredNet)},
				},
			},
		},
	}
	return json.MarshalIndent(cfg, "", "  ")
}

func (b builder) buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "flatcar-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	arch := b.v.spec.Arch
	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	cigocacherPath := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/%s)...", arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cigocacherPath, "linux", arch, ""); err != nil {
		return fmt.Errorf("building cigocacher: %w", err)
	}

	workDisk := filepath.Join(tmpDir, "work.qcow2")
	tc.Logf("creating %s disk from %s...", diskSize, baseImg)
	if err := qemubuild.CopyFile(baseImg, workDisk); err != nil {
		return err
	}
	if err := qemubuild.ResizeQCOW2(ctx, tc, workDisk, diskSize); err != nil {
		return err
	}

	signer, pubKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}
	ignBytes, err := buildIgnitionJSON(pubKey)
	if err != nil {
		return err
	}
	ignPath := filepath.Join(tmpDir, "ignition.json")
	if err := os.WriteFile(ignPath, ignBytes, 0o644); err != nil {
		return err
	}

	// Boot #1: pass the Ignition config via QEMU fw_cfg so Flatcar provisions
	// SSH, networking, and hostname on first boot.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("booting %s for Ignition first-boot provisioning (SSH port %d)...", b.v.spec.ID(), sshPort)
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      b.v.spec.ID() + "-build",
		Arch:      arch,
		UEFI:      true,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      workDisk,
		SSHPort:   sshPort,
		SerialLog: filepath.Join(tmpDir, "build-serial.log"),
		ExtraArgs: []string{"-fw_cfg", "name=opt/org.flatcar-linux/config,file=" + ignPath},
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}

	sshTimeout := 5 * time.Minute
	if arch == "arm64" {
		sshTimeout = 10 * time.Minute
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, flatcarGuestUser, []ssh.AuthMethod{ssh.PublicKeys(signer)}, sshTimeout, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}

	if err := qemubuild.SSHCopy(sc, cigocacherPath, "/tmp/cigocacher"); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("uploading cigocacher: %w", err)
	}

	setupScript := `
set -euo pipefail
echo 'core:admin' | sudo chpasswd
sudo install -d /opt/bin
sudo install -m 0755 /tmp/cigocacher /opt/bin/cigocacher
rm -f /tmp/cigocacher
sudo install -d /etc/profile.d
printf 'export PATH="/opt/bin:$PATH"\nexport GOCACHEPROG="/opt/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' | sudo tee /etc/profile.d/cigocacher.sh >/dev/null

# Disable automatic OS updates so throwaway CI VMs never reboot mid-test.
sudo systemctl mask --now update-engine.service locksmithd.service || true

# Ensure password authentication works regardless of vendor sshd defaults.
sudo systemctl restart sshd || true

# Set zero GRUB timeout on OEM partition if present.
if [ -d /usr/share/oem ]; then
	if ! grep -q '^set timeout=' /usr/share/oem/grub.cfg 2>/dev/null; then
		echo 'set timeout=0' | sudo tee -a /usr/share/oem/grub.cfg >/dev/null
	else
		sudo sed -i 's/^set timeout=.*/set timeout=0/' /usr/share/oem/grub.cfg
	fi
fi

# Remove the ephemeral build SSH key so runtime boots use password auth.
rm -rf /home/core/.ssh/authorized_keys /home/core/.ssh/authorized_keys.d
sync
`
	tc.Logf("running Flatcar setup script...")
	if err := qemubuild.SSHRunStdin(sc, "bash -s", setupScript, tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("setup script: %w", err)
	}

	tc.Logf("shutting down build VM...")
	_ = qemubuild.SSHRun(sc, "sudo systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(2 * time.Minute); err != nil {
		tc.Logf("build QEMU exited with: %v", err)
	}

	// Boot #2: verify password SSH without Ignition fw_cfg.
	verifyPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("booting %s without Ignition fw_cfg to verify...", b.v.spec.ID())
	start := time.Now()
	vm, err = qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      b.v.spec.ID() + "-verify",
		Arch:      arch,
		UEFI:      true,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      workDisk,
		SSHPort:   verifyPort,
		SerialLog: filepath.Join(tmpDir, "verify-serial.log"),
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	sc, err = qemubuild.WaitForSSH(ctx, verifyPort, flatcarGuestUser, []ssh.AuthMethod{ssh.Password(flatcarGuestPass)}, sshTimeout, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, cmd := range []string{
		"cat /etc/os-release | head -n 5",
		"df -h /",
		"ls -lh /opt/bin/cigocacher",
		"sudo true",
		"systemctl is-active systemd-networkd systemd-resolved",
		"networkctl status --no-pager | head -n 15",
	} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(2 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}

	tc.Logf("compacting qcow2 -> %s", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "qcow2", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", workDisk, outQCOW2); err != nil {
		return fmt.Errorf("compacting qcow2: %w", err)
	}
	if fi, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}
