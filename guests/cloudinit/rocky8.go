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
	rockyVersion = "8.10"
	rockyBuild   = "20240528.0"
	rockyImage   = "Rocky-8-GenericCloud-Base-" + rockyVersion + "-" + rockyBuild + ".x86_64.qcow2"
	rockyURL     = "https://dl.rockylinux.org/pub/rocky/" + rockyVersion + "/images/x86_64/" + rockyImage
	rockySHA256  = "e56066c58606191e96184de9a9183a3af33c59bcbd8740d8b10ca054a7a89c14"
)

// Rocky8 returns the builder for the Rocky Linux 8.10 QEMU CI guest image.
func Rocky8() ostopia.Builder {
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "rocky", Version: "8", Arch: "amd64"},
			Aliases: []string{"rocky-8", "rocky"},
			Desc:    "Rocky Linux " + rockyVersion + " QEMU guest image",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "rocky-8-image", rockyVersion, rockyImage),
					URL:    rockyURL,
					SHA256: rockySHA256,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "4096",
			DefaultCPUs: "2",
			User:        "rocky",
			Password:    "admin",
			MetaData:    "instance-id: rocky-8-ci-build\nlocal-hostname: rocky-8-ci\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("rocky", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

dnf install -y git curl
dnf clean all

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'rocky ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

nmcli -t -f NAME,TYPE,DEVICE con show || true
rm -f /etc/NetworkManager/system-connections/cloud-init-*.nmconnection
rm -f /etc/sysconfig/network-scripts/ifcfg-eth* /etc/sysconfig/network-scripts/ifcfg-en*

touch /etc/cloud/cloud-init.disabled

if [ -f /etc/default/grub ]; then
	sed -i 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	grub2-mkconfig -o /boot/grub2/grub.cfg
fi

sed -i -E \
	-e 's/^#?PasswordAuthentication .*/PasswordAuthentication yes/' \
	-e 's/^#?UseDNS .*/UseDNS no/' \
	-e 's/^#?PermitRootLogin .*/PermitRootLogin no/' \
	/etc/ssh/sshd_config
grep -q '^PasswordAuthentication yes' /etc/ssh/sshd_config || echo 'PasswordAuthentication yes' >> /etc/ssh/sshd_config
grep -q '^UseDNS no' /etc/ssh/sshd_config || echo 'UseDNS no' >> /etc/ssh/sshd_config
grep -q '^PermitRootLogin no' /etc/ssh/sshd_config || echo 'PermitRootLogin no' >> /etc/ssh/sshd_config
rm -f /home/rocky/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/rocky-release",
				"uname -r",
				"df -h /",
				"git --version",
				"sudo true",
				"systemctl is-active NetworkManager",
				"nmcli -t -f DEVICE,TYPE,STATE,CONNECTION dev status",
			},
		},
	}
}
