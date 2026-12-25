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
	omniosRelease = "r151060"
	omniosImage   = "omnios-" + omniosRelease + ".cloud.qcow2"
	omniosURL     = "https://downloads.omnios.org/media/stable/" + omniosImage
	omniosSHA256  = "fbc636747d3e099d2c226c56648a0eabebbc7f1540a8ec9c99b67ceeb6f9b4c1"
)

// Illumos returns the builder for the illumos (OmniOS) QEMU CI guest image.
func Illumos() ostopia.Builder {
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "illumos", Distro: "omnios", Version: "r151060", Arch: "amd64"},
			Aliases: []string{"illumos", "omnios"},
			Desc:    "illumos (OmniOS " + omniosRelease + ") QEMU guest image",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:   filepath.Join(cfg.CacheRoot, "illumos-image", omniosImage),
					URL:    omniosURL,
					SHA256: omniosSHA256,
				}
			},
			DefaultDisk:    "20G",
			DefaultRAM:     "2048",
			DefaultCPUs:    "2",
			User:           "illumos",
			Password:       "admin",
			BuildLogin:     "root",
			MetaData:       "instance-id: illumos-ci-build\nlocal-hostname: illumos-ci\n",
			CrossGOOS:      "illumos",
			CacherGuestTmp: "/tmp/cigocacher",
			PoweroffCmd:    "poweroff",
			UserData: func(key string) string {
				return `#cloud-config
ssh_pwauth: true
users:
  - name: illumos
    plain_text_passwd: admin
    lock_passwd: false
disable_root: false
ssh_authorized_keys:
  - ` + key + `
`
			},
			SetupCmds: []string{
				"mkdir -p /usr/local/bin",
				"mv /tmp/cigocacher /usr/local/bin/cigocacher",
				"chmod 0755 /usr/local/bin/cigocacher",
				"cloud-init status --wait",
				"pkg install developer/versioning/git ooce/developer/go-127; rc=$?; [ $rc = 0 ] || [ $rc = 4 ]",
				"echo 'illumos ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/illumos",
				`echo 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"' >> /etc/profile`,
				"svcadm disable svc:/system/cloud-init:initlocal svc:/system/cloud-init:init svc:/system/cloud-init:modules svc:/system/cloud-init:final",
				"svccfg -s system/boot-archive setprop config/format = astring: ufs && svcadm refresh system/boot-archive",
				`sed -i '/^platform\/i86pc\/ucode/d' /boot/solaris/filelist.ramdisk`,
				"bootadm update-archive",
				`printf 'autoboot_delay="0"\nbeastie_disable="YES"\n' >> /boot/loader.conf.local`,
				"echo 'UseDNS no' >> /etc/ssh/sshd_config",
				"sed -i 's/^PermitRootLogin .*/PermitRootLogin no/' /etc/ssh/sshd_config",
				"rm -f /root/.ssh/authorized_keys",
			},
		},
	}
}
