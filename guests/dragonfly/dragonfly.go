// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package dragonfly builds a DragonFly BSD (x86_64) QCOW2 image by booting the
// official live USB image over serial, installing onto a fresh virtio disk
// with GPT + dual BIOS/UEFI boot + UFS /boot + HAMMER2 root via cpdup,
// configuring DHCP, OpenSSH, sudo, dports dev packages, and cigocacher, and
// verifying headless SSH boot.
package dragonfly

import (
	"archive/tar"
	"compress/gzip"
	"context"
	_ "embed"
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

// virtioModernPatch backports modern VirtIO 1.0 PCI + MSI-X support and an
// AcpiGbl_FACS NULL guard for DragonFly BSD 6.4.2 (needed for thv-kvm and AWS
// Nitro Sandboxes).
//
// Upstream PR https://github.com/DragonFlyBSD/DragonFlyBSD/pull/110 ports
// FreeBSD's modern VirtIO PCI/MMIO stack and bulk MSI-X allocation, covering
// all of our Nitro and VirtIO 1.0 requirements (0x1040..0x107f IDs with
// subvendor 0x1d0f, shared per-BAR capability/MSI-X resources, nvectors+1
// MSI-X allocation, 12-byte vtnet header without MRG_RXBUF, DRIVER_OK before
// notify, read-only MAC config, and virtio_random in X86_64_GENERIC).
// Upstream PR https://github.com/DragonFlyBSD/DragonFlyBSD/pull/111 ("acpi:
// Guard against NULL AcpiGbl_FACS in acpi_attach()") has been merged to both
// master and the 6.6 branch. Once we bump to a DragonFly release that includes
// both PR #110 and PR #111, we should be able to drop all carried kernel
// patches in guests/dragonfly/.
//
//go:embed virtio-modern.patch
var virtioModernPatch string

const (
	dflyVersion = "6.4.2"
	imgName     = "dfly-x86_64-" + dflyVersion + "_REL.img"
	imgURL      = "https://mirror-master.dragonflybsd.org/iso-images/" + imgName + ".bz2"
	imgSHA256   = "f1c1fb4c2aff3537b4fd03dc47cc2173966cbabf7c37ec4af0f9ab7f3b9a91eb"
	srcName     = "v" + dflyVersion + ".tar.gz"
	srcURL      = "https://github.com/DragonFlyBSD/DragonFlyBSD/archive/refs/tags/" + srcName
	srcSHA256   = "26c450b87a38f2611191896051340b77245bf356d29b1cd67a02d423cc178d41"

	user     = "dragonfly"
	password = "admin"
)

type builder struct{}

// New returns the builder for the DragonFly BSD amd64 guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec {
	return image.Spec{OS: "dragonfly", Version: dflyVersion, Arch: "amd64"}
}

func (builder) Aliases() []string {
	return []string{"dragonfly", "dragonfly-" + dflyVersion, "dragonflybsd"}
}

func (builder) Desc() string {
	return "DragonFly BSD " + dflyVersion
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	cacheDir := filepath.Join(cfg.CacheRoot, "dragonfly-img", dflyVersion)
	baseImg := filepath.Join(cacheDir, imgName)
	srcTar := filepath.Join(cacheDir, srcName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec: spec,
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:       baseImg,
				URL:        imgURL,
				SHA256:     imgSHA256,
				Decompress: ostopia.CompressBzip2,
			},
			{
				Dest:   srcTar,
				URL:    srcURL,
				SHA256: srcSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, baseImg, srcTar, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, srcTar string, vd *ostopia.VersionDir) error {
	tmpDir, err := os.MkdirTemp("", "dragonfly-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "4")

	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (dragonfly/amd64)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "dragonfly", "amd64", ""); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	// Filter the DragonFly v6.4.2 archive down to just the subtrees required by
	// make nativekernel (Makefile, Makefile.inc1, share, include, sys).
	kernelSrcTar := filepath.Join(tmpDir, "kernel-src.tar.gz")
	tc.Logf("preparing trimmed DragonFly %s kernel source archive...", dflyVersion)
	if err := extractKernelSrcTarball(srcTar, kernelSrcTar); err != nil {
		return fmt.Errorf("preparing kernel source archive: %w", err)
	}
	patchFile := filepath.Join(tmpDir, "virtio-modern.patch")
	if err := os.WriteFile(patchFile, []byte(virtioModernPatch), 0o644); err != nil {
		return err
	}

	work := filepath.Join(tmpDir, "disk.qcow2")
	tc.Logf("creating %s target disk image...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "create", "-q", "-f", "qcow2", work, diskSize); err != nil {
		return fmt.Errorf("creating target disk: %w", err)
	}

	if err := install(ctx, tc, tmpDir, baseImg, work, cacherOut, kernelSrcTar, patchFile, ramMB, cpus); err != nil {
		return err
	}
	if err := verify(ctx, tc, tmpDir, work, ramMB, cpus); err != nil {
		return err
	}

	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	tc.Logf("compacting zstd qcow2 -> %s", outDisk)
	if err := qemubuild.CompactQCOW2(ctx, tc, work, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	return nil
}

func install(ctx context.Context, tc *buildy.TargetContext, tmpDir, baseImg, work, cacherOut, kernelSrcTar, patchFile, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	signer, authorizedKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	qmpSock := filepath.Join(tmpDir, "qmp.sock")
	serSock := filepath.Join(tmpDir, "serial.sock")
	ln, err := net.Listen("unix", serSock)
	if err != nil {
		return err
	}
	defer ln.Close()

	// Boot the live image as vbd0 (snapshot=on so the cached file is never
	// modified) and attach the fresh 20G target disk as vbd1.
	extra := []string{
		"-drive", fmt.Sprintf("file=%s,format=raw,if=none,id=live0,snapshot=on", baseImg),
		"-device", "virtio-blk-pci,drive=live0",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd1,cache=writeback", work),
		"-device", "virtio-blk-pci,drive=hd1",
		"-device", "VGA",
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-serial", "unix:" + serSock,
	}

	tc.Logf("booting DragonFly BSD %s live image (SSH port %d)...", dflyVersion, sshPort)
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "dragonfly-install",
		Arch:      "amd64",
		RAMMB:     ramMB,
		CPUs:      cpus,
		SSHPort:   sshPort,
		ExtraArgs: extra,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	defer vm.Kill()

	conn, err := ln.Accept()
	if err != nil {
		return fmt.Errorf("accepting serial connection: %w", err)
	}
	defer conn.Close()

	sc := qemubuild.NewSerialConsole(conn, func(format string, args ...any) {
		tc.Logf("  [live] "+format, args...)
	})

	qmp, err := qemubuild.DialQMP(qmpSock, vm.Done)
	if err != nil {
		return fmt.Errorf("connecting QMP: %w", err)
	}
	defer qmp.Close()

	// Escape to the BTX loader prompt over VGA and redirect console to COM1
	// so the entire boot and login happen deterministically over serial.
	time.Sleep(3500 * time.Millisecond)
	if err := sendKey(qmp, "9"); err != nil {
		return err
	}
	time.Sleep(800 * time.Millisecond)
	if err := sendText(qmp, "set console=\"comconsole\"\n"); err != nil {
		return err
	}

	if _, err := sc.Expect("OK", 20*time.Second); err != nil {
		return fmt.Errorf("waiting for loader OK prompt on serial: %w", err)
	}
	if err := sc.SendLine("set boot_serial=YES"); err != nil {
		return err
	}
	if err := sc.SendLine("boot -h"); err != nil {
		return err
	}

	if _, err := sc.Expect("login:", 2*time.Minute); err != nil {
		return fmt.Errorf("waiting for live login prompt: %w", err)
	}
	if err := sc.SendLine("root"); err != nil {
		return err
	}
	if _, err := sc.Expect("# ", 30*time.Second); err != nil {
		return fmt.Errorf("waiting for live root shell: %w", err)
	}

	// Switch from root's default csh to /bin/sh, acquire DHCP, and start a
	// temporary sshd with our ephemeral build key. Pace writes so DragonFly's
	// 16-byte sio0 UART FIFO never overflows.
	if err := sendSlowLine(conn, "/bin/sh"); err != nil {
		return err
	}
	if _, err := sc.Expect("# ", 15*time.Second); err != nil {
		return fmt.Errorf("waiting for /bin/sh prompt: %w", err)
	}
	liveCmds := []string{
		"dhclient vtnet0",
		"mkdir -p /root/.ssh && chmod 700 /root/.ssh",
		fmt.Sprintf("printf '%%s\\n' %q > /root/.ssh/authorized_keys", authorizedKey),
		"chmod 600 /root/.ssh/authorized_keys",
		"printf '\\nPermitRootLogin prohibit-password\\nUseDNS no\\n' >> /etc/ssh/sshd_config",
		"ssh-keygen -A && /usr/sbin/sshd && echo LIVE_SSH_OK",
	}
	for _, c := range liveCmds {
		if err := sendSlowLine(conn, c); err != nil {
			return err
		}
		if _, err := sc.Expect("# ", 60*time.Second); err != nil {
			return fmt.Errorf("running %q on live serial: %w", c, err)
		}
	}

	sshCli, err := qemubuild.WaitForSSH(ctx, sshPort, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 2*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("connecting live SSH: %w", err)
	}
	defer sshCli.Close()

	if err := qemubuild.SSHCopy(sshCli, cacherOut, "/tmp/cigocacher"); err != nil {
		return fmt.Errorf("copying cigocacher: %w", err)
	}
	if err := qemubuild.SSHCopy(sshCli, kernelSrcTar, "/tmp/kernel-src.tar.gz"); err != nil {
		return fmt.Errorf("copying kernel-src.tar.gz: %w", err)
	}
	if err := qemubuild.SSHCopy(sshCli, patchFile, "/tmp/virtio-modern.patch"); err != nil {
		return fmt.Errorf("copying virtio-modern.patch: %w", err)
	}

	tc.Logf("installing DragonFly BSD %s and building VirtIO 1.0 kernel onto /dev/vbd1...", dflyVersion)
	if err := qemubuild.SSHRunStdin(sshCli, "/bin/sh -eu", installScript(), tc.Logf); err != nil {
		return fmt.Errorf("install script failed: %w", err)
	}

	tc.Logf("shutting down live installer VM...")
	_ = qemubuild.SSHRun(sshCli, "halt -p", tc.Logf)
	sshCli.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("installer QEMU exited with: %v", err)
	}
	return nil
}

func installScript() string {
	return fmt.Sprintf(`set -eu

# Partition /dev/vbd1 with MBR: slice 1 = 128M FAT32 EFI (0xef) for UEFI
# (thv-kvm / thv-nitro), slice 2 = remaining DragonFly BSD slice (0xa5,
# active) with 64-bit disklabel (a: 1G UFS /boot, d: HAMMER2 /).
dd if=/dev/zero of=/dev/vbd1 bs=1m count=4
fdisk -I -B /dev/vbd1 || true
cat <<'FEOF' > /tmp/fdisk.cfg
g c2610 h255 s63
p 1 0xef 2048 262144
p 2 0xa5 264192 41678848
a 2
FEOF
fdisk -f /tmp/fdisk.cfg -B -i /dev/vbd1

# Populate EFI System Partition on vbd1s1.
newfs_msdos -F 32 -c 1 /dev/vbd1s1
mkdir -p /mnt/efi
mount_msdos /dev/vbd1s1 /mnt/efi
mkdir -p /mnt/efi/EFI/BOOT
cp /boot/boot1.efi /mnt/efi/EFI/BOOT/BOOTX64.EFI
umount /mnt/efi

# Create 64-bit disklabel with BIOS bootblocks on vbd1s2:
#   a: 1G UFS (/boot)
#   d: remaining HAMMER2 (/)
disklabel64 -B -r -w /dev/vbd1s2 auto
disklabel64 /dev/vbd1s2 > /tmp/label.orig
cat <<'LEOF' >> /tmp/label.orig
  a: 1G * 4.2BSD
  d: * * HAMMER2
LEOF
disklabel64 -R /dev/vbd1s2 /tmp/label.orig
disklabel64 -B /dev/vbd1s2

newfs /dev/vbd1s2a
newfs_hammer2 -L ROOT /dev/vbd1s2d

mkdir -p /mnt/target
mount_hammer2 /dev/vbd1s2d@ROOT /mnt/target
mkdir -p /mnt/target/boot
mount /dev/vbd1s2a /mnt/target/boot

# Copy the live system onto the target HAMMER2 root and UFS /boot.
for d in boot bin sbin lib libexec usr etc var root; do
  if [ -d "/$d" ]; then
    cpdup -o "/$d" "/mnt/target/$d"
  fi
done
mkdir -p /mnt/target/dev /mnt/target/tmp /mnt/target/mnt /mnt/target/proc /mnt/target/home /mnt/target/var/tmp /mnt/target/var/run /mnt/target/var/run/shm
chmod 1777 /mnt/target/tmp /mnt/target/var/tmp /mnt/target/var/run/shm

# Restore clean installed /etc from /etc.hdd if present in the live image.
if [ -d /etc.hdd ]; then
  cpdup -o /etc.hdd /mnt/target/etc
fi

cat <<'EOF' > /mnt/target/etc/fstab
/dev/vbd0s2d@ROOT  /      hammer2  rw  1  1
/dev/vbd0s2a       /boot  ufs      rw  1  1
proc               /proc  procfs   rw  0  0
EOF

cat <<'EOF' > /mnt/target/boot/loader.conf
autoboot_delay="1"
menu_timeout="0"
console="comconsole"
boot_serial="YES"
vfs.root.mountfrom="hammer2:vbd0s2d@ROOT"
EOF

cat <<'EOF' > /mnt/target/etc/rc.conf
hostname="dragonfly-ci"
ifconfig_vtnet0="DHCP"
sshd_enable="YES"
sendmail_enable="NONE"
dumpdev="NO"
EOF

# Enable serial console login on ttyd0.
sed -i '' -E 's|^ttyd0[[:space:]].*|ttyd0	"/usr/libexec/getty std.115200"	vt100	on  secure|' /mnt/target/etc/ttys

# Configure OpenSSH for CI password authentication.
sed -i '' -E \
  -e 's|^#?PasswordAuthentication.*|PasswordAuthentication yes|' \
  -e 's|^#?UseDNS.*|UseDNS no|' \
  -e 's|^#?PermitRootLogin.*|PermitRootLogin no|' \
  /mnt/target/etc/ssh/sshd_config
grep -q '^PasswordAuthentication yes' /mnt/target/etc/ssh/sshd_config || echo 'PasswordAuthentication yes' >> /mnt/target/etc/ssh/sshd_config
grep -q '^UseDNS no' /mnt/target/etc/ssh/sshd_config || echo 'UseDNS no' >> /mnt/target/etc/ssh/sshd_config
grep -q '^PermitRootLogin no' /mnt/target/etc/ssh/sshd_config || echo 'PermitRootLogin no' >> /mnt/target/etc/ssh/sshd_config

# Install cigocacher binary.
mkdir -p /mnt/target/usr/local/bin
install -m 0755 /tmp/cigocacher /mnt/target/usr/local/bin/cigocacher

# Stage kernel source archive and VirtIO 1.0 patch into target chroot.
cp /tmp/kernel-src.tar.gz /mnt/target/tmp/kernel-src.tar.gz
cp /tmp/virtio-modern.patch /mnt/target/tmp/virtio-modern.patch

# Create CI user, install dports packages, and rebuild X86_64_GENERIC kernel
# with modern VirtIO 1.0 support inside the target chroot.
cp /etc/resolv.conf /mnt/target/etc/resolv.conf
mount_devfs /mnt/target/dev
chroot /mnt/target /bin/sh -eu <<'CHROOT'
pw useradd %s -m -G wheel -s /bin/sh -h 0 <<'PWEOF'
%s
PWEOF
mkdir -p /home/%s
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /home/%s/.profile
chown -R %s:%s /home/%s

ASSUME_ALWAYS_YES=yes pkg update -q
ASSUME_ALWAYS_YES=yes pkg upgrade -y -q
ASSUME_ALWAYS_YES=yes pkg install -y -q pcre2 git-lite curl sudo ca_root_nss
ASSUME_ALWAYS_YES=yes pkg clean -a -y -q || true

mkdir -p /usr/local/etc/sudoers.d
printf '%s ALL=(ALL) NOPASSWD: ALL\n' > /usr/local/etc/sudoers.d/90-ci
chmod 0440 /usr/local/etc/sudoers.d/90-ci

mkdir -p /usr/src
tar -xzf /tmp/kernel-src.tar.gz -C /usr/src
cd /usr/src
patch -p1 < /tmp/virtio-modern.patch
make -j$(sysctl -n hw.ncpu) nativekernel KERNCONF=X86_64_GENERIC MODULES_OVERRIDE="dev/virtual/virtio"
install -m 555 /usr/obj/usr/src/sys/X86_64_GENERIC/kernel.stripped /boot/kernel/kernel
install -m 555 /usr/obj/usr/src/sys/X86_64_GENERIC/usr/src/sys/dev/virtual/virtio/*/*.ko /boot/kernel/
rm -rf /usr/src /usr/obj /tmp/kernel-src.tar.gz /tmp/virtio-modern.patch
CHROOT
umount /mnt/target/dev

rm -f /mnt/target/root/.ssh/authorized_keys
sync
umount /mnt/target/boot
umount /mnt/target
`, user, password, user, user, user, user, user, user)
}

func verify(ctx context.Context, tc *buildy.TargetContext, tmpDir, work, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	verifySerial := filepath.Join(tmpDir, "verify-serial.log")
	tc.Logf("booting installed DragonFly BSD %s with modern VirtIO 1.0 to verify SSH...", dflyVersion)
	start := time.Now()
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:    "dragonfly-verify",
		Arch:    "amd64",
		RAMMB:   ramMB,
		CPUs:    cpus,
		SSHPort: sshPort,
		ExtraArgs: []string{
			"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", work),
			"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on",
		},
		SerialLog: verifySerial,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	defer vm.Kill()

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, user, []ssh.AuthMethod{ssh.Password(password)}, 3*time.Minute, tc.Logf)
	if err != nil {
		if b, rerr := os.ReadFile(verifySerial); rerr == nil && len(b) > 0 {
			tc.Logf("verify serial log:\n%s", string(b))
		}
		vm.SerialLog = ""
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	checks := []string{
		"uname -a",
		"df -h /",
		"git --version",
		"curl --version | head -n 1",
		"test -x /usr/local/bin/cigocacher",
		"sudo true",
		"cat /etc/resolv.conf",
	}
	for _, c := range checks {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo halt -p", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}
	vm.SerialLog = ""
	return nil
}

// extractKernelSrcTarball filters the full DragonFlyBSD release archive down to
// the minimal subtrees needed by "make nativekernel" and strips the leading
// top-level directory prefix.
func extractKernelSrcTarball(srcTar, dstTar string) error {
	in, err := os.Open(srcTar)
	if err != nil {
		return err
	}
	defer in.Close()
	gzr, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)

	out, err := os.Create(dstTar)
	if err != nil {
		return err
	}
	defer out.Close()
	gzw := gzip.NewWriter(out)
	tw := tar.NewWriter(gzw)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		slash := strings.IndexByte(hdr.Name, '/')
		if slash < 0 || slash+1 >= len(hdr.Name) {
			continue
		}
		rel := hdr.Name[slash+1:]
		keep := rel == "Makefile" ||
			rel == "Makefile.inc1" ||
			strings.HasPrefix(rel, "share/") ||
			strings.HasPrefix(rel, "include/") ||
			strings.HasPrefix(rel, "sys/")
		if !keep {
			continue
		}
		newHdr := *hdr
		newHdr.Name = rel
		if newHdr.Typeflag == tar.TypeLink {
			if ls := strings.IndexByte(newHdr.Linkname, '/'); ls >= 0 {
				newHdr.Linkname = newHdr.Linkname[ls+1:]
			}
		}
		if err := tw.WriteHeader(&newHdr); err != nil {
			return err
		}
		if newHdr.Typeflag == tar.TypeReg && newHdr.Size > 0 {
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gzw.Close()
}

func sendSlowLine(c net.Conn, line string) error {
	b := []byte(line + "\n")
	for len(b) > 0 {
		n := min(len(b), 8)
		if _, err := c.Write(b[:n]); err != nil {
			return err
		}
		b = b[n:]
		time.Sleep(15 * time.Millisecond)
	}
	return nil
}

func sendKey(qmp *qemubuild.QMPClient, combo string) error {
	parts := strings.Split(combo, "-")
	keys := make([]map[string]string, 0, len(parts))
	for _, p := range parts {
		keys = append(keys, map[string]string{"type": "qcode", "data": p})
	}
	_, err := qmp.Cmd("send-key", map[string]any{
		"keys":      keys,
		"hold-time": 20,
	})
	return err
}

func sendText(qmp *qemubuild.QMPClient, s string) error {
	for _, ch := range s {
		var combo string
		switch ch {
		case ' ':
			combo = "spc"
		case '\n':
			combo = "ret"
		case '=':
			combo = "equal"
		case '"':
			combo = "shift-apostrophe"
		default:
			if ch >= 'A' && ch <= 'Z' {
				combo = "shift-" + strings.ToLower(string(ch))
			} else {
				combo = string(ch)
			}
		}
		if err := sendKey(qmp, combo); err != nil {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil
}
