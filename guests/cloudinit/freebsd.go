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
	freebsdVersion = "15.2-RELEASE"
	freebsdImage   = "FreeBSD-" + freebsdVersion + "-amd64-BASIC-CLOUDINIT-ufs.qcow2"
	freebsdURL     = "https://download.freebsd.org/releases/VM-IMAGES/" + freebsdVersion + "/amd64/Latest/" + freebsdImage + ".xz"
	freebsdSHA256  = "e07479cac65f61f44623b3251aeae53223887e0fc2347d84ed190f01e9d1425b"
)

const freebsdUserData = `#cloud-config
ssh_pwauth: true
packages:
  - bash
  - git-lite
  - sudo
chpasswd:
  list:
    - freebsd:admin
`

const freebsdRCConfAdditions = `
# Seed rc.subr's kern.features cache so each rc.d script does not run sysctl(8).
_rc_cache_kern_features_inet=0
_rc_cache_kern_features_inet6=0

# Static network config from ciguestlet's kernel command line, if present.
_ci_ip=$(/bin/kenv -q ci.ip)
if [ -n "$_ci_ip" ]; then
	ifconfig_vtnet0="inet $_ci_ip"
	defaultrouter="$(/bin/kenv -q ci.gw)"
	ipv6_network_interfaces="none"
fi
`

// FreeBSD returns the builder for the FreeBSD QEMU CI guest image.
func FreeBSD() ostopia.Builder {
	return &qemubuild.CloudInitBuilder{
		Cfg: qemubuild.CloudInitSpec{
			Spec:    image.Spec{OS: "freebsd", Version: "15.2", Arch: "amd64"},
			Aliases: []string{"freebsd", "freebsd-15.2"},
			Desc:    "FreeBSD " + freebsdVersion + " QEMU guest image",
			Download: func(cfg ostopia.Config) ostopia.DownloadSpec {
				return ostopia.DownloadSpec{
					Dest:         filepath.Join(cfg.CacheRoot, "freebsd-iso", freebsdImage),
					URL:          freebsdURL,
					SHA256:       freebsdSHA256,
					S3MirrorName: freebsdImage + ".xz",
					Decompress:   ostopia.CompressXZ,
				}
			},
			DefaultDisk:    "20G",
			DefaultRAM:     "2048",
			DefaultCPUs:    "2",
			User:           "freebsd",
			Password:       "admin",
			BuildPasswords: []string{"freebsd", "admin"},
			MetaData:       "instance-id: freebsd-ci-build\nlocal-hostname: freebsd-ci\n",
			UserData:       func(string) string { return freebsdUserData },
			CrossGOOS:      "freebsd",
			CacherGuestTmp: "/home/freebsd/cigocacher",
			ExtraGuestFiles: map[string][]byte{
				"/home/freebsd/rc.conf.ci": []byte(freebsdRCConfAdditions),
			},
			ExtractKernelFrom: "/boot/kernel/kernel",
			PoweroffCmd:       "su -l root -c 'shutdown -p now'",
			SetupCmds: []string{
				"su -l root -c 'pkg install -y sudo bash git-lite'",
				`su -l root -c 'echo "freebsd ALL=(ALL) NOPASSWD: ALL" > /usr/local/etc/sudoers.d/freebsd'`,
				`su -l root -c 'echo UseDNS no >> /etc/ssh/sshd_config'`,
				"su -l root -c 'install -m 0755 -o root -g wheel /home/freebsd/cigocacher /usr/local/bin/cigocacher'",
				"su -l root -c 'rm -f /home/freebsd/cigocacher'",
				`su -l root -c 'echo "export GOCACHEPROG=\"/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364\"" >> /etc/profile'`,
				`su -l root -c 'sed -i "" /fortune/d /home/freebsd/.profile /home/freebsd/.login /usr/share/skel/dot.profile /usr/share/skel/dot.login'`,
				"su -l root -c 'sysrc devd_enable=NO'",
				"su -l root -c 'sysrc ifconfig_DEFAULT=SYNCDHCP'",
				"su -l root -c 'sysrc dumpdev=NO background_fsck=NO update_motd=NO gptboot_enable=NO devmatch_enable=NO'",
				"su -l root -c 'sysrc growfs_enable=NO nuageinit_enable=NO firstboot_freebsd_update_enable=NO'",
				"su -l root -c 'sysrc entropy_boot_file=NO entropy_file=NO entropy_dir=NO'",
				"su -l root -c 'rm -rf /var/cache/nuageinit /media/nuageinit'",
				"su -l root -c 'cat /home/freebsd/rc.conf.ci >> /etc/rc.conf && rm /home/freebsd/rc.conf.ci'",
				"su -l root -c 'echo nameserver 169.254.169.253 > /etc/resolv.conf'",
			},
		},
	}
}
