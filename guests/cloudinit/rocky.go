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

type rockyRelease struct {
	major       string
	fullVersion string
	build       string
	sha256AMD64 string
	sha256ARM64 string
	isLatest    bool
}

var (
	rocky8Release = rockyRelease{
		major:       "8",
		fullVersion: "8.10",
		build:       "20240528.0",
		sha256AMD64: "e56066c58606191e96184de9a9183a3af33c59bcbd8740d8b10ca054a7a89c14",
		sha256ARM64: "946b5b9845aa5e3ed98f1bc6ee9873201712a2aef01b87731aed16857e0ca13f",
	}
	rocky9Release = rockyRelease{
		major:       "9",
		fullVersion: "9.9",
		build:       "20261112.0",
		sha256AMD64: "4f88f4209de50813d8054ab97309e7169a580206a0c4ea04f375d36c4846d50e",
		sha256ARM64: "5fe11a8bb45c1e7e8b51f4dd9bb21c7b79aef29dffcfa61b52b9a82ac1cd1c38",
	}
	rocky10Release = rockyRelease{
		major:       "10",
		fullVersion: "10.3",
		build:       "20261112.0",
		sha256AMD64: "68eae06d402c8b19e7dca06e85bdc43a3476089afa3ee20d93d0d43cf9871e9e",
		sha256ARM64: "a690512d4f0a9bb8dc0d17f2727ec561aa28d16055bf0cd33bd7ac80529d545c",
		isLatest:    true,
	}
)

// Rocky8 returns the builder for the Rocky Linux 8.10 amd64 CI guest image.
func Rocky8() ostopia.Builder { return rockyForArch(rocky8Release, "amd64") }

// Rocky8ARM64 returns the builder for the Rocky Linux 8.10 arm64 CI guest image.
func Rocky8ARM64() ostopia.Builder { return rockyForArch(rocky8Release, "arm64") }

// Rocky9 returns the builder for the Rocky Linux 9.9 amd64 CI guest image.
func Rocky9() ostopia.Builder { return rockyForArch(rocky9Release, "amd64") }

// Rocky9ARM64 returns the builder for the Rocky Linux 9.9 arm64 CI guest image.
func Rocky9ARM64() ostopia.Builder { return rockyForArch(rocky9Release, "arm64") }

// Rocky10 returns the builder for the Rocky Linux 10.3 amd64 CI guest image.
func Rocky10() ostopia.Builder { return rockyForArch(rocky10Release, "amd64") }

// Rocky10ARM64 returns the builder for the Rocky Linux 10.3 arm64 CI guest image.
func Rocky10ARM64() ostopia.Builder { return rockyForArch(rocky10Release, "arm64") }

func rockyForArch(rel rockyRelease, arch string) ostopia.Builder {
	urlArch := "x86_64"
	sha := rel.sha256AMD64
	aliases := []string{"rocky-" + rel.major, "rocky-" + rel.fullVersion}
	if rel.isLatest {
		aliases = append(aliases, "rocky")
	}
	var extractKernel, extractInitrd string
	var arm64KernelStage string
	if arch == "arm64" {
		urlArch = "aarch64"
		sha = rel.sha256ARM64
		aliases = []string{"rocky-" + rel.major + "-arm64", "rocky-" + rel.fullVersion + "-arm64"}
		if rel.isLatest {
			aliases = append(aliases, "rocky-arm64")
		}
		if rel.major == "8" {
			// Extract an uncompressed AArch64 PE/COFF EFI-stub Image and initramfs
			// to tmpfs (/run) so runtime boots use direct-kernel boot and bypass
			// Rocky 8's old shim/grubaa64.efi, which triggers a Synchronous
			// Exception under strict-NX AArch64 EDK2 (2025.11+ / CLOUDHV_EFI.fd).
			extractKernel = "/run/ostopia-kernel"
			extractInitrd = "/run/ostopia-initrd"
			arm64KernelStage = `
kver=$(uname -r)
if gzip -t "/boot/vmlinuz-${kver}" 2>/dev/null; then
	gzip -dc "/boot/vmlinuz-${kver}" > /run/ostopia-kernel
else
	cp "/boot/vmlinuz-${kver}" /run/ostopia-kernel
fi
cp "/boot/initramfs-${kver}.img" /run/ostopia-initrd
chmod 0644 /run/ostopia-kernel /run/ostopia-initrd
`
		}
	}

	imgName := fmt.Sprintf("Rocky-%s-GenericCloud-Base-%s-%s.%s.qcow2", rel.major, rel.fullVersion, rel.build, urlArch)
	dlURL := fmt.Sprintf("https://dl.rockylinux.org/pub/rocky/%s/images/%s/%s", rel.fullVersion, urlArch, imgName)

	grubCmd := `grub2-mkconfig -o /boot/grub2/grub.cfg`
	if rel.major == "8" {
		grubCmd = `if [ -f /boot/efi/EFI/rocky/grub.cfg ]; then
		grub2-mkconfig -o /boot/efi/EFI/rocky/grub.cfg
	else
		grub2-mkconfig -o /boot/grub2/grub.cfg
	fi`
	}

	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "rocky", Version: rel.major, Arch: arch},
			Aliases: aliases,
			Desc:    "Rocky Linux " + rel.fullVersion,
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "rocky-"+rel.major+"-image", rel.fullVersion, imgName),
					URL:    dlURL,
					SHA256: sha,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "4096",
			DefaultCPUs: "2",
			UEFI:        rel.major != "8",
			User:        "rocky",
			Password:    "admin",
			MetaData:    fmt.Sprintf("instance-id: rocky-%s-ci-build\nlocal-hostname: rocky-%s-ci\n", rel.major, rel.major),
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
	` + grubCmd + `
fi

mkdir -p /etc/ssh/sshd_config.d
rm -f /etc/ssh/sshd_config.d/50-cloud-init.conf
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
sed -i -E \
	-e 's/^#?PasswordAuthentication .*/PasswordAuthentication yes/' \
	-e 's/^#?UseDNS .*/UseDNS no/' \
	-e 's/^#?PermitRootLogin .*/PermitRootLogin no/' \
	/etc/ssh/sshd_config
grep -q '^PasswordAuthentication yes' /etc/ssh/sshd_config || echo 'PasswordAuthentication yes' >> /etc/ssh/sshd_config
grep -q '^UseDNS no' /etc/ssh/sshd_config || echo 'UseDNS no' >> /etc/ssh/sshd_config
grep -q '^PermitRootLogin no' /etc/ssh/sshd_config || echo 'PermitRootLogin no' >> /etc/ssh/sshd_config
rm -f /home/rocky/.ssh/authorized_keys /root/.ssh/authorized_keys
` + arm64KernelStage,
			ExtractKernelFrom: extractKernel,
			ExtractInitrdFrom: extractInitrd,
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
