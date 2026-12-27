// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"encoding/base64"
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

const (
	fedoraVersion     = "45"
	fedoraBuild       = "1.4"
	fedoraImageAMD64  = "Fedora-Cloud-Base-Generic-" + fedoraVersion + "-" + fedoraBuild + ".x86_64.qcow2"
	fedoraSHA256AMD64 = "50bdc5e70f6a24f540932d15411c1c6ae9fcfa40fb990d876d83c5cc823b2ad0"
	fedoraImageARM64  = "Fedora-Cloud-Base-Generic-" + fedoraVersion + "-" + fedoraBuild + ".aarch64.qcow2"
	fedoraSHA256ARM64 = "1632acc8bc14d45b6c9596a0acc71b070d3748d1abdcf1a519be5c983bb0286c"
)

// Fedora returns the builder for the Fedora amd64 QEMU CI guest image.
func Fedora() ostopia.Builder { return fedoraForArch("amd64") }

// FedoraARM64 returns the builder for the Fedora arm64 QEMU CI guest image.
func FedoraARM64() ostopia.Builder { return fedoraForArch("arm64") }

func fedoraForArch(arch string) ostopia.Builder {
	imgName := fedoraImageAMD64
	urlArch := "x86_64"
	sha := fedoraSHA256AMD64
	aliases := []string{"fedora", "fedora-45"}
	if arch == "arm64" {
		imgName = fedoraImageARM64
		urlArch = "aarch64"
		sha = fedoraSHA256ARM64
		aliases = []string{"fedora-arm64", "fedora-45-arm64"}
	}
	var buildExtraArgs []string
	if arch == "arm64" {
		// Fedora 45 defaults systemd device timeouts to 45s, which oversubscribed
		// arm64 TCG CI runners can exceed during udev coldplug and drop into
		// emergency mode. Pass SMBIOS Type 11 unit-dropin credentials so the
		// pinned Fedora 45 arm64 image's fstab and console .device units wait up
		// to 5 minutes during initial cloud-init boot.
		dropinB64 := base64.StdEncoding.EncodeToString([]byte("[Unit]\nJobTimeoutSec=300\n"))
		for _, unit := range []string{
			`dev-disk-by\x2duuid-d751d330\x2d1a8f\x2d4e36\x2da511\x2dd727edf3dbca.device`,
			`dev-disk-by\x2duuid-E9A8\x2d37B4.device`,
			`dev-ttyAMA0.device`,
		} {
			buildExtraArgs = append(buildExtraArgs,
				"-smbios", "type=11,value=io.systemd.credential.binary:systemd.unit-dropin."+unit+"~timeout="+dropinB64,
			)
		}
	}

	dlURL := "https://dl.fedoraproject.org/pub/fedora/linux/releases/" + fedoraVersion + "/Cloud/" + urlArch + "/images/" + imgName
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "fedora", Version: "45", Arch: arch},
			Aliases: aliases,
			Desc:    "Fedora " + fedoraVersion,
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "fedora-image", fedoraVersion, imgName),
					URL:    dlURL,
					SHA256: sha,
				}
			},
			DefaultDisk:    "20G",
			DefaultRAM:     "4096",
			DefaultCPUs:    "4",
			BuildExtraArgs: buildExtraArgs,
			User:           "fedora",
			Password:       "admin",
			MetaData:       "instance-id: fedora-ci-build\nlocal-hostname: fedora-ci\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("fedora", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

dnf install -y git golang curl
dnf clean all

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'fedora ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

nmcli -t -f NAME,TYPE,DEVICE con show || true
rm -f /etc/NetworkManager/system-connections/cloud-init-*.nmconnection
rm -f /etc/systemd/network/10-cloud-init-*.network

touch /etc/cloud/cloud-init.disabled

# Give slow TCG boots (such as CI smoke tests) headroom past Fedora 45's 45s
# default device timeout.
mkdir -p /etc/systemd/system.conf.d
printf '[Manager]\nDefaultDeviceTimeoutSec=300\n' > /etc/systemd/system.conf.d/10-device-timeout.conf

if [ -f /etc/default/grub ]; then
	sed -i 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	grub2-mkconfig -o /boot/grub2/grub.cfg
fi

mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/fedora/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/fedora-release",
				"df -h /",
				"go version",
				"git --version",
				"sudo true",
				"systemctl is-active NetworkManager systemd-resolved",
				"nmcli -t -f DEVICE,TYPE,STATE,CONNECTION dev status",
			},
		},
	}
}
