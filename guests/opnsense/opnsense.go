// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package opnsense builds an OPNsense 26.7 (amd64) dual BIOS+UEFI GPT QCOW2
// image from the official OPNsense serial install image.
//
// The builder boots the official serial live image in QEMU under OVMF UEFI,
// partitions a blank target virtio-blk disk with GPT (FAT32 EFI System
// Partition + freebsd-boot + freebsd-ufs rootfs), copies the live OPNsense
// filesystem onto it, configures LAN (vtnet0) for DHCP, enables OpenSSH with
// root/admin password login, installs cigocacher, and verifies cold UEFI boot
// to SSH without the installer media.
package opnsense

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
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
	opnsenseVersion = "26.7"
	imgName         = "OPNsense-" + opnsenseVersion + "-serial-amd64.img"
	imgBZ2Name      = imgName + ".bz2"
	imgURL          = "https://pkg.opnsense.org/releases/" + opnsenseVersion + "/" + imgBZ2Name
	imgBZ2SHA256    = "259b441646f1b0d77075a7281e368fe7f4c980360498ed6bc23740bd83c67e32"

	guestUser     = "root"
	guestPassword = "admin"
)

var spec = image.Spec{OS: "freebsd", Distro: "opnsense", Version: opnsenseVersion, Arch: "amd64"}

type builder struct{}

// New returns the builder for the OPNsense 26.7 amd64 CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"opnsense", "opnsense-" + opnsenseVersion} }
func (builder) Desc() string {
	return "OPNsense " + opnsenseVersion + " (FreeBSD firewall/router, pf + WebGUI)"
}

func (builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	baseImg := filepath.Join(cfg.CacheRoot, "opnsense-image", opnsenseVersion, imgName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"xorriso"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:       baseImg,
				URL:        imgURL,
				SHA256:     imgBZ2SHA256,
				Decompress: ostopia.CompressBzip2,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, baseImg, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, outQCOW2 string) error {
	ovmf := qemu.FindAMD64Firmware()
	if ovmf == "" {
		return fmt.Errorf("OVMF firmware not found (install ovmf)")
	}

	tmpDir, err := os.MkdirTemp("", "opnsense-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "16G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	// Cross-compile cigocacher (freebsd/amd64) and stage it alongside the
	// provisioning script on a small ISO attached to the installer VM.
	stageDir := filepath.Join(tmpDir, "stage")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return err
	}
	tc.Logf("cross-compiling cigocacher (freebsd/amd64)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", filepath.Join(stageDir, "cigocacher"), "freebsd", "amd64", ""); err != nil {
		return fmt.Errorf("building cigocacher: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "install.sh"), []byte(installScript()), 0o755); err != nil {
		return err
	}
	stageISO := filepath.Join(tmpDir, "stage.iso")
	if err := tc.Command(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-o", stageISO, "-J", "-r", stageDir); err != nil {
		return fmt.Errorf("creating stage ISO: %w", err)
	}

	workDisk := filepath.Join(tmpDir, "work.qcow2")
	tc.Logf("creating %s target disk...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "qcow2", workDisk, diskSize); err != nil {
		return err
	}

	// Boot #1: boot the official OPNsense serial live image under UEFI, log in
	// over serial, and run /tmp/stage/install.sh to populate vtbd1.
	bin, machine, cpu := qemu.BootDefaultsForArch("amd64")
	serialSock := filepath.Join(tmpDir, "serial.sock")
	s1Args := []string{
		"-name", "opnsense-install",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-drive", fmt.Sprintf("file=%s,format=raw,if=virtio,snapshot=on", baseImg),
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio,cache=writeback", workDisk),
		"-drive", fmt.Sprintf("file=%s,media=cdrom,readonly=on,if=ide,index=2", stageISO),
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", "user,id=net0",
		"-serial", fmt.Sprintf("unix:%s,server,nowait", serialSock),
		"-display", "none",
	}
	tc.Logf("booting OPNsense %s live serial image to install onto GPT/UEFI disk...", opnsenseVersion)
	vm, err := qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), s1Args, "", tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting installer VM: %w", err)
	}

	if err := driveSerialInstall(ctx, serialSock, tc.Logf); err != nil {
		vm.Kill()
		<-vm.Done
		return fmt.Errorf("serial install: %w", err)
	}
	if err := vm.Wait(2 * time.Minute); err != nil {
		tc.Logf("installer VM did not exit cleanly (%v); killing...", err)
		vm.Kill()
		_ = vm.Wait(10 * time.Second)
	}

	// Boot #2: boot the installed disk alone under UEFI and verify SSH, pf,
	// OPNsense version, and cigocacher.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	verifyLog := filepath.Join(tmpDir, "verify-serial.log")
	s2Args := []string{
		"-name", "opnsense-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmf),
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio,cache=writeback", workDisk),
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-serial", "file:" + verifyLog,
		"-display", "none",
	}
	tc.Logf("booting installed OPNsense %s under UEFI to verify SSH (port %d)...", opnsenseVersion, sshPort)
	start := time.Now()
	vm, err = qemubuild.StartRawVM(ctx, qemu.ResolveBin(bin), s2Args, verifyLog, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting verify VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		<-vm.Done
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, cmd := range []string{
		"uname -a",
		"opnsense-version",
		"pfctl -si | head -n 5",
		"df -h /",
		"ls -lh /usr/local/bin/cigocacher",
	} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	tc.Logf("shutting down OPNsense verify VM...")
	_ = qemubuild.SSHRun(sc, "shutdown -p now", tc.Logf)
	sc.Close()
	if err := vm.Wait(2 * time.Minute); err != nil {
		tc.Logf("verify QEMU did not exit cleanly (%v); killing...", err)
		vm.Kill()
		_ = vm.Wait(10 * time.Second)
	}

	tc.Logf("compacting qcow2 -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "qcow2", "-O", "qcow2", "-o", "cluster_size=65536,compression_type=zstd", workDisk, outQCOW2); err != nil {
		return fmt.Errorf("compacting qcow2: %w", err)
	}
	if fi, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func driveSerialInstall(ctx context.Context, sockPath string, logf func(string, ...any)) error {
	var conn net.Conn
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		conn, err = net.Dial("unix", sockPath)
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if conn == nil {
		return fmt.Errorf("timed out connecting to serial socket %s", sockPath)
	}
	defer conn.Close()

	var buf bytes.Buffer
	waitFor := func(substr string, timeout time.Duration) error {
		end := time.Now().Add(timeout)
		tmp := make([]byte, 4096)
		for time.Now().Before(end) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			n, err := conn.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
				if bytes.Contains(buf.Bytes(), []byte(substr)) {
					buf.Reset()
					return nil
				}
			}
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				if err == io.EOF {
					return fmt.Errorf("serial EOF waiting for %q (tail: %q)", substr, tailStr(buf.Bytes(), 400))
				}
				return err
			}
		}
		return fmt.Errorf("timeout waiting for %q (tail: %q)", substr, tailStr(buf.Bytes(), 400))
	}

	sendLine := func(line string) error {
		_, err := conn.Write([]byte(line + "\n"))
		return err
	}

	logf("waiting for OPNsense live serial login prompt...")
	if err := waitFor("login:", 3*time.Minute); err != nil {
		return err
	}
	if err := sendLine("root"); err != nil {
		return err
	}
	if err := waitFor("Password:", 30*time.Second); err != nil {
		return err
	}
	if err := sendLine("opnsense"); err != nil {
		return err
	}
	if err := waitFor("Enter an option:", 30*time.Second); err != nil {
		return err
	}
	if err := sendLine("8"); err != nil {
		return err
	}
	if err := waitFor("# ", 30*time.Second); err != nil {
		return err
	}

	logf("mounting stage ISO and running install.sh on target disk vtbd1...")
	cmd := "mkdir -p /tmp/stage && mount_cd9660 /dev/cd0 /tmp/stage && sh /tmp/stage/install.sh && echo OSTOPIA_INSTALL_'OK' && halt -p || echo OSTOPIA_INSTALL_'FAIL'"
	if err := sendLine(cmd); err != nil {
		return err
	}

	end := time.Now().Add(10 * time.Minute)
	tmp := make([]byte, 4096)
	for time.Now().Before(end) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, err := conn.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			for {
				data := buf.Bytes()
				idx := bytes.IndexByte(data, '\n')
				if idx < 0 {
					break
				}
				line := strings.TrimSpace(string(data[:idx]))
				buf.Next(idx + 1)
				if line != "" {
					logf("  [guest] %s", line)
				}
				if strings.Contains(line, "OSTOPIA_INSTALL_FAIL") {
					return fmt.Errorf("install.sh failed")
				}
				if strings.Contains(line, "OSTOPIA_INSTALL_OK") {
					logf("install.sh succeeded; waiting for installer VM to power off...")
					return nil
				}
			}
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return err
		}
	}
	return fmt.Errorf("install.sh timed out (tail: %q)", tailStr(buf.Bytes(), 400))
}

func tailStr(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

func installScript() string {
	return `#!/bin/sh
set -eu

DISK=vtbd1
echo "==> Partitioning /dev/${DISK} as dual BIOS+UEFI GPT..."
gpart destroy -F "${DISK}" 2>/dev/null || true
gpart create -s gpt "${DISK}"
gpart add -t efi -s 260M -l efiboot "${DISK}"
gpart add -t freebsd-boot -s 512K -l gptboot "${DISK}"
gpart add -t freebsd-ufs -l rootfs "${DISK}"
gpart bootcode -b /boot/pmbr -p /boot/gptboot -i 2 "${DISK}"

newfs_msdos -F 32 -c 4 "/dev/${DISK}p1" >/dev/null
newfs -U "/dev/${DISK}p3" >/dev/null

mkdir -p /mnt
mount "/dev/${DISK}p3" /mnt
mkdir -p /mnt/boot/efi /mnt/dev /mnt/proc /mnt/tmp /mnt/mnt
chmod 1777 /mnt/tmp

echo "==> Copying live OPNsense filesystem to /mnt..."
tar \
  --exclude=./dev \
  --exclude=./proc \
  --exclude=./tmp \
  --exclude=./mnt \
  --exclude=./var/run \
  --exclude=./var/tmp \
  --exclude=./var/db/syslog-ng.ctl \
  -cf - -C / . | tar -xpf - -C /mnt

mkdir -p /mnt/dev /mnt/proc /mnt/tmp /mnt/mnt /mnt/var/run /mnt/var/tmp
chmod 1777 /mnt/tmp /mnt/var/tmp

echo "==> Installing UEFI bootloader (BOOTX64.EFI)..."
mount -t msdosfs "/dev/${DISK}p1" /mnt/boot/efi
mkdir -p /mnt/boot/efi/EFI/BOOT /mnt/boot/efi/EFI/freebsd
cp /boot/loader.efi /mnt/boot/efi/EFI/BOOT/BOOTX64.EFI
cp /boot/loader.efi /mnt/boot/efi/EFI/freebsd/loader.efi

echo "==> Writing /mnt/etc/fstab and /mnt/boot/loader.conf.local..."
cat > /mnt/etc/fstab << 'EOF'
# Device                Mountpoint      FStype  Options         Dump    Pass#
/dev/gpt/rootfs         /               ufs     rw,noatime      1       1
/dev/gpt/efiboot        /boot/efi       msdosfs rw              2       2
EOF

cat > /mnt/boot/loader.conf.local << 'EOF'
autoboot_delay="0"
console="comconsole,efi"
comconsole_speed="115200"
hw.vtnet.lro_disable="1"
hint.atkbdc.0.disabled="1"
hint.atkbd.0.disabled="1"
hint.psm.0.disabled="1"
hint.fdc.0.disabled="1"
EOF

echo "==> Installing cigocacher..."
install -d /mnt/usr/local/bin
install -m 0755 /tmp/stage/cigocacher /mnt/usr/local/bin/cigocacher
cat >> /mnt/etc/profile << 'EOF'
export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"
EOF

echo "==> Configuring OPNsense /mnt/conf/config.xml (DHCP on vtnet0, SSH root/admin)..."
php << 'PHPEOF'
<?php
$path = "/mnt/conf/config.xml";
$xml = simplexml_load_file($path);
if ($xml === false) { exit(1); }

unset($xml->trigger_initial_wizard);
$xml->system->hostname = "opnsense-ci";
if (!isset($xml->system->ssh)) {
    $xml->system->addChild("ssh");
}
$xml->system->ssh->enabled = "enabled";
$xml->system->ssh->permitrootlogin = "1";
$xml->system->ssh->passwordauth = "1";

foreach ($xml->system->user as $u) {
    if ((string)$u->name === "root") {
        $u->password = password_hash("admin", PASSWORD_BCRYPT);
        $u->shell = "/bin/sh";
    }
}

if (isset($xml->interfaces->lan)) {
    $xml->interfaces->lan->if = "vtnet0";
    $xml->interfaces->lan->ipaddr = "dhcp";
    unset($xml->interfaces->lan->subnet);
    unset($xml->interfaces->lan->ipaddrv6);
    unset($xml->interfaces->lan->subnetv6);
    unset($xml->interfaces->lan->{'track6-interface'});
    unset($xml->interfaces->lan->{'track6-prefix-id'});
}
unset($xml->dhcpd);
if (isset($xml->dnsmasq)) {
    unset($xml->dnsmasq->enable);
}

$dom = dom_import_simplexml($xml)->ownerDocument;
$dom->formatOutput = true;
file_put_contents($path, $dom->saveXML());
PHPEOF

echo 'admin' | chroot /mnt pw usermod root -h 0 -s /bin/sh
chroot /mnt pw userdel installer 2>/dev/null || true
rm -f /mnt/usr/local/etc/rc.installer /mnt/etc/rc.initial.installer 2>/dev/null || true

sync
umount /mnt/boot/efi
umount /mnt
echo "==> OPNsense disk installation complete."
`
}
