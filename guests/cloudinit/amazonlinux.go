// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

type amazonLinuxRelease struct {
	version     string // "2023", "2027"
	build       string // e.g. "2023.12.20261219.0"
	desc        string
	isDefault   bool
	urlBase     string
	imageAMD64  string
	sha256AMD64 string
	imageARM64  string
	sha256ARM64 string
}

var (
	al2023Rel = amazonLinuxRelease{
		version:     "2023",
		build:       "2023.12.20261219.0",
		desc:        "Amazon Linux 2023",
		isDefault:   true,
		urlBase:     "https://cdn.amazonlinux.com/al2023/os-images/2023.12.20261219.0",
		imageAMD64:  "al2023-kvm-2023.12.20261219.0-kernel-6.1-x86_64.xfs.gpt.qcow2",
		sha256AMD64: "b6cecd47f1f5c4012c490d6a975fa6135e71eb603b73793d8be6c7163ebd02ff",
		imageARM64:  "al2023-kvm-2023.12.20261219.0-kernel-6.1-arm64.xfs.gpt.qcow2",
		sha256ARM64: "33c6fa143d98a6f5fff3c794e8670feb865f2b041a15a90373ecb424ba62ffd6",
	}
	al2027Rel = amazonLinuxRelease{
		version:     "2027",
		build:       "2027.0.20261218.3",
		desc:        "Amazon Linux 2027 (Preview)",
		urlBase:     "https://cdn-al2027.amazonlinux.com/os-images/2027.0.20261218.3",
		imageAMD64:  "al2027-preview-kvm-2027.0.20261218.3-kernel-7.3-x86_64.xfs.gpt.qcow2",
		sha256AMD64: "c625c9ec9bd429f28728ec43e0c817d7875e22775f9a7d05c96587169a586cf9",
		imageARM64:  "al2027-preview-kvm-2027.0.20261218.3-kernel-7.3-arm64.xfs.gpt.qcow2",
		sha256ARM64: "a53abb95383a9a6d10c980ae6f63242ec2d8da0260ee43ecbc762172be9c244e",
	}
)

// AmazonLinux2023 returns the builder for the Amazon Linux 2023 amd64 image.
func AmazonLinux2023() ostopia.Builder { return amazonLinuxForArch(al2023Rel, "amd64") }

// AmazonLinux2023ARM64 returns the builder for the Amazon Linux 2023 arm64 image.
func AmazonLinux2023ARM64() ostopia.Builder { return amazonLinuxForArch(al2023Rel, "arm64") }

// AmazonLinux2027 returns the builder for the Amazon Linux 2027 amd64 image.
func AmazonLinux2027() ostopia.Builder { return amazonLinuxForArch(al2027Rel, "amd64") }

// AmazonLinux2027ARM64 returns the builder for the Amazon Linux 2027 arm64 image.
func AmazonLinux2027ARM64() ostopia.Builder { return amazonLinuxForArch(al2027Rel, "arm64") }

func amazonLinuxForArch(rel amazonLinuxRelease, arch string) ostopia.Builder {
	imgName := rel.imageAMD64
	urlDir := "kvm"
	sha := rel.sha256AMD64
	suffix := ""
	if arch == "arm64" {
		imgName = rel.imageARM64
		urlDir = "kvm-arm64"
		sha = rel.sha256ARM64
		suffix = "-arm64"
	}

	var aliases []string
	if rel.isDefault {
		aliases = append(aliases, "amazonlinux"+suffix)
	}
	aliases = append(aliases,
		"amazonlinux-"+rel.version+suffix,
		"al"+rel.version+suffix,
	)

	dlURL := rel.urlBase + "/" + urlDir + "/" + imgName
	hostname := "al" + rel.version + "-ci"

	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "amazonlinux", Version: rel.version, Arch: arch},
			Aliases: aliases,
			Desc:    rel.desc,
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "amazonlinux-"+rel.version+"-image", rel.build, imgName),
					URL:    dlURL,
					SHA256: sha,
				}
			},
			DefaultDisk: "30G",
			DefaultRAM:  "4096",
			DefaultCPUs: "4",
			User:        "ec2-user",
			Password:    "admin",
			MetaData:    "instance-id: " + hostname + "-build\nlocal-hostname: " + hostname + "\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("ec2-user", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

dnf install -y git golang
command -v curl >/dev/null 2>&1 || dnf install -y --allowerasing curl
dnf clean all

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

printf 'ec2-user:admin\n' | chpasswd
usermod -U ec2-user || true
echo 'ec2-user ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

# Keep networking independent of cloud-init's build-time MAC/NIC match so any
# virtio NIC name gets DHCP across QEMU, thv-kvm, and thv-nitro.
rm -f /etc/systemd/network/10-cloud-init-*.network
mkdir -p /etc/systemd/network
cat <<'EOF' > /etc/systemd/network/20-ci-dhcp.network
[Match]
Name=en* eth*

[Network]
DHCP=yes
EOF
systemctl enable systemd-networkd

touch /etc/cloud/cloud-init.disabled

# Give slow TCG boots headroom past systemd's default device timeout.
mkdir -p /etc/systemd/system.conf.d
printf '[Manager]\nDefaultDeviceTimeoutSec=300\n' > /etc/systemd/system.conf.d/10-device-timeout.conf

if [ -f /etc/default/grub ]; then
	sed -i 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	grep -q '^GRUB_TIMEOUT=' /etc/default/grub || echo 'GRUB_TIMEOUT=0' >> /etc/default/grub
	if [ -f /boot/grub2/grub.cfg ]; then
		grub2-mkconfig -o /boot/grub2/grub.cfg
	fi
fi

rm -f /etc/ssh/sshd_config.d/*cloud-init*.conf
mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/ec2-user/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/system-release",
				"uname -r",
				"df -h /",
				"go version",
				"git --version",
				"sudo true",
				"systemctl is-active systemd-networkd",
				"ip -4 addr show",
			},
		},
	}
}
