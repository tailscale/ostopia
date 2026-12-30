// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"fmt"
	"path/filepath"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
)

type openSUSERelease struct {
	version     string
	desc        string
	amd64Name   string
	amd64URL    string
	amd64SHA256 string
	arm64Name   string
	arm64URL    string
	arm64SHA256 string
	isDefault   bool
}

var (
	openSUSE161Release = openSUSERelease{
		version:     "16.1",
		desc:        "openSUSE Leap 16.1",
		amd64Name:   "Leap-16.1-Minimal-VM.x86_64-Cloud-Build4.15.qcow2",
		amd64URL:    "https://download.opensuse.org/distribution/leap/16.1/appliances/Leap-16.1-Minimal-VM.x86_64-Cloud-Build4.15.qcow2",
		amd64SHA256: "676271de2bbdf4844edf577fb9e6614e3fb08e5756a36ede2075b08e5647236a",
		arm64Name:   "Leap-16.1-Minimal-VM.aarch64-Cloud-Build4.15.qcow2",
		arm64URL:    "https://download.opensuse.org/distribution/leap/16.1/appliances/Leap-16.1-Minimal-VM.aarch64-Cloud-Build4.15.qcow2",
		arm64SHA256: "cd89300210bf0492dbf97efcc0097bf141f961c6225df91ed3c989b183c2da5c",
		isDefault:   true,
	}
	// Tumbleweed rotates SnapshotYYYYMMDD appliances frequently without keeping
	// old snapshots under /history/, so use the unversioned Cloud rolling link.
	openSUSETumbleweedRelease = openSUSERelease{
		version:   "tumbleweed",
		desc:      "openSUSE Tumbleweed",
		amd64Name: "openSUSE-Tumbleweed-Minimal-VM.x86_64-Cloud.qcow2",
		amd64URL:  "https://download.opensuse.org/tumbleweed/appliances/openSUSE-Tumbleweed-Minimal-VM.x86_64-Cloud.qcow2",
		arm64Name: "openSUSE-Tumbleweed-Minimal-VM.aarch64-Cloud.qcow2",
		arm64URL:  "https://download.opensuse.org/ports/aarch64/tumbleweed/appliances/openSUSE-Tumbleweed-Minimal-VM.aarch64-Cloud.qcow2",
	}
)

// OpenSUSE161 returns the builder for the openSUSE Leap 16.1 amd64 CI image.
func OpenSUSE161() ostopia.Builder { return openSUSEForArch(openSUSE161Release, "amd64") }

// OpenSUSE161ARM64 returns the builder for the openSUSE Leap 16.1 arm64 CI image.
func OpenSUSE161ARM64() ostopia.Builder { return openSUSEForArch(openSUSE161Release, "arm64") }

// OpenSUSETumbleweed returns the builder for the openSUSE Tumbleweed amd64 CI image.
func OpenSUSETumbleweed() ostopia.Builder {
	return openSUSEForArch(openSUSETumbleweedRelease, "amd64")
}

// OpenSUSETumbleweedARM64 returns the builder for the openSUSE Tumbleweed arm64 CI image.
func OpenSUSETumbleweedARM64() ostopia.Builder {
	return openSUSEForArch(openSUSETumbleweedRelease, "arm64")
}

func openSUSEForArch(rel openSUSERelease, arch string) ostopia.Builder {
	imgName := rel.amd64Name
	dlURL := rel.amd64URL
	sha := rel.amd64SHA256
	aliases := []string{"opensuse-" + rel.version}
	if rel.isDefault {
		aliases = append(aliases, "opensuse", "opensuse-leap")
	} else {
		aliases = append(aliases, "tumbleweed")
	}
	if arch == "arm64" {
		imgName = rel.arm64Name
		dlURL = rel.arm64URL
		sha = rel.arm64SHA256
		aliases = []string{"opensuse-" + rel.version + "-arm64"}
		if rel.isDefault {
			aliases = append(aliases, "opensuse-arm64", "opensuse-leap-arm64")
		} else {
			aliases = append(aliases, "tumbleweed-arm64")
		}
	}

	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "opensuse", Version: rel.version, Arch: arch},
			Aliases: aliases,
			Desc:    rel.desc,
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "opensuse-"+rel.version+"-image", imgName),
					URL:    dlURL,
					SHA256: sha,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "4096",
			DefaultCPUs: "2",
			UEFI:        true,
			User:        "opensuse",
			Password:    "admin",
			MetaData:    fmt.Sprintf("instance-id: opensuse-%s-ci-build\nlocal-hostname: opensuse-%s-ci\n", rel.version, rel.version),
			UserData: func(key string) string {
				return qemubuild.StandardUserData("opensuse", "admin", "/bin/bash", key)
			},
			CrossGOOS: "linux",
			Compact:   true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

zypper --non-interactive --gpg-auto-import-keys refresh
zypper --non-interactive install --no-recommends git curl sudo
zypper --non-interactive clean --all

install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

echo 'opensuse ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

# Remove MAC-pinned cloud-init connection profiles so NetworkManager brings up
# DHCP on whichever VirtIO NIC name/MAC the runtime VMM presents.
nmcli -t -f NAME,TYPE,DEVICE con show || true
rm -f /etc/NetworkManager/system-connections/cloud-init-*.nmconnection
rm -f /etc/systemd/network/10-cloud-init-*.network
rm -f /etc/sysconfig/network/ifcfg-eth* /etc/sysconfig/network/ifcfg-en*

touch /etc/cloud/cloud-init.disabled

if [ -f /etc/default/grub ]; then
	sed -i 's/^GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' /etc/default/grub
	if command -v grub2-mkconfig >/dev/null 2>&1; then
		grub2-mkconfig -o /boot/grub2/grub.cfg || true
	fi
fi
if [ -f /boot/efi/loader/loader.conf ]; then
	sed -i 's/^timeout .*/timeout 0/' /boot/efi/loader/loader.conf || true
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
rm -f /home/opensuse/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/os-release | head -n 4",
				"df -h /",
				"git --version",
				"sudo true",
				"systemctl is-active NetworkManager",
				"nmcli -t -f DEVICE,TYPE,STATE,CONNECTION dev status",
				"cat /etc/resolv.conf",
			},
		},
	}
}
