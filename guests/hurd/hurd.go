// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package hurd builds a Debian GNU/Hurd (amd64) QCOW2 image for QEMU-based CI
// VMs from Debian's official preinstalled Hurd amd64 disk image.
//
// It expands the single MBR ext2 root partition offline, injects an ephemeral
// build SSH key and serial console GRUB config with debugfs (requiring no root
// privileges), boots the image under QEMU (IDE disk for rumpdisk wd0 and e1000
// NIC for netdde), creates the CI user with passwordless sudo, installs common
// tools, persists serial console and zero GRUB timeout, verifies the result on
// a second boot over password SSH, and converts the disk to QCOW2.
package hurd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/tailscale/tb/sparse"
	"golang.org/x/crypto/ssh"
)

const (
	hurdRelease = "2025"
	hurdDate    = "20250807"
	imageName   = "debian-hurd-amd64-" + hurdDate + ".img"
	imageURL    = "https://cdimage.debian.org/cdimage/ports/stable/hurd-amd64/" + imageName + ".gz"
	imageSHA256 = "7df64bd90d364029752347dece0799996ef67f257d19d1fe8f325cccadd3255c"

	// guestUser and guestPassword are the CI guest's login credentials.
	guestUser     = "hurd"
	guestPassword = "admin"

	// mbrSectorSize is the 512-byte sector size used in MBR partition entries.
	mbrSectorSize = 512
)

type builder struct{}

// New returns the builder for the Debian GNU/Hurd amd64 QEMU guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec {
	return image.Spec{OS: "hurd", Distro: "debian", Version: hurdRelease, Arch: "amd64"}
}

func (builder) Aliases() []string { return []string{"hurd", "hurd-amd64", "debian-hurd"} }
func (builder) Desc() string      { return "Debian GNU/Hurd " + hurdRelease }

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	spec := (builder{}).Spec()
	baseImg := filepath.Join(cfg.CacheRoot, "hurd-image", hurdDate, imageName)

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"debugfs", "e2fsck", "resize2fs"},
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
			return buildHurd(ctx, tc, cfg, baseImg, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildHurd(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImg, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "hurd-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSizeGB, err := parseDiskSizeGB(cfg.ExtraOr("disk-size-gb", "10"))
	if err != nil {
		return err
	}
	ramMB := cfg.ExtraOr("ram", "2048")
	// Debian Hurd's default kernel is gnumach-1.8-amd64-up.gz (uniprocessor).
	cpus := cfg.ExtraOr("cpus", "1")

	workRaw := filepath.Join(tmpDir, "disk.img")
	signer, authorizedKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	tc.Logf("expanding root partition to %d GiB and injecting build SSH key via debugfs...", diskSizeGB)
	if err := prepareDiskOffline(ctx, tc, tmpDir, baseImg, workRaw, diskSizeGB, authorizedKey); err != nil {
		return err
	}

	startHurd := func(name, serialLog string) (*qemubuild.VM, int, error) {
		port, err := qemubuild.FreeTCPPort()
		if err != nil {
			return nil, 0, err
		}
		args := []string{
			"-name", name,
			"-machine", qemu.Machine,
			"-cpu", qemu.CPU,
			"-smp", cpus,
			"-m", ramMB,
			"-nodefaults",
			"-drive", fmt.Sprintf("file=%s,format=raw,if=ide,cache=writeback", workRaw),
			"-device", "e1000,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
			"-serial", "file:" + serialLog,
			"-display", "none",
		}
		vm, err := qemubuild.StartRawVM(ctx, "qemu-system-x86_64", args, serialLog, tc.Output(), tc.Logf)
		return vm, port, err
	}

	tc.Logf("booting Debian GNU/Hurd for initial configuration...")
	serialLog := filepath.Join(tmpDir, "serial.log")
	vm, port, err := startHurd("hurd-build", serialLog)
	if err != nil {
		return err
	}

	sc, err := qemubuild.WaitForSSH(ctx, port, "root", []ssh.AuthMethod{ssh.PublicKeys(signer)}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}

	setupScript := `
set -eu

# Create the CI user with passwordless sudo. Avoid useradd -m copying xattrs
# from /etc/skel, which Hurd's ext2fs rejects with EOPNOTSUPP.
if ! id -u ` + guestUser + ` >/dev/null 2>&1; then
	useradd -M -d /home/` + guestUser + ` -s /bin/bash -G sudo ` + guestUser + `
	mkdir -p /home/` + guestUser + `
	cp -r /etc/skel/. /home/` + guestUser + `/ 2>/dev/null || true
	chown -R ` + guestUser + `:` + guestUser + ` /home/` + guestUser + `
fi
printf '%s:%s\n' '` + guestUser + `' '` + guestPassword + `' | chpasswd

mkdir -p /etc/sudoers.d
printf '%s ALL=(ALL) NOPASSWD: ALL\n' '` + guestUser + `' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

# Lock the prebuilt passwordless demo and root accounts.
passwd -l demo 2>/dev/null || true
passwd -l root 2>/dev/null || true

# Install common dev utilities from the pinned snapshot apt repository.
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends git curl ca-certificates
apt-get clean
rm -rf /var/lib/apt/lists/*

# Persist serial console and zero GRUB countdown.
sed -i -E \
	-e 's/^#?GRUB_TIMEOUT=.*/GRUB_TIMEOUT=0/' \
	-e 's/^#?GRUB_CMDLINE_GNUMACH=.*/GRUB_CMDLINE_GNUMACH="console=com0"/' \
	/etc/default/grub
grep -q '^GRUB_TIMEOUT=' /etc/default/grub || echo 'GRUB_TIMEOUT=0' >> /etc/default/grub
grep -q '^GRUB_CMDLINE_GNUMACH=' /etc/default/grub || echo 'GRUB_CMDLINE_GNUMACH="console=com0"' >> /etc/default/grub
update-grub

# Enable serial console getty on com0 if not already present.
if ! grep -q 'getty.*com0' /etc/inittab; then
	echo 'T0:23:respawn:/sbin/getty -L com0 115200 vt100' >> /etc/inittab
fi

# Configure sshd for password auth as the CI user, remove temporary root build access.
mkdir -p /etc/ssh/sshd_config.d
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /etc/ssh/sshd_config.d/00-build.conf /root/.ssh/authorized_keys
sync
`
	tc.Logf("running Hurd setup script over SSH...")
	if err := qemubuild.SSHRunStdin(sc, "sh -eu", setupScript, tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("setup script failed: %w", err)
	}

	tc.Logf("shutting down Hurd VM...")
	_ = qemubuild.SSHRun(sc, "poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("Hurd QEMU exited with: %v", err)
	}

	tc.Logf("booting Hurd image a second time to verify...")
	start := time.Now()
	verifyLog := filepath.Join(tmpDir, "verify-serial.log")
	vm, port, err = startHurd("hurd-verify", verifyLog)
	if err != nil {
		return err
	}
	sc, err = qemubuild.WaitForSSH(ctx, port, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 5*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, c := range []string{
		"uname -a",
		"df -h /",
		"git --version",
		"curl --version | head -n 1",
		"sudo true",
		"ifconfig -a",
	} {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify check %q failed: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(3 * time.Minute); err != nil {
		tc.Logf("Hurd verify QEMU exited with: %v", err)
	}

	tc.Logf("converting raw image -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2", "-o", "compression_type=zstd", workRaw, outQCOW2); err != nil {
		return err
	}
	fi, err := os.Stat(outQCOW2)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	return nil
}

// prepareDiskOffline creates a sparse rawDisk of diskSizeGB from baseImg,
// expands partition 1, injects serial console settings into
// /boot/grub/grub.cfg, and installs the temporary root SSH key and sshd_config
// drop-in using debugfs without requiring root.
func prepareDiskOffline(ctx context.Context, tc *buildy.TargetContext, tmpDir, baseImg, rawDisk string, diskSizeGB int64, authorizedKey string) error {
	src, err := os.Open(baseImg)
	if err != nil {
		return err
	}
	defer src.Close()

	var mbr [mbrSectorSize]byte
	if _, err := io.ReadFull(src, mbr[:]); err != nil {
		return fmt.Errorf("reading MBR: %w", err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xaa {
		return errors.New("invalid MBR boot signature")
	}
	p1Start := uint64(binary.LittleEndian.Uint32(mbr[446+8 : 446+12]))
	p1Sectors := uint64(binary.LittleEndian.Uint32(mbr[446+12 : 446+16]))
	if p1Start == 0 || p1Sectors == 0 {
		return fmt.Errorf("unexpected MBR partition 1: start=%d sectors=%d", p1Start, p1Sectors)
	}

	targetBytes := diskSizeGB << 30
	p1Offset := int64(p1Start) * mbrSectorSize
	p1OldBytes := int64(p1Sectors) * mbrSectorSize
	newP1Bytes := targetBytes - p1Offset
	newP1Sectors := uint64(newP1Bytes / mbrSectorSize)
	if newP1Sectors < p1Sectors {
		return fmt.Errorf("target disk size %d GiB is smaller than base partition", diskSizeGB)
	}

	// Copy the pre-partition region (MBR + GRUB core.img) into rawDisk.
	dst, err := os.Create(rawDisk)
	if err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		dst.Close()
		return err
	}
	if _, err := io.CopyN(dst, src, p1Offset); err != nil {
		dst.Close()
		return fmt.Errorf("copying MBR/bootloader: %w", err)
	}
	binary.LittleEndian.PutUint32(mbr[446+12:446+16], uint32(newP1Sectors))
	if _, err := dst.WriteAt(mbr[:], 0); err != nil {
		dst.Close()
		return fmt.Errorf("updating MBR: %w", err)
	}
	if err := dst.Truncate(targetBytes); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}

	// Extract partition 1 sparsely to p1.ext2 so e2fsck/resize2fs/debugfs run
	// without loop mounts or root.
	p1Path := filepath.Join(tmpDir, "p1.ext2")
	p1File, err := os.Create(p1Path)
	if err != nil {
		return err
	}
	if err := p1File.Truncate(newP1Bytes); err != nil {
		p1File.Close()
		return err
	}
	if err := copySparseRange(src, p1Offset, p1OldBytes, p1File, 0); err != nil {
		p1File.Close()
		return fmt.Errorf("extracting partition 1: %w", err)
	}
	if err := p1File.Close(); err != nil {
		return err
	}

	e2fsckBin := resolveSbinTool("e2fsck")
	resize2fsBin := resolveSbinTool("resize2fs")
	debugfsBin := resolveSbinTool("debugfs")

	// e2fsck returns exit code 0 (clean) or 1 (errors corrected).
	fsckCmd := exec.CommandContext(ctx, e2fsckBin, "-f", "-y", p1Path)
	fsckCmd.Stdout = tc.Output()
	fsckCmd.Stderr = tc.Output()
	if err := fsckCmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck: %w", err)
		}
	}
	if err := tc.Command(ctx, resize2fsBin, p1Path); err != nil {
		return fmt.Errorf("resize2fs: %w", err)
	}

	// Read and patch /boot/grub/grub.cfg to enable com0 serial console and zero timeout.
	grubOut, err := exec.CommandContext(ctx, debugfsBin, "-R", "cat /boot/grub/grub.cfg", p1Path).Output()
	if err != nil {
		return fmt.Errorf("reading /boot/grub/grub.cfg via debugfs: %w", err)
	}
	patchedGrub := patchGrubCfg(string(grubOut))
	grubFile := filepath.Join(tmpDir, "grub.cfg")
	if err := os.WriteFile(grubFile, []byte(patchedGrub), 0644); err != nil {
		return err
	}

	pubKeyFile := filepath.Join(tmpDir, "authorized_keys")
	if err := os.WriteFile(pubKeyFile, []byte(authorizedKey+"\n"), 0600); err != nil {
		return err
	}
	buildConfFile := filepath.Join(tmpDir, "00-build.conf")
	if err := os.WriteFile(buildConfFile, []byte("PermitRootLogin prohibit-password\nUseDNS no\n"), 0644); err != nil {
		return err
	}

	cmds := strings.Join([]string{
		"rm /boot/grub/grub.cfg",
		"write " + grubFile + " /boot/grub/grub.cfg",
		"set_inode_field /boot/grub/grub.cfg uid 0",
		"set_inode_field /boot/grub/grub.cfg gid 0",
		"set_inode_field /boot/grub/grub.cfg mode 0100644",
		"mkdir /root/.ssh",
		"set_inode_field /root/.ssh uid 0",
		"set_inode_field /root/.ssh gid 0",
		"set_inode_field /root/.ssh mode 040700",
		"rm /root/.ssh/authorized_keys",
		"write " + pubKeyFile + " /root/.ssh/authorized_keys",
		"set_inode_field /root/.ssh/authorized_keys uid 0",
		"set_inode_field /root/.ssh/authorized_keys gid 0",
		"set_inode_field /root/.ssh/authorized_keys mode 0100600",
		"rm /etc/ssh/sshd_config.d/00-build.conf",
		"write " + buildConfFile + " /etc/ssh/sshd_config.d/00-build.conf",
		"set_inode_field /etc/ssh/sshd_config.d/00-build.conf uid 0",
		"set_inode_field /etc/ssh/sshd_config.d/00-build.conf gid 0",
		"set_inode_field /etc/ssh/sshd_config.d/00-build.conf mode 0100644",
	}, "\n") + "\n"

	dbgCmd := exec.CommandContext(ctx, debugfsBin, "-w", p1Path)
	dbgCmd.Stdin = strings.NewReader(cmds)
	var dbgOut bytes.Buffer
	dbgCmd.Stdout = &dbgOut
	dbgCmd.Stderr = &dbgOut
	if err := dbgCmd.Run(); err != nil {
		return fmt.Errorf("debugfs injection failed: %w\n%s", err, dbgOut.String())
	}

	// Copy only non-hole extents of p1.ext2 back into rawDisk at p1Offset.
	in, err := os.Open(p1Path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(rawDisk, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := copySparseRange(in, 0, newP1Bytes, out, p1Offset); err != nil {
		return fmt.Errorf("writing partition 1 back: %w", err)
	}
	return nil
}

// copySparseRange copies non-zero data from src [srcOff, srcOff+length) into
// dst starting at dstOff, skipping both filesystem holes and all-zero blocks
// so dst stays sparse and avoids writing gigabytes of zeros.
func copySparseRange(src *os.File, srcOff, length int64, dst *os.File, dstOff int64) error {
	const chunkSize = 64 << 10
	buf := make([]byte, chunkSize)
	for res := range sparse.ExtentsInRange(src, srcOff, length) {
		ext, err := res.Value()
		if err != nil {
			return err
		}
		rem := ext.Length
		off := ext.Offset
		for rem > 0 {
			n := int64(len(buf))
			if rem < n {
				n = rem
			}
			got, err := io.ReadFull(src, buf[:n])
			if err != nil {
				return err
			}
			if !isAllZero(buf[:got]) {
				if _, err := dst.WriteAt(buf[:got], dstOff+(off-srcOff)); err != nil {
					return err
				}
			}
			off += int64(got)
			rem -= int64(got)
		}
	}
	return nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

var (
	grubTimeoutRE   = regexp.MustCompile(`(?m)^([ \t]*set timeout=)[0-9]+`)
	grubMultibootRE = regexp.MustCompile(`(?m)^([ \t]*multiboot[ \t]+/boot/gnumach[^\n]*)`)
)

// patchGrubCfg sets GRUB's timeout to 0 and appends console=com0 to gnumach
// multiboot lines if not already present.
func patchGrubCfg(cfg string) string {
	cfg = grubTimeoutRE.ReplaceAllString(cfg, "${1}0")
	cfg = grubMultibootRE.ReplaceAllStringFunc(cfg, func(line string) string {
		if strings.Contains(line, "console=com0") {
			return line
		}
		return strings.TrimRight(line, " \t") + " console=com0"
	})
	return cfg
}

func parseDiskSizeGB(s string) (int64, error) {
	s = strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(s)), "G"), "GB")
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 5 {
		return 0, fmt.Errorf("invalid disk-size-gb %q (must be integer >= 5)", s)
	}
	return n, nil
}

func resolveSbinTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/usr/sbin", "/sbin"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}
