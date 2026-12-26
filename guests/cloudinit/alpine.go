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
	alpineBranch      = "v3.25"
	alpineVersion     = "3.25.0"
	alpineImageAMD64  = "alpine-" + alpineVersion + "-x86_64-cloudinit-r0.qcow2"
	alpineSHA256AMD64 = "395378f97b91a9badf8e01594f6e6347a285d94996ce51142069fc2c1484b23e"
	alpineImageARM64  = "alpine-" + alpineVersion + "-aarch64-cloudinit-r0.qcow2"
	alpineSHA512ARM64 = "aa75553feb2d73eceb6c53ff93f2f979de4fa397bb8f169fa32d933d9120b0f182f7f019759c8417efcb2e2793120dd46da1e9efe4ba61fbf480043c4a2d55f5"
	alpineURLBase     = "https://dl-cdn.alpinelinux.org/alpine/" + alpineBranch + "/releases/cloud/"
)

// Alpine returns the builder for the Alpine Linux amd64 QEMU CI guest image.
func Alpine() ostopia.Builder { return alpineForArch("amd64") }

// AlpineARM64 returns the builder for the Alpine Linux arm64 QEMU CI guest image.
func AlpineARM64() ostopia.Builder { return alpineForArch("arm64") }

func alpineForArch(arch string) ostopia.Builder {
	imgName := alpineImageAMD64
	aliases := []string{"alpine", "alpine-3.25"}
	var sha256Sum, sha512Sum string
	sha256Sum = alpineSHA256AMD64
	if arch == "arm64" {
		imgName = alpineImageARM64
		aliases = []string{"alpine-arm64", "alpine-3.25-arm64"}
		sha256Sum = ""
		sha512Sum = alpineSHA512ARM64
	}
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "linux", Distro: "alpine", Version: "3.25", Arch: arch},
			Aliases: aliases,
			Desc:    "Alpine Linux " + alpineVersion + " (" + arch + ") QEMU guest image",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "alpine-image", alpineVersion, imgName),
					URL:    alpineURLBase + imgName,
					SHA256: sha256Sum,
					SHA512: sha512Sum,
				}
			},
			DefaultDisk: "20G",
			DefaultRAM:  "2048",
			DefaultCPUs: "2",
			User:        "alpine",
			Password:    "admin",
			MetaData:    "instance-id: alpine-ci-build\nlocal-hostname: alpine-ci\n",
			UserData: func(key string) string {
				return qemubuild.StandardUserData("alpine", "admin", "/bin/ash", key)
			},
			CrossGOOS:   "linux",
			SetupCmd:    `if command -v doas >/dev/null 2>&1; then doas sh -eu; else sudo sh -eu; fi`,
			PoweroffCmd: "sudo poweroff",
			Compact:     true,
			SetupScript: `
cloud-init status --wait >/dev/null || true
cloud-init status || true

apk add --no-cache bash curl doas git go sudo
install -d /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher

mkdir -p /etc/sudoers.d /etc/doas.d
echo 'alpine ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/alpine
chmod 0440 /etc/sudoers.d/alpine
echo 'permit nopass alpine' > /etc/doas.d/alpine.conf

printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

cat /etc/network/interfaces || true
printf 'auto lo\niface lo inet loopback\n\nauto eth0\niface eth0 inet dhcp\n' > /etc/network/interfaces
rc-update add networking boot || true

touch /etc/cloud/cloud-init.disabled
for s in cloud-init-local cloud-init cloud-config cloud-final; do
	rc-update del "$s" default 2>/dev/null || true
	rc-update del "$s" boot 2>/dev/null || true
done

for f in /boot/limine.conf /boot/limine/limine.conf; do
	if [ -f "$f" ]; then
		sed -i 's/^timeout:.*/timeout: 0/' "$f"
	fi
done

mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/alpine/.ssh/authorized_keys /root/.ssh/authorized_keys
`,
			VerifyCmds: []string{
				"cat /etc/alpine-release",
				"df -h /",
				"go version",
				"git --version",
				"sudo true",
				"doas true",
				"rc-service networking status",
			},
		},
	}
}
