// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package netbsd builds a NetBSD 11.1 (amd64) QCOW2 image for QEMU, thv KVM,
// and Nitro Sandbox CI VMs from NetBSD's official hybrid BIOS+UEFI GPT live
// image (NetBSD-11.1-amd64-live.img.gz).
//
// On first boot, the builder uses QMP to drop into the NetBSD boot prompt and
// switch to com0 serial console, logs in as root over serial, enables temporary
// SSH with an ephemeral ed25519 key, expands the GPT root partition and FFSv2
// filesystem to the target disk size, installs common packages and cigocacher,
// configures serial console and zero boot timeout in both /boot.cfg and the
// EFI System Partition's /EFI/NetBSD/boot.cfg, verifies the image on a second
// clean boot over password SSH, and compacts the final QCOW2.
package netbsd

import (
	"context"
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
	netbsdVersion = "11.1"
	imageName     = "NetBSD-" + netbsdVersion + "-amd64-live.img"
	imageURL      = "https://cdn.netbsd.org/pub/NetBSD/NetBSD-" + netbsdVersion + "/images/" + imageName + ".gz"
	imageSHA256   = "e0c57f3add61f489fd21c787aff5cb65d61645f2a740d6d5e810f2af2106de7e"
	pkgPath       = "https://cdn.netbsd.org/pub/pkgsrc/packages/NetBSD/amd64/" + netbsdVersion + "/All"

	guestUser     = "netbsd"
	guestPassword = "admin"
)

var spec = image.Spec{OS: "netbsd", Version: netbsdVersion, Arch: "amd64"}

type builder struct{}

// New returns the builder for the NetBSD 11.1 amd64 guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"netbsd", "netbsd-" + netbsdVersion} }
func (builder) Desc() string {
	return "NetBSD " + netbsdVersion + " (amd64) hybrid BIOS+UEFI GPT guest image"
}

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	baseImg := filepath.Join(cfg.CacheRoot, "netbsd-image", netbsdVersion, imageName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec: spec,
		Downloads: []ostopia.DownloadSpec{{
			Dest:       baseImg,
			URL:        imageURL,
			SHA256:     imageSHA256,
			Decompress: ostopia.CompressGzip,
		}},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildNetBSD(ctx, tc, cfg, baseImg, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildNetBSD(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "netbsd-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", "20G")
	ramMB := cfg.ExtraOr("ram", "2048")
	cpus := cfg.ExtraOr("cpus", "2")

	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (netbsd/amd64)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "netbsd", "amd64", ""); err != nil {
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

	// First boot: switch NetBSD boot menu to com0 via QMP, log in as root over
	// serial, enable temporary root SSH, and provision over SSH.
	if err := provision(ctx, tc, tmpDir, work, ramMB, cpus, cacherOut, pubKey, signer); err != nil {
		return err
	}

	// Second boot: verify clean serial+SSH boot without QMP keystrokes.
	if err := verify(ctx, tc, tmpDir, work, ramMB, cpus); err != nil {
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

func provision(ctx context.Context, tc *buildy.TargetContext, tmpDir, work, ramMB, cpus, cacherOut, pubKey string, signer ssh.Signer) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialSock := filepath.Join(tmpDir, "serial.sock")
	qmpSock := filepath.Join(tmpDir, "qmp.sock")

	args := []string{
		"-name", "netbsd-build",
		"-machine", qemu.Machine,
		"-cpu", qemu.CPU,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", work),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "VGA",
		"-serial", fmt.Sprintf("unix:%s,server,nowait", serialSock),
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", qmpSock),
		"-display", "none",
	}

	tc.Logf("booting NetBSD %s live image for initial configuration...", netbsdVersion)
	vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, "", tc.Output(), tc.Logf)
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

	// NetBSD live.img automatically runs resize_gpt + resize_root on first boot
	// and reboots once the 20G root partition is expanded. Catch that reboot and
	// switch the second boot onto com0 as well.
	tc.Logf("waiting for first-boot resize_root reboot...")
	if _, err := con.Expect("rebooting...", 2*time.Minute); err != nil {
		return fmt.Errorf("waiting for resize_root reboot: %w", err)
	}
	if err := bootWithCom0(); err != nil {
		return err
	}

	tc.Logf("waiting for NetBSD serial login prompt...")
	if _, err := con.Expect("login:", 3*time.Minute); err != nil {
		return fmt.Errorf("waiting for serial login: %w", err)
	}
	if err := con.SendLine("root"); err != nil {
		return err
	}
	if _, err := con.Expect("# ", 30*time.Second); err != nil {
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
echo BOOTSTRAP_OK
`, pubKey)
	if err := con.SendLine(bootstrap); err != nil {
		return err
	}
	if _, err := con.Expect("BOOTSTRAP_OK", 2*time.Minute); err != nil {
		return fmt.Errorf("serial SSH bootstrap failed: %w", err)
	}

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 3*time.Minute, tc.Logf)
	if err != nil {
		return err
	}

	if err := qemubuild.SSHCopy(sc, cacherOut, "/tmp/cigocacher"); err != nil {
		sc.Close()
		return fmt.Errorf("copying cigocacher: %w", err)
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

# Install common dev tools and sudo from NetBSD pkgsrc binary packages.
export PKG_PATH="` + pkgPath + `"
pkg_add sudo bash git-base curl

# Create the CI user with passwordless sudo.
if ! id ` + guestUser + ` >/dev/null 2>&1; then
	useradd -m -G wheel -s /usr/pkg/bin/bash -p "$(pwhash ` + guestPassword + `)" ` + guestUser + `
else
	usermod -p "$(pwhash ` + guestPassword + `)" ` + guestUser + `
fi
mkdir -p /usr/pkg/etc/sudoers.d
printf '%s ALL=(ALL) NOPASSWD: ALL\n' '` + guestUser + `' > /usr/pkg/etc/sudoers.d/90-ci
chmod 0440 /usr/pkg/etc/sudoers.d/90-ci

# Configure boot.cfg for immediate com0 serial console boot (no countdown) on
# both BIOS (root /boot.cfg) and UEFI (ESP /EFI/NetBSD/boot.cfg).
cat > /boot.cfg << 'BOOTEOF'
consdev=com0,115200
menu=Boot normally:rndseed /var/db/entropy-file;boot
default=1
timeout=0
clear=0
BOOTEOF

mkdir -p /mnt/esp
if mount -t msdos /dev/dk0 /mnt/esp 2>/dev/null || mount -t msdos "NAME=EFI system" /mnt/esp 2>/dev/null; then
	mkdir -p /mnt/esp/EFI/NetBSD
	cp /boot.cfg /mnt/esp/EFI/NetBSD/boot.cfg
	umount /mnt/esp
fi
rmdir /mnt/esp

# Enable serial console getty on tty00 (com0) so serial logs and login work.
sed -i.bak -E 's/^(tty00[[:space:]]+.*)[[:space:]]+off([[:space:]]|$)/\1 on\2/' /etc/ttys
rm -f /etc/ttys.bak

# Configure rc.conf: enable dhcpcd and sshd, disable first-boot resize scripts,
# and set predictable hostname.
sed -i.bak -E \
	-e '/^resize_gpt=/d' \
	-e '/^resize_root=/d' \
	-e '/^dhcpcd=/d' \
	-e '/^sshd=/d' \
	-e '/^hostname=/d' \
	/etc/rc.conf
rm -f /etc/rc.conf.bak
cat >> /etc/rc.conf << 'RCEOF'
hostname="netbsd-ci"
dhcpcd=YES
dhcpcd_flags="-qM"
sshd=YES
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
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("NetBSD QEMU exited with: %v", err)
	}
	killed = true
	return nil
}

func verify(ctx context.Context, tc *buildy.TargetContext, tmpDir, work, ramMB, cpus string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "verify-serial.log")
	tc.Logf("booting NetBSD image to verify clean BIOS boot and SSH...")
	start := time.Now()
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "netbsd-verify",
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
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 5*time.Minute, tc.Logf)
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
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("verify NetBSD QEMU exited with: %v", err)
	}
	return nil
}
