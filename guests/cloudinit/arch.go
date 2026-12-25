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
	archBuild  = "20261201.633489"
	archImage  = "Arch-Linux-x86_64-cloudimg-" + archBuild + ".qcow2"
	archURL    = "https://geo.mirror.pkgbuild.com/images/v" + archBuild + "/" + archImage
	archSHA256 = "5f4797b16fa8a3eb8a0fcb1bb14ba779e5f229122a23c605715ad43a4d57f361"
)

// Arch returns the builder for the Arch Linux QEMU CI guest image.
func Arch() ostopia.Builder {
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "arch", Version: "rolling", Arch: "amd64"},
			Aliases: []string{"arch"},
			Desc:    "Arch Linux QEMU guest image",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "arch-image", archBuild, archImage),
					URL:    archURL,
					SHA256: archSHA256,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "4096",
			DefaultCPUs: "2",
			User:        "arch",
			Password:    "admin",
			MetaData:    "instance-id: arch-ci-build\nlocal-hostname: arch-ci\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("arch", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

pacman -Syu --noconfirm git go curl
rm -rf /var/cache/pacman/pkg/*

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'arch ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

rm -f /etc/systemd/network/10-cloud-init-*.network
cat > /etc/systemd/network/20-wired.network << 'NETEOF'
[Match]
Type=ether

[Network]
DHCP=yes
NETEOF
systemctl enable systemd-networkd systemd-resolved sshd

touch /etc/cloud/cloud-init.disabled

if [ -f /etc/default/grub ]; then
	sed -i 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	grub-mkconfig -o /boot/grub/grub.cfg
fi

mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/arch/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/os-release",
				"df -h /",
				"go version",
				"git --version",
				"sudo true",
				"systemctl is-active systemd-networkd systemd-resolved",
				"networkctl status --no-pager",
			},
		},
	}
}
