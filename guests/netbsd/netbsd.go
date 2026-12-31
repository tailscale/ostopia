// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package netbsd builds NetBSD 11.1 (amd64 and arm64) QCOW2 images for QEMU,
// thv KVM, and Nitro Sandbox CI VMs from NetBSD's official GPT live images.
package netbsd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

const (
	netbsdVersion    = "11.1"
	imageNameAMD64   = "NetBSD-" + netbsdVersion + "-amd64-live.img"
	imageURLAMD64    = "https://cdn.netbsd.org/pub/NetBSD/NetBSD-" + netbsdVersion + "/images/" + imageNameAMD64 + ".gz"
	imageSHA256AMD64 = "e0c57f3add61f489fd21c787aff5cb65d61645f2a740d6d5e810f2af2106de7e"
	pkgPathAMD64     = "https://cdn.netbsd.org/pub/pkgsrc/packages/NetBSD/amd64/" + netbsdVersion + "/All"

	imageNameARM64   = "NetBSD-" + netbsdVersion + "-arm64.img"
	imageURLARM64    = "https://cdn.netbsd.org/pub/NetBSD/NetBSD-" + netbsdVersion + "/evbarm-aarch64/binary/gzimg/arm64.img.gz"
	imageSHA512ARM64 = "c5f05c5997c351d2eb30916e17248202851d1a649cbff068348620a1c62c59837a9fa6cce5ae734221a9c24743ab88d3cb7e30506cd648b26a3d3e8ee518e379"
	pkgPathARM64     = "https://cdn.netbsd.org/pub/pkgsrc/packages/NetBSD/aarch64/" + netbsdVersion + "/All"

	guestUser     = "netbsd"
	guestPassword = "admin"
)

type builder struct {
	arch string
}

// New returns the builder for the NetBSD 11.1 amd64 guest image.
func New() ostopia.Builder { return builder{arch: "amd64"} }

// NewARM64 returns the builder for the NetBSD 11.1 arm64 guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64"} }

func (b builder) Spec() image.Spec {
	return image.Spec{OS: "netbsd", Version: netbsdVersion, Arch: b.arch}
}

func (b builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"netbsd-arm64", "netbsd-" + netbsdVersion + "-arm64"}
	}
	return []string{"netbsd", "netbsd-" + netbsdVersion}
}

func (b builder) Desc() string {
	return "NetBSD " + netbsdVersion
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	dl := ostopia.DownloadSpec{
		Dest:       filepath.Join(cfg.CacheRoot, "netbsd-image", netbsdVersion, imageNameAMD64),
		URL:        imageURLAMD64,
		SHA256:     imageSHA256AMD64,
		Decompress: ostopia.CompressGzip,
	}
	if b.arch == "arm64" {
		dl = ostopia.DownloadSpec{
			Dest:       filepath.Join(cfg.CacheRoot, "netbsd-image", netbsdVersion, imageNameARM64),
			URL:        imageURLARM64,
			SHA512:     imageSHA512ARM64,
			Decompress: ostopia.CompressGzip,
		}
	}

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:      spec,
		Downloads: []ostopia.DownloadSpec{dl},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildNetBSD(ctx, tc, cfg, b.arch, dl.Dest, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildNetBSD(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, arch, baseImg, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "netbsd-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (netbsd/%s)...", arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "netbsd", arch, ""); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	work := filepath.Join(tmpDir, "work.qcow2")
	tc.Logf("converting base image to %s qcow2...", diskSize)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-f", "raw", "-O", "qcow2", baseImg, work); err != nil {
		return err
	}
	if err := qemubuild.ResizeQCOW2(ctx, tc, work, diskSize); err != nil {
		return err
	}

	signer, pubKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	if err := provision(ctx, tc, arch, tmpDir, work, ramMB, cpus, cacherOut, pubKey, signer); err != nil {
		return err
	}
	if err := verify(ctx, tc, arch, tmpDir, work, ramMB, cpus); err != nil {
		return err
	}

	tc.Logf("compacting final QCOW2 -> %s...", outQCOW2)
	if err := qemubuild.CompactQCOW2(ctx, tc, work, outQCOW2); err != nil {
		return err
	}
	fi, err := os.Stat(outQCOW2)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	return nil
}

func provision(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, ramMB, cpus, cacherOut, pubKey string, signer ssh.Signer) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialSock := filepath.Join(tmpDir, "serial.sock")
	qmpSock := filepath.Join(tmpDir, "qmp.sock")

	bin, machine, cpu := qemu.BootDefaultsForArch(arch)
	args := []string{
		"-name", "netbsd-build",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", work),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-serial", fmt.Sprintf("unix:%s,server,nowait", serialSock),
		"-display", "none",
	}
	if arch == "arm64" {
		fw := qemu.FindARM64Firmware()
		if fw == "" {
			return errors.New("arm64 UEFI firmware not found (install qemu-efi-aarch64)")
		}
		args = append(args, "-bios", fw)
	} else {
		args = append(args,
			"-device", "VGA",
			"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		)
	}

	tc.Logf("booting NetBSD %s (%s) live image for initial configuration...", netbsdVersion, arch)
	vm, err := qemubuild.StartRawVM(ctx, bin, args, "", tc.Output(), tc.Logf)
	if err != nil {
		return err
	}
	killed := false
	defer func() {
		if !killed {
			vm.Kill()
		}
	}()

	con, err := qemubuild.DialSerialUnix(serialSock, vm.Done, 30*time.Second, tc.Logf)
	if err != nil {
		return err
	}
	defer con.Close()

	if arch == "amd64" {
		q, err := qemubuild.DialQMP(qmpSock, vm.Done)
		if err != nil {
			return err
		}
		defer q.Close()

		bootWithCom0 := func() error {
			time.Sleep(2500 * time.Millisecond)
			tc.Logf("qmp: dropping to NetBSD boot prompt and switching to com0...")
			if err := q.SendKey("3"); err != nil {
				return fmt.Errorf("sending boot menu key 3: %w", err)
			}
			time.Sleep(600 * time.Millisecond)
			if err := q.TypeASCII("consdev com0,115200\n"); err != nil {
				return fmt.Errorf("typing consdev com0: %w", err)
			}
			if _, err := con.Expect("> ", 15*time.Second); err != nil {
				return fmt.Errorf("waiting for NetBSD boot prompt on com0: %w", err)
			}
			return con.SendLine("boot")
		}

		if err := bootWithCom0(); err != nil {
			return err
		}
		tc.Logf("waiting for first-boot resize_root reboot...")
		if _, err := con.Expect("rebooting...", 2*time.Minute); err != nil {
			return fmt.Errorf("waiting for resize_root reboot: %w", err)
		}
		if err := bootWithCom0(); err != nil {
			return err
		}
	} else {
		// NetBSD arm64.img boots directly onto the PL011 serial console via
		// UEFI, automatically runs resize_gpt + resize_root on first boot,
		// reboots once, and presents a serial login prompt.
		tc.Logf("waiting for arm64 first-boot resize_root reboot...")
		if _, err := con.Expect("rebooting...", 8*time.Minute); err != nil {
			return fmt.Errorf("waiting for arm64 resize_root reboot: %w", err)
		}
	}

	tc.Logf("waiting for NetBSD serial login prompt...")
	if _, err := con.Expect("login:", 8*time.Minute); err != nil {
		return fmt.Errorf("waiting for serial login: %w", err)
	}
	if err := con.SendLine("root"); err != nil {
		return err
	}
	if _, err := con.Expect("# ", 60*time.Second); err != nil {
		return fmt.Errorf("waiting for root shell prompt: %w", err)
	}

	// Bootstrap dhcpcd + sshd with our ephemeral build SSH key over serial.
	bootstrap := fmt.Sprintf(`
mkdir -p /root/.ssh
chmod 0700 /root/.ssh
printf '%%s\n' %q > /root/.ssh/authorized_keys
chmod 0600 /root/.ssh/authorized_keys
printf '\nPermitRootLogin prohibit-password\nUseDNS no\n' >> /etc/ssh/sshd_config
/etc/rc.d/dhcpcd onestart || true
/etc/rc.d/sshd onestart || /etc/rc.d/sshd onerestart
printf 'BOOTSTRAP_%%s\n' OK
`, pubKey)
	if err := con.SendLine(bootstrap); err != nil {
		return err
	}
	if _, err := con.Expect("BOOTSTRAP_OK", 3*time.Minute); err != nil {
		return fmt.Errorf("serial SSH bootstrap failed: %w", err)
	}

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 5*time.Minute, tc.Logf)
	if err != nil {
		return err
	}

	if err := qemubuild.SSHCopy(sc, cacherOut, "/tmp/cigocacher"); err != nil {
		sc.Close()
		return fmt.Errorf("copying cigocacher: %w", err)
	}

	pkgPath := pkgPathAMD64
	bootCfgHeader := "consdev=com0,115200\n"
	bootCmd := "boot"
	enableTTY00 := "sed -i.bak -E 's/^(tty00[[:space:]]+.*)[[:space:]]+off([[:space:]]|$)/\\1 on\\2/' /etc/ttys || true\nrm -f /etc/ttys.bak\n"
	if arch == "arm64" {
		pkgPath = pkgPathARM64
		bootCfgHeader = ""
		// Disable EFI runtime services on arm64 so arm_efirt_init does not data-abort
		// when EDK2 2025.11 (CLOUDHV_EFI.fd or Homebrew edk2-aarch64-code.fd) maps
		// RuntimeServices with strict page attributes.
		bootCmd = "boot netbsd noefirt"
		enableTTY00 = ""
	}

	setupScript := `
set -eu
export PATH="/sbin:/usr/sbin:/bin:/usr/bin:/usr/pkg/sbin:/usr/pkg/bin:/usr/local/bin"

# Resize GPT and root FFSv2 partition if not already expanded to full disk.
gpt resizedisk ld0 || true
gpt resize -i 2 ld0 || true
dkctl ld0 makewedges || true
resize_ffs -y /dev/rdk1 || true

# Install cigocacher and bake GOCACHEPROG into /etc/profile.
mkdir -p /usr/local/bin
install -m 0755 /tmp/cigocacher /usr/local/bin/cigocacher
rm -f /tmp/cigocacher
printf 'export PATH="$PATH:/usr/pkg/bin:/usr/pkg/sbin:/usr/local/bin"\n' >> /etc/profile
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' >> /etc/profile

# Install common dev tools, sudo, and dmidecode (for SMBIOS --gui detection).
export PKG_PATH="` + pkgPath + `"
pkg_add sudo bash git-base curl dmidecode

# Create the CI user with passwordless sudo.
if ! id ` + guestUser + ` >/dev/null 2>&1; then
	useradd -m -G wheel -s /usr/pkg/bin/bash -p "$(pwhash ` + guestPassword + `)" ` + guestUser + `
else
	usermod -p "$(pwhash ` + guestPassword + `)" ` + guestUser + `
fi
mkdir -p /usr/pkg/etc/sudoers.d
printf '%s ALL=(ALL) NOPASSWD: ALL\n' '` + guestUser + `' > /usr/pkg/etc/sudoers.d/90-ci
chmod 0440 /usr/pkg/etc/sudoers.d/90-ci

# Configure boot.cfg for immediate boot (no countdown) on root and ESP.
cat > /boot.cfg << 'BOOTEOF'
` + bootCfgHeader + `menu=Boot normally:rndseed /var/db/entropy-file;` + bootCmd + `
default=1
timeout=0
clear=0
BOOTEOF

if [ -d /boot/EFI ]; then
	mkdir -p /boot/EFI/NetBSD
	cp /boot.cfg /boot/boot.cfg
	cp /boot.cfg /boot/EFI/NetBSD/boot.cfg
else
	mkdir -p /mnt/esp
	if mount -t msdos /dev/dk0 /mnt/esp 2>/dev/null || mount -t msdos "NAME=EFI system" /mnt/esp 2>/dev/null || mount -t msdos "NAME=EFI" /mnt/esp 2>/dev/null; then
		mkdir -p /mnt/esp/EFI/NetBSD
		cp /boot.cfg /mnt/esp/boot.cfg
		cp /boot.cfg /mnt/esp/EFI/NetBSD/boot.cfg
		umount /mnt/esp
	fi
	rmdir /mnt/esp
fi

# Enable serial console getty on tty00 (com0) on x86_64.
` + enableTTY00 + `

# Install on-demand X11 + CTWM rc.d service gated on SMBIOS Type 11
# io.systemd.credential:ostopia.gui=1 so headless CI boots stay text-only.
cat > /etc/rc.d/ostopia_gui << 'GUIEOF'
#!/bin/sh
#
# PROVIDE: ostopia_gui
# REQUIRE: LOGIN wscons

. /etc/rc.subr

name="ostopia_gui"
rcvar=$name
start_cmd="ostopia_gui_start"
stop_cmd=":"

ostopia_gui_start() {
	if ! /usr/pkg/sbin/dmidecode -t 11 2>/dev/null | grep -q 'ostopia.gui=1'; then
		return 0
	fi
	echo "Starting NetBSD X11 + CTWM session (ostopia.gui=1)."
	/etc/rc.d/wscons onestart >/dev/null 2>&1 || true
	/usr/sbin/wsconscfg 0 >/dev/null 2>&1 || true
	/usr/bin/su -l ` + guestUser + ` -c 'HOME=/home/` + guestUser + ` PATH=/usr/X11R7/bin:/usr/pkg/bin:/usr/bin:/bin /usr/X11R7/bin/xinit /etc/X11/xinit/xinitrc -- /usr/X11R7/bin/Xorg :0 vt05 -nolisten tcp >/tmp/ostopia-xorg.log 2>&1 &'
}

load_rc_config $name
run_rc_command "$1"
GUIEOF
chmod 0555 /etc/rc.d/ostopia_gui

# Configure rc.conf: enable dhcpcd, sshd, and conditional ostopia_gui, disable
# first-boot resize scripts, and set predictable hostname.
sed -i.bak -E \
	-e '/^resize_gpt=/d' \
	-e '/^resize_root=/d' \
	-e '/^dhcpcd=/d' \
	-e '/^sshd=/d' \
	-e '/^ostopia_gui=/d' \
	-e '/^hostname=/d' \
	/etc/rc.conf
rm -f /etc/rc.conf.bak
cat >> /etc/rc.conf << 'RCEOF'
hostname="netbsd-ci"
dhcpcd=YES
dhcpcd_flags="-qM"
sshd=YES
ostopia_gui=YES
RCEOF

# Configure sshd for password auth as the CI user, remove temporary root key.
sed -i.bak -E \
	-e '/^PermitRootLogin/d' \
	-e '/^PasswordAuthentication/d' \
	-e '/^UseDNS/d' \
	/etc/ssh/sshd_config
rm -f /etc/ssh/sshd_config.bak
printf '\nPasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' >> /etc/ssh/sshd_config
rm -f /root/.ssh/authorized_keys
sync
`
	tc.Logf("running NetBSD setup script over SSH...")
	if err := qemubuild.SSHRunStdin(sc, "sh -eu", setupScript, tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("setup script failed: %w", err)
	}

	tc.Logf("shutting down NetBSD VM...")
	_ = qemubuild.SSHRun(sc, "/sbin/shutdown -p now", tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("NetBSD QEMU exited with: %v", err)
	}
	killed = true
	return nil
}

func verify(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "verify-serial.log")
	tc.Logf("booting NetBSD (%s) image to verify clean boot and SSH...", arch)
	start := time.Now()
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "netbsd-verify",
		Arch:      arch,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      work,
		SSHPort:   sshPort,
		SerialLog: serialLog,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 8*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, c := range []string{
		"uname -a",
		"df -h /",
		"/usr/pkg/bin/git --version",
		"/usr/pkg/bin/curl --version | head -n 1",
		"/usr/pkg/bin/sudo true",
		"/usr/local/bin/cigocacher --help 2>&1 | head -n 1 || true",
	} {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "/usr/pkg/bin/sudo /sbin/shutdown -p now", tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("verify NetBSD QEMU exited with: %v", err)
	}
	return nil
}
