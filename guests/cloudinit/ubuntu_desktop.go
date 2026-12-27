// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

type ubuntuDesktopRelease struct {
	version     string // "26.04", "26.10"
	codename    string // "resolute", "stonking"
	isLTS       bool
	releaseDir  string // e.g. "26.04/release-20261212"
	imageAMD64  string
	sha256AMD64 string
	imageARM64  string
	sha256ARM64 string
}

var (
	ubuntuDesktop2604Rel = ubuntuDesktopRelease{
		version:     "26.04",
		codename:    "resolute",
		isLTS:       true,
		releaseDir:  "26.04/release-20261212",
		imageAMD64:  "ubuntu-26.04-server-cloudimg-amd64.img",
		sha256AMD64: "3deac6366b7ab3a2f0c60e96292362ec707ea245c8a5d3cbdff02f5afaa6f1c0",
		imageARM64:  "ubuntu-26.04-server-cloudimg-arm64.img",
		sha256ARM64: "7fd0f52ad740e2ab1b174b3019eded655ed9334a5815098eb0e8c0056b9ee950",
	}
	ubuntuDesktop2610Rel = ubuntuDesktopRelease{
		version:     "26.10",
		codename:    "stonking",
		isLTS:       false,
		releaseDir:  "stonking/release-20261203",
		imageAMD64:  "ubuntu-26.10-server-cloudimg-amd64.img",
		sha256AMD64: "6a412b880c4ba62ce0a4834eebaf62dcc922471f186198871694284799e18680",
		imageARM64:  "ubuntu-26.10-server-cloudimg-arm64.img",
		sha256ARM64: "542e71c57dabd6c9a2b87c92f6d65b39f01334218634bcdbeb43b6fa81b7d588",
	}
)

// UbuntuDesktop2604 returns the builder for the Ubuntu Desktop 26.04 LTS amd64 image.
func UbuntuDesktop2604() ostopia.Builder { return ubuntuDesktopBuilder(ubuntuDesktop2604Rel, "amd64") }

// UbuntuDesktop2604ARM64 returns the builder for the Ubuntu Desktop 26.04 LTS arm64 image.
func UbuntuDesktop2604ARM64() ostopia.Builder {
	return ubuntuDesktopBuilder(ubuntuDesktop2604Rel, "arm64")
}

// UbuntuDesktop2610 returns the builder for the Ubuntu Desktop 26.10 amd64 image.
func UbuntuDesktop2610() ostopia.Builder { return ubuntuDesktopBuilder(ubuntuDesktop2610Rel, "amd64") }

// UbuntuDesktop2610ARM64 returns the builder for the Ubuntu Desktop 26.10 arm64 image.
func UbuntuDesktop2610ARM64() ostopia.Builder {
	return ubuntuDesktopBuilder(ubuntuDesktop2610Rel, "arm64")
}

func ubuntuDesktopBuilder(rel ubuntuDesktopRelease, arch string) ostopia.Builder {
	imgName := rel.imageAMD64
	sha256 := rel.sha256AMD64
	if arch == "arm64" {
		imgName = rel.imageARM64
		sha256 = rel.sha256ARM64
	}
	dlURL := "https://cloud-images.ubuntu.com/releases/" + rel.releaseDir + "/" + imgName

	suffix := ""
	if arch == "arm64" {
		suffix = "-arm64"
	}
	var aliases []string
	if rel.isLTS {
		aliases = append(aliases, "ubuntu-desktop"+suffix, "ubuntu-desktop-lts"+suffix)
	}
	aliases = append(aliases,
		"ubuntu-desktop-"+rel.version+suffix,
		"ubuntu-desktop-"+rel.codename+suffix,
	)

	var buildExtraArgs []string
	if arch == "amd64" {
		buildExtraArgs = []string{"-device", "VGA"}
	}

	hostname := "ubuntu-desktop-" + rel.version + "-ci"
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "ubuntu-desktop", Version: rel.version, Arch: arch},
			Aliases: aliases,
			Desc:    "Ubuntu Desktop " + rel.version + " (" + rel.codename + ")",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "ubuntu-desktop-image", rel.version, imgName),
					URL:    dlURL,
					SHA256: sha256,
				}
			},
			DefaultDisk:    "30G",
			DefaultRAM:     "4096",
			DefaultCPUs:    "2",
			BuildExtraArgs: buildExtraArgs,
			User:           "ubuntu",
			Password:       "admin",
			MetaData:       "instance-id: " + hostname + "-build\nlocal-hostname: " + hostname + "\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("ubuntu", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
export DEBIAN_FRONTEND=noninteractive
cloud-init status --wait >/dev/null || true

apt-get update -qq
# Prevent package postinst scripts (NetworkManager, gdm3, etc.) from starting
# daemons mid-build and disrupting the build SSH session.
printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d
chmod +x /usr/sbin/policy-rc.d
apt-get install -y -qq --no-install-recommends \
	git golang-go curl sudo \
	ubuntu-desktop-minimal network-manager network-manager-config-connectivity-ubuntu \
	avahi-daemon libnss-mdns dnsmasq-base nftables iptables ufw \
	gdm3 gnome-shell gnome-shell-ubuntu-extensions xwayland dbus-x11 dbus-user-session \
	xdg-utils xdg-desktop-portal xdg-desktop-portal-gnome xdg-desktop-portal-gtk \
	xdg-user-dirs xdg-user-dirs-gtk gnome-keyring polkitd \
	libayatana-appindicator3-1 epiphany-browser \
	libgl1-mesa-dri mesa-vulkan-drivers
rm -f /usr/sbin/policy-rc.d
apt-get clean
rm -rf /var/lib/apt/lists/*

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'ubuntu ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

# Configure authentic Ubuntu Desktop networking: netplan -> NetworkManager -> systemd-resolved.
rm -f /etc/netplan/50-cloud-init.yaml /etc/systemd/network/10-cloud-init-*.network
cat <<'EOF' > /etc/netplan/01-network-manager-all.yaml
# Let NetworkManager manage all devices on this system
network:
  version: 2
  renderer: NetworkManager
EOF
chmod 600 /etc/netplan/01-network-manager-all.yaml
netplan generate
systemctl disable systemd-networkd-wait-online 2>/dev/null || true
systemctl enable NetworkManager systemd-resolved avahi-daemon gdm3

` + onDemandGUISetupSnippet + `

touch /etc/cloud/cloud-init.disabled
` + grubHeadlessSetupSnippet + `
mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/ubuntu/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/os-release | head -n 4",
				"df -h /",
				"go version",
				"git --version",
				"sudo true",
				"systemctl get-default",
				"systemctl is-active NetworkManager systemd-resolved",
				"nmcli -t -f DEVICE,TYPE,STATE,CONNECTION dev status",
				"resolvectl status | head -n 20",
			},
		},
	}
}
