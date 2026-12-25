// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package cloudinit

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

const (
	s390xUbuntuRelease = "26.04"
	s390xUbuntuBuild   = "20261129"
	s390xUbuntuURL     = "https://cloud-images.ubuntu.com/releases/" + s390xUbuntuRelease + "/release-" + s390xUbuntuBuild
	s390xImageName     = "ubuntu-" + s390xUbuntuRelease + "-server-cloudimg-s390x.img"
	s390xImageSHA256   = "d0c9a974a8d53563ffa988b2ee6f0e6c4efe8a7a99b549c68f625dd8c2fade94"
	s390xKernelName    = "ubuntu-" + s390xUbuntuRelease + "-server-cloudimg-s390x-vmlinuz-generic"
	s390xKernelSHA256  = "cd951671d8459bfbef38ebf2413432af67613edfcd4d1c88be92d6e9dad6abb5"

	s390xKernelCmdline = "root=/dev/vda1 rw rootwait console=ttysclp0"
)

var s390xMaskedUnits = []string{
	"apparmor.service", "apport.service", "apport-autoreport.path", "apport-autoreport.timer",
	"apport-forward.socket", "apt-daily-upgrade.timer", "apt-daily.timer", "blk-availability.service",
	"chrony.service", "cloud-init-hotplugd.socket", "console-setup.service", "cpacfstatsd.service",
	"cpi.service", "cron.service", "dm-event.socket", "dmesg.service", "dpkg-db-backup.timer",
	"dumpconf.service", "e2scrub_all.timer", "e2scrub_reap.service", "finalrd.service", "fstrim.timer",
	"fwupd-refresh.timer", "getty@tty1.service", "hsavmcore.service", "iscsid.socket",
	"kdump-tools.service", "keyboard-setup.service", "logrotate.timer", "lvm2-lvmpolld.socket",
	"lvm2-monitor.service", "lxd-installer.socket", "man-db.timer", "mdcheck_continue.timer",
	"mdcheck_start.timer", "mdmonitor-oneshot.timer", "mdmonitor.service", "ModemManager.service",
	"motd-news.timer", "multipathd.service", "multipathd.socket", "netplan-configure.service",
	"networkd-dispatcher.service", "open-iscsi.service", "opticsmon.service",
	"polkit-agent-helper.socket", "rsyslog.service", "setvtrgb.service", "sysstat-collect.timer",
	"sysstat-rotate.timer", "sysstat-summary.timer", "sysstat.service",
	"systemd-networkd-wait-online.service", "systemd-pstore.service", "ua-reboot-cmds.service",
	"ua-timer.timer", "ubuntu-advantage.service", "udisks2.service", "ufw.service",
	"unattended-upgrades.service", "update-notifier-download.timer", "update-notifier-motd.timer",
	"uuidd.socket", "xfs_scrub_all.timer",
}

const s390xNetworkdConfig = `[Match]
Type=ether

[Network]
DHCP=yes
`

var s390xSpec = image.Spec{OS: "linux", Distro: "ubuntu", Version: "26.04", Arch: "s390x"}

type linuxS390xBuilder struct{}

// LinuxS390x returns the builder for the emulated s390x big-endian Ubuntu CI guest image.
func LinuxS390x() ostopia.Builder { return linuxS390xBuilder{} }

func (linuxS390xBuilder) Spec() image.Spec  { return s390xSpec }
func (linuxS390xBuilder) Aliases() []string { return []string{"linux-s390x", "ubuntu-s390x"} }
func (linuxS390xBuilder) Desc() string {
	return "s390x (big-endian) Ubuntu " + s390xUbuntuRelease + " QEMU TCG guest image"
}

func (linuxS390xBuilder) Register(b *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "linux-s390x-image", s390xUbuntuBuild)
	baseImg := filepath.Join(cacheDir, s390xImageName)
	baseKernel := filepath.Join(cacheDir, s390xKernelName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec: s390xSpec,
		Downloads: []ostopia.DownloadSpec{
			{Dest: baseImg, URL: s390xUbuntuURL + "/" + s390xImageName, SHA256: s390xImageSHA256},
			{Dest: baseKernel, URL: s390xUbuntuURL + "/unpacked/" + s390xKernelName, SHA256: s390xKernelSHA256},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       s390xSpec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: "kernel",
		},
		UploadFiles: []string{"disk.qcow2", "kernel"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildS390x(ctx, tc, cfg, baseImg, baseKernel, vd)
		},
	})
	return nil
}

func buildS390x(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, baseKernel string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "linux-s390x-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "4096")
	cpus := cfg.ExtraOr("cpus", "4")

	work := filepath.Join(tmpDir, "disk.qcow2")
	if err := qemubuild.CopyFile(baseImg, work); err != nil {
		return err
	}
	if err := qemubuild.ResizeQCOW2(ctx, tc, work, diskSize); err != nil {
		return err
	}

	// Serve NoCloud seed over HTTP because a second disk shifts the root device name on s390x.
	seedURL, closeSeed, err := serveS390xSeed()
	if err != nil {
		return err
	}
	defer closeSeed()

	startS390x := func(cmdline, serialLog string) (*qemubuild.VM, int, error) {
		port, err := qemubuild.FreeTCPPort()
		if err != nil {
			return nil, 0, err
		}
		args := []string{
			"-name", "linux-s390x-build",
			"-machine", qemu.S390xMachine,
			"-cpu", qemu.S390xCPU,
			"-smp", cpus,
			"-m", ramMB,
			"-nodefaults",
			"-kernel", baseKernel,
			"-append", cmdline,
			"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", work),
			"-device", "virtio-blk-ccw,drive=hd0",
			"-device", "virtio-net-ccw,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
			"-device", "sclpconsole,chardev=con0",
			"-chardev", "file,id=con0,path=" + serialLog,
			"-display", "none",
		}
		vm, err := qemubuild.StartRawVM(ctx, qemu.S390xBinary, args, serialLog, tc.Output(), tc.Logf)
		return vm, port, err
	}

	tc.Logf("booting s390x for initial configuration under TCG...")
	vm, port, err := startS390x(s390xKernelCmdline+" ds=nocloud;s="+seedURL, filepath.Join(tmpDir, "serial.log"))
	if err != nil {
		return err
	}
	sc, err := qemubuild.WaitForSSH(ctx, port, "ubuntu", []ssh.AuthMethod{ssh.Password("admin")}, 30*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}

	setupCmds := []string{
		"cloud-init status --wait >/dev/null; cloud-init status",
		"sudo touch /etc/cloud/cloud-init.disabled",
		"sudo apt-get purge -y -q snapd >/dev/null",
		"cd /etc/systemd/system && for u in " + strings.Join(s390xMaskedUnits, " ") + "; do sudo ln -sf /dev/null $u; done",
		"printf '" + s390xNetworkdConfig + "' | sudo tee /etc/systemd/network/10-ci.network >/dev/null",
		"sudo chmod -x /etc/update-motd.d/*",
		"echo 'UseDNS no' | sudo tee /etc/ssh/sshd_config.d/10-ci.conf >/dev/null",
		"sudo apt-get clean",
	}
	for _, c := range setupCmds {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("setup %q: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(10 * time.Minute); err != nil {
		tc.Logf("s390x QEMU exited with: %v", err)
	}

	tc.Logf("booting s390x to verify...")
	vm, port, err = startS390x(s390xKernelCmdline, filepath.Join(tmpDir, "verify-serial.log"))
	if err != nil {
		return err
	}
	sc, err = qemubuild.WaitForSSH(ctx, port, "ubuntu", []ssh.AuthMethod{ssh.Password("admin")}, 15*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}
	for _, c := range []string{
		"uname -m | grep -x s390x",
		`python3 -c 'import sys; assert sys.byteorder == "big", sys.byteorder'`,
	} {
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify %q: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(10 * time.Minute); err != nil {
		tc.Logf("s390x verify QEMU exited with: %v", err)
	}

	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	if err := qemubuild.CompactQCOW2(ctx, tc, work, outDisk); err != nil {
		return err
	}
	return qemubuild.CopyFile(baseKernel, filepath.Join(vd.Dir, "kernel"))
}

func serveS390xSeed() (string, func(), error) {
	files := map[string]string{
		"meta-data":   "instance-id: linux-s390x-ci-build\nlocal-hostname: s390x\n",
		"user-data":   "#cloud-config\npassword: admin\nchpasswd: {expire: false}\nssh_pwauth: true\n",
		"vendor-data": "",
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	})}
	go func() { _ = srv.Serve(ln) }()
	port := ln.Addr().(*net.TCPAddr).Port
	return fmt.Sprintf("http://10.0.2.2:%d/", port), func() { _ = srv.Close() }, nil
}
