// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

type debianRelease struct {
	version       string // "12", "13", "14"
	codename      string // "bookworm", "trixie", "forky"
	track         string // "oldstable", "stable", "testing"
	isDefault     bool
	urlPath       string // path under https://cloud.debian.org/images/cloud/
	imageAMD64    string
	sha512AMD64   string
	imageARM64    string
	sha512ARM64   string
	imageRISCV64  string
	sha512RISCV64 string
}

var (
	debian12Rel = debianRelease{
		version:     "12",
		codename:    "bookworm",
		track:       "oldstable",
		urlPath:     "bookworm/20261217-2695",
		imageAMD64:  "debian-12-generic-amd64-20261217-2695.qcow2",
		sha512AMD64: "f06282cbd7cff52406d93e1bf205ec41c0d841bbac9664fc32044b148bb96033fff736655b5dff045f887927c41973ba7a697198af8ed6a6bca4ff38872f9ef9",
		imageARM64:  "debian-12-generic-arm64-20261217-2695.qcow2",
		sha512ARM64: "b8b49b5b4aff738e0909652086de4d17c6f4018ea936e6ad415136a490315bf40a7b2e6b70dab81fc28f1dac462a88335d1334de02868a28ced292aa66308fa4",
	}
	debian13Rel = debianRelease{
		version:       "13",
		codename:      "trixie",
		track:         "stable",
		isDefault:     true,
		urlPath:       "trixie/20261217-2695",
		imageAMD64:    "debian-13-generic-amd64-20261217-2695.qcow2",
		sha512AMD64:   "9f1a8c1fbca490070086a4c815400a9e6da6815aabe14cc855f295177feb51b4d24eb88beeafcd8979231f7b0571b03cea264aa4a1c4eb8e18fcbcf8fb953c96",
		imageARM64:    "debian-13-generic-arm64-20261217-2695.qcow2",
		sha512ARM64:   "659b0c994ed75fc74aeeb1b199b25c584caac2128726546343165e9b5bf5598f838cd6ed72c0a8114498722b796bb5cb3b39fce2a7c435f7f431b3ba03b10a9d",
		imageRISCV64:  "debian-13-generic-riscv64-20261217-2695.qcow2",
		sha512RISCV64: "e1fb0b97c00f83f0f1a593ae262d142cffa334a7b8cd6a6745956f261ca3d4028978e6e57bbe880401346ca03452835d7c4fd12bcb1a025952cf56ad7f6f75a1",
	}
	debian14Rel = debianRelease{
		version:     "14",
		codename:    "forky",
		track:       "testing",
		urlPath:     "forky/daily/20261226-2704",
		imageAMD64:  "debian-14-generic-amd64-daily-20261226-2704.qcow2",
		sha512AMD64: "406fcb391ff9a021fa48df20e3d7a84252ed7bf52b993cbbb3350aa0a15c9948dfc2616f87c41f78334bed6e5d3e88f457b373c826fc99ce6bda7b37a9631a08",
		imageARM64:  "debian-14-generic-arm64-daily-20261226-2704.qcow2",
		sha512ARM64: "ee3d333494bbfd8688c7731050784304f53dcdb47ddf5165b066f2607d8d93800b914c49c74e19c8bfa0112c33a90196ff86dfb76c2db41f1797d10dd59c4262",
	}
)

// Debian12 returns the builder for the Debian 12 (bookworm) amd64 server image.
func Debian12() ostopia.Builder { return debianBuilder(debian12Rel, "amd64", false) }

// Debian12ARM64 returns the builder for the Debian 12 (bookworm) arm64 server image.
func Debian12ARM64() ostopia.Builder { return debianBuilder(debian12Rel, "arm64", false) }

// Debian13 returns the builder for the Debian 13 (trixie) amd64 server image.
func Debian13() ostopia.Builder { return debianBuilder(debian13Rel, "amd64", false) }

// Debian13ARM64 returns the builder for the Debian 13 (trixie) arm64 server image.
func Debian13ARM64() ostopia.Builder { return debianBuilder(debian13Rel, "arm64", false) }

// Debian13RISCV64 returns the builder for the Debian 13 (trixie) riscv64 server image.
func Debian13RISCV64() ostopia.Builder { return debianBuilder(debian13Rel, "riscv64", false) }

// Debian14 returns the builder for the Debian 14 (forky) amd64 server image.
func Debian14() ostopia.Builder { return debianBuilder(debian14Rel, "amd64", false) }

// Debian14ARM64 returns the builder for the Debian 14 (forky) arm64 server image.
func Debian14ARM64() ostopia.Builder { return debianBuilder(debian14Rel, "arm64", false) }

// DebianDesktop12 returns the builder for the Debian 12 (bookworm) amd64 desktop image.
func DebianDesktop12() ostopia.Builder { return debianBuilder(debian12Rel, "amd64", true) }

// DebianDesktop12ARM64 returns the builder for the Debian 12 (bookworm) arm64 desktop image.
func DebianDesktop12ARM64() ostopia.Builder { return debianBuilder(debian12Rel, "arm64", true) }

// DebianDesktop13 returns the builder for the Debian 13 (trixie) amd64 desktop image.
func DebianDesktop13() ostopia.Builder { return debianBuilder(debian13Rel, "amd64", true) }

// DebianDesktop13ARM64 returns the builder for the Debian 13 (trixie) arm64 desktop image.
func DebianDesktop13ARM64() ostopia.Builder { return debianBuilder(debian13Rel, "arm64", true) }

// DebianDesktop14 returns the builder for the Debian 14 (forky) amd64 desktop image.
func DebianDesktop14() ostopia.Builder { return debianBuilder(debian14Rel, "amd64", true) }

// DebianDesktop14ARM64 returns the builder for the Debian 14 (forky) arm64 desktop image.
func DebianDesktop14ARM64() ostopia.Builder { return debianBuilder(debian14Rel, "arm64", true) }

func debianBuilder(rel debianRelease, arch string, desktop bool) ostopia.Builder {
	imgName := rel.imageAMD64
	sha512 := rel.sha512AMD64
	switch arch {
	case "arm64":
		imgName = rel.imageARM64
		sha512 = rel.sha512ARM64
	case "riscv64":
		imgName = rel.imageRISCV64
		sha512 = rel.sha512RISCV64
	}
	dlURL := "https://cloud.debian.org/images/cloud/" + rel.urlPath + "/" + imgName

	distro := "debian"
	aliasPrefix := "debian"
	hostname := "debian-" + rel.version + "-ci"
	desc := "Debian " + rel.version + " (" + rel.codename + ")"
	diskSize := "20G"
	ramMB := "2048"
	if desktop {
		distro = "debian-desktop"
		aliasPrefix = "debian-desktop"
		hostname = "debian-desktop-" + rel.version + "-ci"
		desc = "Debian " + rel.version + " (" + rel.codename + ") Desktop"
		diskSize = "30G"
		ramMB = "4096"
	}

	var aliases []string
	suffix := ""
	if arch != "amd64" {
		suffix = "-" + arch
	}
	if rel.isDefault {
		aliases = append(aliases, aliasPrefix+suffix)
	}
	aliases = append(aliases,
		aliasPrefix+"-"+rel.version+suffix,
		aliasPrefix+"-"+rel.codename+suffix,
		aliasPrefix+"-"+rel.track+suffix,
	)

	var setupScript string
	var verifyCmds []string
	if !desktop {
		setupScript = `
export DEBIAN_FRONTEND=noninteractive
cloud-init status --wait >/dev/null || true

apt-get update -qq
apt-get install -y -qq git golang-go curl sudo
apt-get clean
rm -rf /var/lib/apt/lists/*

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'debian ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

# Keep networking independent of cloud-init's build-time MAC/NIC match so any
# virtio NIC name (ens3, enp0s1, eth0) gets DHCP across QEMU, thv, and Nitro.
rm -f /etc/netplan/50-cloud-init.yaml /etc/systemd/network/10-cloud-init-*.network
if command -v netplan >/dev/null 2>&1; then
	cat <<'EOF' > /etc/netplan/01-ci-dhcp.yaml
network:
  version: 2
  renderer: networkd
  ethernets:
    all-en:
      match:
        name: "en*"
      dhcp4: true
      optional: true
    all-eth:
      match:
        name: "eth*"
      dhcp4: true
      optional: true
EOF
	chmod 600 /etc/netplan/01-ci-dhcp.yaml
	netplan generate
elif [ -d /etc/systemd/network ]; then
	cat <<'EOF' > /etc/systemd/network/20-ci-dhcp.network
[Match]
Name=en* eth*

[Network]
DHCP=yes
EOF
fi

touch /etc/cloud/cloud-init.disabled
mkdir -p /etc/systemd/system.conf.d
printf '[Manager]\nDefaultDeviceTimeoutSec=300\n' > /etc/systemd/system.conf.d/10-device-timeout.conf
` + grubHeadlessSetupSnippet + `
mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/debian/.ssh/authorized_keys /root/.ssh/authorized_keys
`
		verifyCmds = []string{
			"cat /etc/debian_version",
			"df -h /",
			"go version",
			"git --version",
			"sudo true",
			"ip -4 addr show",
			"cat /etc/resolv.conf",
		}
	} else {
		setupScript = `
export DEBIAN_FRONTEND=noninteractive
cloud-init status --wait >/dev/null || true

apt-get update -qq
# Prevent package postinst scripts (NetworkManager, gdm3, etc.) from starting
# daemons mid-build and disrupting the build SSH session.
printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d
chmod +x /usr/sbin/policy-rc.d
apt-get install -y -qq --no-install-recommends \
	git golang-go curl sudo \
	network-manager avahi-daemon libnss-mdns libnss-myhostname \
	dnsmasq-base nftables \
	gdm3 gnome-core xwayland dbus-x11 dbus-user-session \
	xdg-utils xdg-desktop-portal xdg-desktop-portal-gnome xdg-desktop-portal-gtk \
	xdg-user-dirs xdg-user-dirs-gtk gnome-keyring polkitd \
	gnome-shell-extension-appindicator firefox-esr \
	libgl1-mesa-dri mesa-vulkan-drivers
rm -f /usr/sbin/policy-rc.d
apt-get clean
rm -rf /var/lib/apt/lists/*

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'debian ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

# Match official Debian Desktop ISO networking: NetworkManager owns NICs and
# /etc/resolv.conf directly with stock NetworkManager.conf (managed=false) and
# no /etc/netplan or systemd-resolved.
rm -rf /etc/netplan /etc/systemd/network/10-cloud-init-*.network /etc/network/interfaces.d/*
mkdir -p /etc/network/interfaces.d
cat <<'EOF' > /etc/network/interfaces
# interfaces(5) file used by ifup(8) and ifdown(8)
# Include files from /etc/network/interfaces.d:
source /etc/network/interfaces.d/*
EOF
systemctl disable systemd-networkd systemd-networkd.socket systemd-networkd-wait-online 2>/dev/null || true
apt-get purge -y -qq systemd-resolved netplan.io 2>/dev/null || true
rm -f /etc/resolv.conf
systemctl enable NetworkManager avahi-daemon gdm3

` + onDemandGUISetupSnippet + `

touch /etc/cloud/cloud-init.disabled
mkdir -p /etc/systemd/system.conf.d
printf '[Manager]\nDefaultDeviceTimeoutSec=300\n' > /etc/systemd/system.conf.d/10-device-timeout.conf
` + grubHeadlessSetupSnippet + `
mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/debian/.ssh/authorized_keys /root/.ssh/authorized_keys
`
		verifyCmds = []string{
			"cat /etc/debian_version",
			"df -h /",
			"go version",
			"git --version",
			"sudo true",
			"systemctl get-default",
			"systemctl is-active NetworkManager",
			"nmcli -t -f DEVICE,TYPE,STATE,CONNECTION dev status",
			"cat /etc/resolv.conf",
		}
	}

	var buildExtraArgs []string
	if arch == "amd64" {
		// Upstream Debian BIOS GRUB initializes video before our headless GRUB
		// config is installed, so attach a temporary VGA device for the first boot.
		buildExtraArgs = []string{"-device", "VGA"}
	}

	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: distro, Version: rel.version, Arch: arch},
			Aliases: aliases,
			Desc:    desc,
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "debian-image", rel.version, imgName),
					URL:    dlURL,
					SHA512: sha512,
				}
			},
			DefaultDisk:    diskSize,
			DefaultRAM:     ramMB,
			DefaultCPUs:    "4",
			BuildExtraArgs: buildExtraArgs,
			User:           "debian",
			Password:       "admin",
			MetaData:       "instance-id: " + hostname + "-build\nlocal-hostname: " + hostname + "\n",
			// Provide an explicit NoCloud network-config matching en*/eth* so
			// cloud-init-local configures DHCP even when slow TCG delays
			// virtio_net PCI probing past cloud-init-local.service.
			NetworkConfig: "version: 2\nethernets:\n  all-en:\n    match:\n      name: \"en*\"\n    dhcp4: true\n  all-eth:\n    match:\n      name: \"eth*\"\n    dhcp4: true\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("debian", "admin", "/bin/bash", key)
			},
			CrossGOOS:   "linux",
			Compact:     true,
			SetupScript: setupScript,
			VerifyCmds:  verifyCmds,
		},
	}
}
