// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

const (
	fedoraVersion = "45"
	fedoraBuild   = "1.4"
	fedoraImage   = "Fedora-Cloud-Base-Generic-" + fedoraVersion + "-" + fedoraBuild + ".x86_64.qcow2"
	fedoraURL     = "https://dl.fedoraproject.org/pub/fedora/linux/releases/" + fedoraVersion + "/Cloud/x86_64/images/" + fedoraImage
	fedoraSHA256  = "50bdc5e70f6a24f540932d15411c1c6ae9fcfa40fb990d876d83c5cc823b2ad0"
)

// Fedora returns the builder for the Fedora QEMU CI guest image.
func Fedora() ostopia.Builder {
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "fedora", Version: "45", Arch: "amd64"},
			Aliases: []string{"fedora", "fedora-45"},
			Desc:    "Fedora " + fedoraVersion + " QEMU guest image",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "fedora-image", fedoraVersion, fedoraImage),
					URL:    fedoraURL,
					SHA256: fedoraSHA256,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "4096",
			DefaultCPUs: "2",
			User:        "fedora",
			Password:    "admin",
			MetaData:    "instance-id: fedora-ci-build\nlocal-hostname: fedora-ci\n",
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
