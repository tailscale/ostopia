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
	gentooAMD64Build  = "20261227T170109Z"
	gentooAMD64Image  = "di-amd64-cloudinit-" + gentooAMD64Build + ".qcow2"
	gentooAMD64URL    = "https://distfiles.gentoo.org/releases/amd64/autobuilds/" + gentooAMD64Build + "/" + gentooAMD64Image
	gentooAMD64SHA256 = "600397c200b5aa9fbb9f49fa3a4e6411b1af2dcfe79e58a073a9e55ca77d3adc"

	gentooARM64Build  = "20261227T234611Z"
	gentooARM64Image  = "di-arm64-cloudinit-" + gentooARM64Build + ".qcow2"
	gentooARM64URL    = "https://distfiles.gentoo.org/releases/arm64/autobuilds/" + gentooARM64Build + "/" + gentooARM64Image
	gentooARM64SHA256 = "f84b4d2268610110d4e5a0c44805e5db2dd2504425b0b94b2b2a9d2d46567cec"
)

// Gentoo returns the builder for the Gentoo Linux (amd64) UEFI CI guest image.
func Gentoo() ostopia.Builder { return gentooForArch("amd64") }

// GentooARM64 returns the builder for the Gentoo Linux (arm64) UEFI CI guest image.
func GentooARM64() ostopia.Builder { return gentooForArch("arm64") }

func gentooForArch(arch string) ostopia.Builder {
	buildVer := gentooAMD64Build
	imgName := gentooAMD64Image
	dlURL := gentooAMD64URL
	sha := gentooAMD64SHA256
	aliases := []string{"gentoo", "gentoo-rolling"}
	if arch == "arm64" {
		buildVer = gentooARM64Build
		imgName = gentooARM64Image
		dlURL = gentooARM64URL
		sha = gentooARM64SHA256
		aliases = []string{"gentoo-arm64", "gentoo-rolling-arm64"}
	}

	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "gentoo", Version: "rolling", Arch: arch},
			Aliases: aliases,
			Desc:    "Gentoo Linux",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "gentoo-image", buildVer, imgName),
					URL:    dlURL,
					SHA256: sha,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "4096",
			DefaultCPUs: "2",
			UEFI:        true,
			User:        "gentoo",
			Password:    "admin",
			MetaData:    "instance-id: gentoo-ci-build\nlocal-hostname: gentoo-ci\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("gentoo", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

mkdir -p /etc/sudoers.d
echo 'gentoo ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

mkdir -p /etc/profile.d
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

rm -f /etc/systemd/network/10-cloud-init-*.network
mkdir -p /etc/systemd/network
cat > /etc/systemd/network/20-wired.network << 'NETEOF'
[Match]
Type=ether

[Network]
DHCP=yes
NETEOF
systemctl enable systemd-networkd systemd-resolved sshd

mkdir -p /etc/cloud
touch /etc/cloud/cloud-init.disabled

if [ -f /etc/default/grub ]; then
	sed -i -E 's/^#?GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	if command -v grub-mkconfig >/dev/null 2>&1; then
		grub-mkconfig -o /boot/grub/grub.cfg || true
	fi
fi

mkdir -p /etc/ssh/sshd_config.d
rm -f /etc/ssh/sshd_config.d/50-cloud-init.conf
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
if [ -f /etc/ssh/sshd_config ]; then
	sed -i -E \
		-e 's/^#?PasswordAuthentication .*/PasswordAuthentication yes/' \
		-e 's/^#?UseDNS .*/UseDNS no/' \
		-e 's/^#?PermitRootLogin .*/PermitRootLogin no/' \
		/etc/ssh/sshd_config
fi
rm -f /home/gentoo/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/os-release | head -n 4",
				"df -h /",
				"emerge --version",
				"curl --version | head -n 1",
				"sudo true",
				"systemctl is-active systemd-networkd systemd-resolved",
				"networkctl status --no-pager",
			},
		},
	}
}
