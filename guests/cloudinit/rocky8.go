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
	rockyVersion     = "8.10"
	rockyBuild       = "20240528.0"
	rockyImageAMD64  = "Rocky-8-GenericCloud-Base-" + rockyVersion + "-" + rockyBuild + ".x86_64.qcow2"
	rockySHA256AMD64 = "e56066c58606191e96184de9a9183a3af33c59bcbd8740d8b10ca054a7a89c14"
	rockyImageARM64  = "Rocky-8-GenericCloud-Base-" + rockyVersion + "-" + rockyBuild + ".aarch64.qcow2"
	rockySHA256ARM64 = "946b5b9845aa5e3ed98f1bc6ee9873201712a2aef01b87731aed16857e0ca13f"
)

// Rocky8 returns the builder for the Rocky Linux 8.10 amd64 QEMU CI guest image.
func Rocky8() ostopia.Builder { return rocky8ForArch("amd64") }

// Rocky8ARM64 returns the builder for the Rocky Linux 8.10 arm64 QEMU CI guest image.
func Rocky8ARM64() ostopia.Builder { return rocky8ForArch("arm64") }

func rocky8ForArch(arch string) ostopia.Builder {
	imgName := rockyImageAMD64
	urlArch := "x86_64"
	sha := rockySHA256AMD64
	aliases := []string{"rocky-8", "rocky"}
	var extractKernel, extractInitrd string
	var arm64KernelStage string
	if arch == "arm64" {
		imgName = rockyImageARM64
		urlArch = "aarch64"
		sha = rockySHA256ARM64
		aliases = []string{"rocky-8-arm64", "rocky-arm64"}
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
	dlURL := "https://dl.rockylinux.org/pub/rocky/" + rockyVersion + "/images/" + urlArch + "/" + imgName
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "rocky", Version: "8", Arch: arch},
			Aliases: aliases,
			Desc:    "Rocky Linux " + rockyVersion,
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "rocky-8-image", rockyVersion, imgName),
					URL:    dlURL,
					SHA256: sha,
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
	if [ -f /boot/efi/EFI/rocky/grub.cfg ]; then
		grub2-mkconfig -o /boot/efi/EFI/rocky/grub.cfg
	else
		grub2-mkconfig -o /boot/grub2/grub.cfg
	fi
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
