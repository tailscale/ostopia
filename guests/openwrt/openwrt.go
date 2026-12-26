// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package openwrt builds an OpenWrt (x86_64) QCOW2 image for QEMU-based CI VMs
// (and UEFI guests such as AWS Nitro Sandboxes) from OpenWrt's official
// ext4-combined-efi image.
//
// It expands the root partition offline, boots the image in QEMU, drives the
// serial console to configure OpenWrt's standard UCI/netifd networking for DHCP
// on lan (disabling dnsmasq's DHCP server on lan), sets the root password for
// Dropbear SSH, installs common packages (including kmod-tun, git, curl, and
// ca-bundle), zeroes the GRUB timeout, and verifies the result on a second boot
// over SSH.
package openwrt

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

const (
	openwrtVersion   = "25.12.6"
	imageNameAMD64   = "openwrt-" + openwrtVersion + "-x86-64-generic-ext4-combined-efi.img.gz"
	imageURLAMD64    = "https://downloads.openwrt.org/releases/" + openwrtVersion + "/targets/x86/64/" + imageNameAMD64
	imageSHA256AMD64 = "1ef06b324d04490a90de26d6f2a292111854f05e3c946648fad70c339b52f739"

	imageNameARM64   = "openwrt-" + openwrtVersion + "-armsr-armv8-generic-ext4-combined-efi.img.gz"
	imageURLARM64    = "https://downloads.openwrt.org/releases/" + openwrtVersion + "/targets/armsr/armv8/" + imageNameARM64
	imageSHA256ARM64 = "77a3802b583a6964ccb868c80f83a6ea0eb5847d3835350b5f0bcbf6f141d1d3"

	// user and password are the CI guest's login credentials.
	user     = "root"
	password = "admin"
)

type builder struct {
	arch string
}

// New returns the builder for the OpenWrt amd64 QEMU CI guest image.
func New() ostopia.Builder { return builder{arch: "amd64"} }

// NewARM64 returns the builder for the OpenWrt arm64 QEMU CI guest image.
func NewARM64() ostopia.Builder { return builder{arch: "arm64"} }

func (b builder) Spec() image.Spec {
	return image.Spec{OS: "linux", Distro: "openwrt", Version: "25.12", Arch: b.arch}
}

func (b builder) Aliases() []string {
	if b.arch == "arm64" {
		return []string{"openwrt-arm64", "openwrt-25.12-arm64"}
	}
	return []string{"openwrt", "openwrt-25.12"}
}

func (b builder) Desc() string {
	return "OpenWrt " + openwrtVersion + " (" + b.arch + ") QEMU guest image"
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	imgName, imgURL, imgSHA := imageNameAMD64, imageURLAMD64, imageSHA256AMD64
	if b.arch == "arm64" {
		imgName, imgURL, imgSHA = imageNameARM64, imageURLARM64, imageSHA256ARM64
	}
	baseImage := filepath.Join(cfg.CacheRoot, "openwrt-image", openwrtVersion, imgName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"e2fsck", "resize2fs"},
		Downloads: []ostopia.DownloadSpec{
			{Dest: baseImage, URL: imgURL, SHA256: imgSHA},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, b.arch, baseImage, vd)
		},
	})
	return nil
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, arch, baseImage string, vd *ostopia.VersionDir) error {
	diskSizeGBStr := cfg.ExtraOr("disk-size-gb", "4")
	diskSizeGB, err := strconv.ParseInt(diskSizeGBStr, 10, 64)
	if err != nil || diskSizeGB < 1 {
		return fmt.Errorf("disk-size-gb must be an integer >= 1 (got %q)", diskSizeGBStr)
	}
	ramMB := cfg.ExtraOr("ram", "1024")
	cpus := cfg.ExtraOr("cpus", "2")

	tmpDir, err := os.MkdirTemp("", "openwrt-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Cross-compile cigocacher (the GOCACHEPROG client) for the guest before
	// touching QEMU so any compile error fails fast.
	cacherOut := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher (linux/%s)", arch)
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, "linux", arch, ""); err != nil {
		return fmt.Errorf("cross-compiling cigocacher: %w", err)
	}

	rawPath := filepath.Join(tmpDir, "disk.raw")
	tc.Logf("extracting and expanding disk image to %dG...", diskSizeGB)
	if err := extractAndExpandGPT(ctx, tc, baseImage, rawPath, tmpDir, diskSizeGB<<30); err != nil {
		return err
	}

	work := filepath.Join(tmpDir, "disk.qcow2")
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-f", "raw", "-O", "qcow2", rawPath, work); err != nil {
		return fmt.Errorf("converting raw image to qcow2: %w", err)
	}
	_ = os.Remove(rawPath)

	if err := configure(ctx, tc, arch, tmpDir, work, cacherOut, ramMB, cpus); err != nil {
		return err
	}
	if err := verify(ctx, tc, arch, tmpDir, work, ramMB, cpus); err != nil {
		return err
	}

	// Rewrite the image without the space that deleted files left.
	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	if err := qemubuild.CompactQCOW2(ctx, tc, work, outDisk); err != nil {
		return fmt.Errorf("compacting disk image: %w", err)
	}
	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("done: %s (%s)", outDisk, qemubuild.FormatSize(fi.Size()))
	return nil
}

// extractAndExpandGPT gunzips OpenWrt's combined-efi image to dst, marks GPT
// partition 1 as an EFI System Partition (keeping LegacyBIOSBootable set so
// both SeaBIOS and UEFI boot the same disk), extends GPT partition 2
// (OpenWrt's rootfs) to fill sizeBytes, writes valid primary and backup GPT
// headers, and resizes the ext4 filesystem offline.
func extractAndExpandGPT(ctx context.Context, tc *buildy.TargetContext, src, dst, tmpDir string, sizeBytes int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer gz.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer out.Close()

	origSize, err := io.Copy(out, gz)
	if err != nil {
		return err
	}

	var mbr [512]byte
	if _, err := out.ReadAt(mbr[:], 0); err != nil {
		return err
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA {
		return fmt.Errorf("unexpected MBR signature: %02x %02x", mbr[510], mbr[511])
	}

	var hdr [512]byte
	if _, err := out.ReadAt(hdr[:], 512); err != nil {
		return err
	}
	if string(hdr[:8]) != "EFI PART" {
		return fmt.Errorf("expected GPT header at LBA 1, got %q", hdr[:8])
	}
	hdrSize := binary.LittleEndian.Uint32(hdr[12:16])
	if hdrSize < 92 || hdrSize > 512 {
		return fmt.Errorf("unexpected GPT header size: %d", hdrSize)
	}
	entriesLBA := binary.LittleEndian.Uint64(hdr[72:80])
	numEntries := binary.LittleEndian.Uint32(hdr[80:84])
	entrySize := binary.LittleEndian.Uint32(hdr[84:88])
	if entrySize < 128 || numEntries < 2 {
		return fmt.Errorf("unexpected GPT entry layout: count=%d size=%d", numEntries, entrySize)
	}
	entriesBytes := int(numEntries * entrySize)
	entriesSectors := uint64((entriesBytes + 511) / 512)
	entries := make([]byte, entriesSectors*512)
	if _, err := out.ReadAt(entries, int64(entriesLBA)*512); err != nil {
		return err
	}

	// Mark partition 1 (OpenWrt's FAT boot partition with \EFI\BOOT\BOOTX64.EFI)
	// with the standard EFI System Partition type GUID
	// (C12A7328-F81F-11D2-BA4B-00A0C93EC93B).
	espGUID := []byte{0x28, 0x73, 0x2a, 0xc1, 0x1f, 0xf8, 0xd2, 0x11, 0xba, 0x4b, 0x00, 0xa0, 0xc9, 0x3e, 0xc9, 0x3b}
	copy(entries[0:16], espGUID)

	p2 := entries[entrySize : 2*entrySize]
	startLBA := binary.LittleEndian.Uint64(p2[32:40])
	origEndLBA := binary.LittleEndian.Uint64(p2[40:48])
	if startLBA == 0 || origEndLBA < startLBA {
		return fmt.Errorf("invalid GPT partition 2 range: %d..%d", startLBA, origEndLBA)
	}

	totalSectors := uint64(sizeBytes / 512)
	if totalSectors <= entriesSectors+2 {
		return fmt.Errorf("disk size %d bytes too small for GPT layout", sizeBytes)
	}
	backupEntriesLBA := totalSectors - 1 - entriesSectors
	lastUsableLBA := backupEntriesLBA - 1
	if lastUsableLBA <= startLBA {
		return fmt.Errorf("disk size too small for GPT partition 2 starting at sector %d", startLBA)
	}

	part2Offset := int64(startLBA) * 512
	origPart2Bytes := int64(origEndLBA-startLBA+1) * 512
	if part2Offset+origPart2Bytes > origSize {
		origPart2Bytes = origSize - part2Offset
	}
	newPart2Bytes := int64(lastUsableLBA-startLBA+1) * 512

	// Copy partition 2 to a standalone file, run e2fsck and resize2fs offline,
	// then write it back at partition 2's offset.
	p2File := filepath.Join(tmpDir, "part2.ext4")
	defer os.Remove(p2File)

	p2Out, err := os.OpenFile(p2File, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(p2Out, io.NewSectionReader(out, part2Offset, origPart2Bytes)); err != nil {
		p2Out.Close()
		return err
	}
	if err := p2Out.Truncate(newPart2Bytes); err != nil {
		p2Out.Close()
		return err
	}
	if err := p2Out.Close(); err != nil {
		return err
	}

	// e2fsck exits 0 (clean) or 1 (errors fixed).
	fsck := exec.CommandContext(ctx, sbinTool("e2fsck"), "-f", "-y", p2File)
	fsck.Stdout = tc.Output()
	fsck.Stderr = tc.Output()
	if err := fsck.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck %s: %w", p2File, err)
		}
	}
	if err := tc.Command(ctx, sbinTool("resize2fs"), p2File); err != nil {
		return fmt.Errorf("resize2fs %s: %w", p2File, err)
	}

	if err := out.Truncate(sizeBytes); err != nil {
		return err
	}

	// Update protective/hybrid MBR entries for the expanded disk size.
	for i := range 4 {
		pe := mbr[446+i*16 : 446+(i+1)*16]
		pType := pe[4]
		if pType == 0xEE {
			pmbrSectors := min(totalSectors-1, 0xFFFF_FFFF)
			binary.LittleEndian.PutUint32(pe[12:16], uint32(pmbrSectors))
		} else if i == 1 && pType != 0 {
			pe[5], pe[6], pe[7] = 0xFE, 0xFF, 0xFF
			mbrStart := uint64(binary.LittleEndian.Uint32(pe[8:12]))
			if lastUsableLBA >= mbrStart {
				mbrSecs := min(lastUsableLBA-mbrStart+1, 0xFFFF_FFFF)
				binary.LittleEndian.PutUint32(pe[12:16], uint32(mbrSecs))
			}
		}
	}
	if _, err := out.WriteAt(mbr[:], 0); err != nil {
		return err
	}

	// Update GPT partition 2 ending LBA and rewrite primary and backup GPT tables.
	binary.LittleEndian.PutUint64(p2[40:48], lastUsableLBA)
	entriesCRC := crc32.ChecksumIEEE(entries[:entriesBytes])

	binary.LittleEndian.PutUint64(hdr[24:32], 1)
	binary.LittleEndian.PutUint64(hdr[32:40], totalSectors-1)
	binary.LittleEndian.PutUint64(hdr[48:56], lastUsableLBA)
	binary.LittleEndian.PutUint64(hdr[72:80], entriesLBA)
	binary.LittleEndian.PutUint32(hdr[88:92], entriesCRC)
	binary.LittleEndian.PutUint32(hdr[16:20], 0)
	binary.LittleEndian.PutUint32(hdr[16:20], crc32.ChecksumIEEE(hdr[:hdrSize]))

	if _, err := out.WriteAt(hdr[:], 512); err != nil {
		return err
	}
	if _, err := out.WriteAt(entries, int64(entriesLBA)*512); err != nil {
		return err
	}

	var backupHdr [512]byte
	copy(backupHdr[:], hdr[:])
	binary.LittleEndian.PutUint64(backupHdr[24:32], totalSectors-1)
	binary.LittleEndian.PutUint64(backupHdr[32:40], 1)
	binary.LittleEndian.PutUint64(backupHdr[72:80], backupEntriesLBA)
	binary.LittleEndian.PutUint32(backupHdr[16:20], 0)
	binary.LittleEndian.PutUint32(backupHdr[16:20], crc32.ChecksumIEEE(backupHdr[:hdrSize]))

	if _, err := out.WriteAt(entries, int64(backupEntriesLBA)*512); err != nil {
		return err
	}
	if _, err := out.WriteAt(backupHdr[:], int64(totalSectors-1)*512); err != nil {
		return err
	}

	p2In, err := os.Open(p2File)
	if err != nil {
		return err
	}
	defer p2In.Close()
	if _, err := out.Seek(part2Offset, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(out, p2In); err != nil {
		return err
	}
	return out.Close()
}

// sbinTool resolves name from $PATH, or from /usr/sbin and /sbin when those
// directories are not in $PATH (as on Amazon Linux build agents).
func sbinTool(name string) string {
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

// configure boots the OpenWrt image, sets up UCI/netifd DHCP and Dropbear SSH
// over the serial console, then finishes package installation over SSH.
func configure(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, cacherOut, ramMB, cpus string) error {
	vm, port, err := startVM(ctx, tc, arch, tmpDir, "openwrt-build", work, ramMB, cpus)
	if err != nil {
		return err
	}
	defer vm.kill()
	con := vm.con

	// Wait for OpenWrt to finish booting and activate the serial console.
	if _, err := con.waitFor(ctx, "Please press Enter to activate this console.", 8*time.Minute); err != nil {
		return err
	}
	// Give init a moment to settle before interacting.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}
	if err := con.send(""); err != nil {
		return err
	}
	if _, err := con.waitFor(ctx, "root@", 30*time.Second); err != nil {
		return err
	}

	// Configure OpenWrt's standard UCI/netifd networking so lan acquires an
	// address via DHCP instead of static 192.168.1.1, and disable dnsmasq's
	// DHCP server on lan so it does not serve leases onto guestnet.
	consoleCmds := []string{
		"uci delete network.lan.ipaddr || true",
		"uci delete network.lan.netmask || true",
		"uci set network.lan.proto='dhcp'",
		"uci set dhcp.lan.ignore='1'",
		"uci commit network",
		"uci commit dhcp",
		"printf '" + password + "\\n" + password + "\\n' | passwd root",
		"/etc/init.d/dnsmasq restart",
		"/etc/init.d/network restart",
	}
	for _, c := range consoleCmds {
		if err := con.run(ctx, c); err != nil {
			return err
		}
	}

	sc, err := qemubuild.WaitForSSH(ctx, port, user, []ssh.AuthMethod{ssh.Password(password)}, 3*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available: %w", err)
	}
	defer sc.Close()

	if err := qemubuild.SSHRun(sc, "mkdir -p /usr/local/bin /etc/profile.d", tc.Logf); err != nil {
		return fmt.Errorf("creating /usr/local/bin: %w", err)
	}
	if err := qemubuild.SSHCopy(sc, cacherOut, "/usr/local/bin/cigocacher"); err != nil {
		return fmt.Errorf("copying cigocacher: %w", err)
	}

	setupScript := `
set -eu
chmod 0755 /usr/local/bin/cigocacher
printf 'export GOCACHEPROG="/usr/local/bin/cigocacher --cigocached-url=http://169.254.169.254:31364"\n' > /etc/profile.d/cigocacher.sh

# Install packages commonly needed for testing Tailscale and cloning repos.
if command -v apk >/dev/null 2>&1; then
	apk update
	apk add kmod-tun ca-bundle curl git
else
	opkg update
	opkg install kmod-tun ca-bundle curl git
fi

# Zero GRUB's boot countdown so CI VMs boot right away on both BIOS and UEFI.
mkdir -p /mnt/boot
mount /dev/vda1 /mnt/boot
for cfg in /mnt/boot/boot/grub/grub.cfg /mnt/boot/efi/boot/grub.cfg /mnt/boot/EFI/BOOT/grub.cfg; do
	if [ -f "$cfg" ]; then
		sed -i 's/set timeout=.*/set timeout="0"/' "$cfg"
	fi
done
umount /mnt/boot
rmdir /mnt/boot
sync
`
	tc.Logf("running setup script over SSH...")
	if err := qemubuild.SSHRunStdin(sc, "sh", setupScript, tc.Logf); err != nil {
		return fmt.Errorf("setup script failed: %w", err)
	}

	tc.Logf("shutting down OpenWrt...")
	_ = qemubuild.SSHRun(sc, "poweroff", tc.Logf)
	sc.Close()
	return vm.wait(ctx, 2*time.Minute)
}

// verify boots the configured image again and checks SSH, networking, and
// installed packages.
func verify(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, work, ramMB, cpus string) error {
	tc.Logf("booting the result to verify...")
	start := time.Now()
	vm, port, err := startVM(ctx, tc, arch, tmpDir, "openwrt-verify", work, ramMB, cpus)
	if err != nil {
		return err
	}
	defer vm.kill()

	sc, err := qemubuild.WaitForSSH(ctx, port, user, []ssh.AuthMethod{ssh.Password(password)}, 8*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("SSH not available after setup: %w", err)
	}
	defer sc.Close()

	tc.Logf("SSH ready after %v", time.Since(start).Round(time.Millisecond))
	for _, c := range []string{
		"cat /etc/openwrt_release",
		"df -h /",
		"git --version",
		"uci get network.lan.proto",
		"ls -l /dev/net/tun",
	} {
		tc.Logf("  $ %s", c)
		if err := qemubuild.SSHRun(sc, c, tc.Logf); err != nil {
			return fmt.Errorf("check %q failed: %w", c, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "poweroff", tc.Logf)
	sc.Close()
	return vm.wait(ctx, 2*time.Minute)
}

// buildVM is a running build VM paired with its serial console.
type buildVM struct {
	vm      *qemubuild.VM
	con     *console
	logf    func(string, ...any)
	stopped bool
}

// startVM boots work in QEMU with a dynamically allocated SSH port and connects
// to its serial console.
func startVM(ctx context.Context, tc *buildy.TargetContext, arch, tmpDir, name, work, ramMB, cpus string) (*buildVM, int, error) {
	port, err := qemubuild.FreeTCPPort()
	if err != nil {
		return nil, 0, err
	}
	sock := filepath.Join(tmpDir, name+".sock")
	tc.Logf("booting %s (%s)...", name, arch)
	bin, machine, cpu := qemu.BootDefaultsForArch(arch)
	args := []string{
		"-name", name,
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ramMB,
		"-nodefaults",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", work),
		"-device", "virtio-blk-pci,drive=hd0",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", port),
		"-chardev", fmt.Sprintf("socket,id=ser0,path=%s,server=on,wait=on", sock),
		"-serial", "chardev:ser0",
		"-display", "none",
	}
	if arch == "arm64" {
		fw := qemu.FindARM64Firmware()
		if fw == "" {
			return nil, 0, errors.New("arm64 UEFI firmware not found (install qemu-efi-aarch64)")
		}
		args = append(args, "-bios", fw)
	}
	vm, err := qemubuild.StartRawVM(ctx, bin, args, "", tc.Output(), tc.Logf)
	if err != nil {
		return nil, 0, err
	}
	bv := &buildVM{vm: vm, logf: tc.Logf}
	for {
		c, err := net.Dial("unix", sock)
		if err == nil {
			bv.con = newConsole(c, tc.Logf)
			return bv, port, nil
		}
		select {
		case err := <-vm.Done:
			bv.stopped = true
			return nil, 0, fmt.Errorf("QEMU exited before its console connected: %v", err)
		case <-ctx.Done():
			bv.kill()
			return nil, 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// wait waits up to timeout for the VM to power off.
func (v *buildVM) wait(ctx context.Context, timeout time.Duration) error {
	if v.stopped {
		return nil
	}
	select {
	case err := <-v.vm.Done:
		v.stopped = true
		if v.con != nil {
			_ = v.con.Close()
		}
		if err != nil {
			v.logf("QEMU exited with error: %v", err)
		}
		return nil
	case <-ctx.Done():
		v.kill()
		return ctx.Err()
	case <-time.After(timeout):
		v.kill()
		return fmt.Errorf("VM did not power off within %v", timeout)
	}
}

// kill stops QEMU and waits for it to exit.
func (v *buildVM) kill() {
	if v.stopped {
		return
	}
	v.vm.Kill()
	<-v.vm.Done
	v.stopped = true
	if v.con != nil {
		_ = v.con.Close()
	}
}

// console is a guest's serial console.
type console struct {
	c    net.Conn
	logf func(string, ...any)

	mu   sync.Mutex
	cond *sync.Cond
	buf  bytes.Buffer // output since the last send
	err  error        // read error, once set
}

func newConsole(c net.Conn, logf func(string, ...any)) *console {
	con := &console{c: c, logf: logf}
	con.cond = sync.NewCond(&con.mu)
	go con.read()
	return con
}

func (con *console) Close() error { return con.c.Close() }

func (con *console) read() {
	br := bufio.NewReader(con.c)
	var line []byte
	for {
		b, err := br.ReadByte()
		con.mu.Lock()
		if err != nil {
			con.err = err
			con.cond.Broadcast()
			con.mu.Unlock()
			return
		}
		con.buf.WriteByte(b)
		con.cond.Broadcast()
		con.mu.Unlock()
		switch b {
		case '\n':
			con.logf("console: %s", strings.TrimRight(string(line), "\r"))
			line = line[:0]
		default:
			line = append(line, b)
		}
	}
}

// send types s and Enter, discarding the output so far.
func (con *console) send(s string) error {
	con.mu.Lock()
	con.buf.Reset()
	con.mu.Unlock()
	if _, err := io.WriteString(con.c, s+"\r"); err != nil {
		return fmt.Errorf("writing to console: %w", err)
	}
	return nil
}

// waitFor waits up to timeout for the console to print substr since the last
// send, and returns that output.
func (con *console) waitFor(ctx context.Context, substr string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(timeout, func() {
		con.mu.Lock()
		con.cond.Broadcast()
		con.mu.Unlock()
	})
	defer timer.Stop()
	stop := context.AfterFunc(ctx, func() {
		con.mu.Lock()
		con.cond.Broadcast()
		con.mu.Unlock()
	})
	defer stop()

	con.mu.Lock()
	defer con.mu.Unlock()
	for !bytes.Contains(con.buf.Bytes(), []byte(substr)) {
		if con.err != nil {
			return "", fmt.Errorf("waiting for %q on the console: %w", substr, con.err)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("waiting for %q on the console: timed out after %v", substr, timeout)
		}
		con.cond.Wait()
	}
	return con.buf.String(), nil
}

// run runs cmd at the serial console's shell and returns an error if it exits
// non-zero.
func (con *console) run(ctx context.Context, cmd string) error {
	const marker = "__CIDONE__"
	con.logf("  console$ %s", cmd)
	// Split the marker in shell syntax so the echoed command line does not
	// match waitFor before cmd actually finishes.
	if err := con.send(cmd + `; echo "__CIDONE""__ $?"`); err != nil {
		return err
	}
	out, err := con.waitFor(ctx, marker+" ", 2*time.Minute)
	if err != nil {
		return err
	}
	// Wait until the newline after the exit status arrives.
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(out[strings.LastIndex(out, marker+" "):], "\n") {
		if time.Now().After(deadline) {
			return fmt.Errorf("console command %q: timed out waiting for status newline", cmd)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		con.mu.Lock()
		out = con.buf.String()
		readErr := con.err
		con.mu.Unlock()
		if readErr != nil && !strings.Contains(out[strings.LastIndex(out, marker+" "):], "\n") {
			return fmt.Errorf("console command %q: %w", cmd, readErr)
		}
	}
	i := strings.LastIndex(out, marker+" ")
	rest := out[i+len(marker)+1:]
	status := strings.TrimSpace(strings.SplitN(rest, "\n", 2)[0])
	if status != "0" {
		return fmt.Errorf("console command %q failed: status %q", cmd, status)
	}
	return nil
}
