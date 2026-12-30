// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package xnulinux builds an arm64 OStopia guest image running open-source XNU
// (kc-free.bin) hosted inside an arm64 Ubuntu 26.04 Linux kernel via
// AFK-surf/xnulinux (fki.ko + xnu.ko) with a PureDarwin arm64 userland and the
// xnu-agent/xnu-exec byte-channel command bridge.
//
// Strictly no Apple proprietary binaries, kexts, or frameworks are included:
// only the open-source kc-free.bin kernel collection and the open-source
// AFK-surf/PureDarwin minimal arm64 root filesystem are used.
package xnulinux

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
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
	xnulinuxVersion = "2026.12"

	// Base arm64 Linux VM: Ubuntu 26.04 LTS (ships Linux 7.0 with 4K pages and CMA).
	ubuntuReleaseDir  = "26.04/release-20261212"
	ubuntuImageName   = "ubuntu-26.04-server-cloudimg-arm64.img"
	ubuntuImageURL    = "https://cloud-images.ubuntu.com/releases/" + ubuntuReleaseDir + "/" + ubuntuImageName
	ubuntuImageSHA256 = "7fd0f52ad740e2ab1b174b3019eded655ed9334a5815098eb0e8c0056b9ee950"

	// Pinned open-source AFK-surf/xnulinux repo and v2026.12.4 release kit
	// (only apple-kc-kit/kc-free.bin is extracted from the kit).
	xnulinuxRepo   = "https://github.com/AFK-surf/xnulinux.git"
	xnulinuxCommit = "36c781aa1925d11e21da14d934e26f8cf36520c0"
	kcKitName      = "apple-kc-kit.tar.gz"
	kcKitURL       = "https://github.com/AFK-surf/xnulinux/releases/download/v2026.12.4/" + kcKitName
	kcKitSHA256    = "6261ee36d65c7cbf97e28099f602314b34cc2aadab2cc9ab094d565e77eef6ab"

	// Pinned open-source AFK-surf/PureDarwin commit whose arm64 minimal root
	// image is built on x86_64-linux by .github/workflows/build-puredarwin.yml
	// and published to ghcr.io/tailscale/ostopia/upstream-mirrors.
	pureDarwinRepo = "https://github.com/AFK-surf/PureDarwin"
	pureDarwinRev  = "b3b4b2812fdd1c5c251dc3089b5a1a9e00d29970"

	guestUser     = "darwin"
	guestPassword = "admin"
)

var (
	spec             = image.Spec{OS: "xnulinux", Version: xnulinuxVersion, Arch: "arm64"}
	pureDarwinZSTRef = "ghcr.io/tailscale/ostopia/upstream-mirrors:puredarwin-arm64-virt-minimal-" + pureDarwinRev[:12]
)

type builder struct{}

// New returns the builder for the arm64 XNU + PureDarwin (xnulinux) image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec { return spec }
func (builder) Aliases() []string {
	return []string{"xnulinux", "xnulinux-arm64", "puredarwin", "puredarwin-arm64", "xnu"}
}
func (builder) Desc() string {
	return "XNU + PureDarwin (xnulinux " + xnulinuxVersion + ", open-source only)"
}

func (builder) Register(b *buildy.Build, cfg ostopia.Config) error {
	ubuntuImg := filepath.Join(cfg.CacheRoot, "ubuntu-desktop-image", "26.04", ubuntuImageName)
	kcKitPath := filepath.Join(cfg.CacheRoot, "xnulinux", "v2026.12.4", kcKitName)

	downloads := []ostopia.DownloadSpec{
		{
			Dest:   ubuntuImg,
			URL:    ubuntuImageURL,
			SHA256: ubuntuImageSHA256,
		},
		{
			Dest:   kcKitPath,
			URL:    kcKitURL,
			SHA256: kcKitSHA256,
		},
	}
	pdZSTPath := ""
	if cfg.ExtraOr("puredarwin-img", "") == "" {
		pdZSTPath = filepath.Join(cfg.CacheRoot, "xnulinux", "puredarwin-arm64-virt-minimal-"+pureDarwinRev[:12]+".img.zst")
		downloads = append(downloads, ostopia.DownloadSpec{
			Dest:   pdZSTPath,
			OCIRef: pureDarwinZSTRef,
		})
	}

	qemubuild.RegisterLifecycle(b, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"git", "tar", "go", "zstd"},
		Downloads:    downloads,
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
		},
		UploadFiles: []string{"disk.qcow2"},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildXNULinux(ctx, tc, cfg, ubuntuImg, kcKitPath, pdZSTPath, filepath.Join(vd.Dir, "disk.qcow2"))
		},
	})
	return nil
}

func buildXNULinux(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, ubuntuImg, kcKitPath, pdZSTPath, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "xnulinux-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Resolve the PureDarwin arm64 disk image from --extra=puredarwin-img or
	// decompress the cached zstd-compressed OCI mirror artifact into tmpDir.
	pdImg := cfg.ExtraOr("puredarwin-img", "")
	if pdImg != "" {
		if _, err := os.Stat(pdImg); err != nil {
			return fmt.Errorf("puredarwin-img %q: %w", pdImg, err)
		}
		if strings.HasSuffix(pdImg, ".zst") {
			rawPD := filepath.Join(tmpDir, "puredarwin-arm64-virt-minimal.img")
			tc.Logf("decompressing %s...", filepath.Base(pdImg))
			if err := tc.Command(ctx, "zstd", "-d", "-o", rawPD, pdImg); err != nil {
				return fmt.Errorf("decompressing %s: %w", pdImg, err)
			}
			pdImg = rawPD
		}
	} else {
		pdImg = filepath.Join(tmpDir, "puredarwin-arm64-virt-minimal.img")
		tc.Logf("decompressing %s...", filepath.Base(pdZSTPath))
		if err := tc.Command(ctx, "zstd", "-d", "-o", pdImg, pdZSTPath); err != nil {
			return fmt.Errorf("decompressing %s: %w", pdZSTPath, err)
		}
	}

	diskSize := cfg.ExtraOr("disk-size", "16G")
	ramMB := cfg.ExtraOr("ram", "6144")
	cpus := cfg.ExtraOr("cpus", "4")

	// Cross-compile xnu-agent (darwin/arm64), xnu-exec (linux/arm64), and
	// cigocacher (linux/arm64) on the host.
	stageDir := filepath.Join(tmpDir, "bundle")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return err
	}
	tc.Logf("cross-compiling xnu-agent (darwin/arm64) and xnu-exec (linux/arm64)...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "./guests/xnulinux/agent/cmd/xnu-agent", filepath.Join(stageDir, "xnu-agent"), "darwin", "arm64", ""); err != nil {
		return fmt.Errorf("building xnu-agent: %w", err)
	}
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, "./guests/xnulinux/agent/cmd/xnu-exec", filepath.Join(stageDir, "xnu-exec"), "linux", "arm64", ""); err != nil {
		return fmt.Errorf("building xnu-exec: %w", err)
	}

	// Extract only kc-free.bin (open-source XNU kernel collection, zero Apple kexts).
	tc.Logf("extracting open-source kc-free.bin from %s...", kcKitName)
	kcExtract := filepath.Join(tmpDir, "kc-extract")
	if err := os.MkdirAll(kcExtract, 0o755); err != nil {
		return err
	}
	if err := tc.Command(ctx, "tar", "-xzf", kcKitPath, "-C", kcExtract, "apple-kc-kit/kc-free.bin"); err != nil {
		return fmt.Errorf("extracting kc-free.bin: %w", err)
	}
	if err := os.Rename(filepath.Join(kcExtract, "apple-kc-kit", "kc-free.bin"), filepath.Join(stageDir, "kc-free.bin")); err != nil {
		return err
	}

	// Fetch pinned AFK-surf/xnulinux sources into cache and archive into stageDir.
	xnuSrcCache := filepath.Join(cfg.CacheRoot, "xnulinux-src")
	if err := ensureGitCommit(ctx, tc, xnuSrcCache, xnulinuxRepo, xnulinuxCommit); err != nil {
		return fmt.Errorf("fetching xnulinux sources: %w", err)
	}
	xnuArchiveDir := filepath.Join(stageDir, "xnulinux")
	if err := os.MkdirAll(xnuArchiveDir, 0o755); err != nil {
		return err
	}
	if err := gitArchiveTo(ctx, xnuSrcCache, xnuArchiveDir,
		"fki-ko", "xnu-ko", "xnu-patches/include",
		"scripts/puredarwin-root.sh", "scripts/mk-puredarwin-disk.sh",
		"scripts/vm-net-up.sh", "scripts/xnulinux-boot.sh"); err != nil {
		return fmt.Errorf("archiving xnulinux sources: %w", err)
	}

	bundleTar := filepath.Join(tmpDir, "xnulinux-bundle.tar.gz")
	if err := tc.Command(ctx, "tar", "-czf", bundleTar, "-C", stageDir, "."); err != nil {
		return fmt.Errorf("packing xnulinux bundle: %w", err)
	}

	// Prepare working Ubuntu 26.04 arm64 disk and NoCloud seed ISO.
	workDisk := filepath.Join(tmpDir, "work.qcow2")
	if err := qemubuild.CopyFile(ubuntuImg, workDisk); err != nil {
		return err
	}
	if err := qemubuild.ResizeQCOW2(ctx, tc, workDisk, diskSize); err != nil {
		return err
	}

	signer, pubKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}
	userData := qemubuild.StandardUserData(guestUser, guestPassword, "/bin/bash", pubKey)
	metaData := "instance-id: xnulinux-ci-build\nlocal-hostname: xnulinux\n"
	seedISO, err := qemubuild.CreateNoCloudISO(ctx, tmpDir, metaData, userData)
	if err != nil {
		return err
	}

	// Boot #1: attach puredarwin-arm64-virt-minimal.img read-only as /dev/vdb
	// so the guest builds pd.img locally without copying 1.3 GiB over SSH.
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("booting Ubuntu 26.04 arm64 build VM (attaching PureDarwin image read-only as /dev/vdb)...")
	vm, err := qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "xnulinux-build",
		Arch:      "arm64",
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      workDisk,
		SeedISO:   seedISO,
		SSHPort:   sshPort,
		SerialLog: filepath.Join(tmpDir, "build-serial.log"),
		ExtraArgs: []string{
			"-drive", fmt.Sprintf("file=%s,format=raw,if=virtio,readonly=on", pdImg),
		},
		Out:  tc.Output(),
		Logf: tc.Logf,
	})
	if err != nil {
		return err
	}

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.PublicKeys(signer)}, 15*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}

	tc.Logf("streaming xnulinux bundle (fki-ko, xnu-ko, kc-free.bin, xnu-agent, xnu-exec) into VM...")
	if err := uploadTarball(sc, bundleTar, "/tmp/xnu-bundle", tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("uploading xnulinux bundle: %w", err)
	}

	tc.Logf("building fki.ko, xnu.ko, PureDarwin HFS+ disk, and xnulinux.service inside VM...")
	if err := qemubuild.SSHRunStdin(sc, "sudo bash -euo pipefail", guestSetupScript(), tc.Logf); err != nil {
		sc.Close()
		vm.Kill()
		return fmt.Errorf("guest setup failed: %w", err)
	}

	tc.Logf("shutting down xnulinux build VM...")
	_ = qemubuild.SSHRun(sc, "sudo systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("build QEMU exited with: %v", err)
	}

	// Boot #2: verify XNU + PureDarwin auto-boots under UEFI with 2 GiB ZONE_NORMAL
	// CMA and responds to xnu-exec over /dev/xnu-chan1 as non-root darwin user.
	verifyPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	tc.Logf("booting xnulinux-2026.12-arm64 without seed ISO to verify XNU + PureDarwin...")
	start := time.Now()
	_, _, defCPU := qemu.DefaultsForArch("arm64")
	verifyCPU := ""
	if defCPU == qemu.ARM64CPU {
		// xnulinux requires ARMv8.3 PAC; neoverse-n1 lacks PAC under TCG, and
		// -cpu max hangs EDK2 2025.11 on QEMU 10.2. neoverse-v1 provides
		// ARMv8.4 with PAC (matching Graviton3).
		verifyCPU = "neoverse-v1,pauth-impdef=on"
	}
	vm, err = qemubuild.StartVM(ctx, qemubuild.VMConfig{
		Name:      "xnulinux-verify",
		Arch:      "arm64",
		CPU:       verifyCPU,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      workDisk,
		SSHPort:   verifyPort,
		SerialLog: filepath.Join(tmpDir, "verify-serial.log"),
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}
	sc, err = qemubuild.WaitForSSH(ctx, verifyPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 15*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("verify SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))

	for _, cmd := range []string{
		"uname -a",
		"grep -E 'CmaTotal|CmaFree' /proc/meminfo",
		"systemctl is-active xnulinux.service || (sudo journalctl -u xnulinux.service -n 40 --no-pager; sudo dmesg | tail -40; exit 1)",
		"xnu-exec -wait-hello 480 -v -- /bin/sh -c 'uname -a' | grep -q Darwin || (sudo systemctl status xnulinux.service --no-pager; sudo journalctl -u xnulinux.service -n 40 --no-pager; sudo dmesg | grep -aE 'fki|xnu|cma' | tail -40; exit 1)",
		"xnu-exec -- /bin/sh -c 'uname -a'",
		"xnu-exec -- /bin/sh -c 'id; ls /'",
		"df -h /",
	} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	_ = qemubuild.SSHRun(sc, "sudo systemctl poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("verify QEMU exited with: %v", err)
	}

	tc.Logf("compacting QCOW2 -> %s...", outQCOW2)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "qcow2", "-O", "qcow2", "-o", "compression_type=zstd", workDisk, outQCOW2); err != nil {
		return err
	}
	if fi, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("built %s (%s)", outQCOW2, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func guestSetupScript() string {
	return `
cloud-init status --wait >/dev/null || true

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
	build-essential "linux-headers-$(uname -r)" \
	hfsprogs gdisk dnsmasq-base iptables python3 git curl sudo bc ca-certificates

# Install open-source XNU kernel collection (kc-free.bin) and agent binaries.
install -d /lib/firmware/xnu /opt/xnulinux /usr/local/bin /usr/local/sbin
install -m 0644 /tmp/xnu-bundle/kc-free.bin /lib/firmware/xnu/kc-free.bin
install -m 0755 /tmp/xnu-bundle/xnu-agent /usr/local/bin/xnu-agent
install -m 0755 /tmp/xnu-bundle/xnu-exec /usr/local/bin/xnu-exec
cp -a /tmp/xnu-bundle/xnulinux/. /opt/xnulinux/

# Prebuild fki.ko and xnu.ko against the installed Linux 7.0 kernel so boot is instant.
K="/lib/modules/$(uname -r)/build"
make -s -C "$K" M=/opt/xnulinux/fki-ko modules
make -s -C "$K" M=/opt/xnulinux/xnu-ko KBUILD_EXTRA_SYMBOLS=/opt/xnulinux/fki-ko/Module.symvers modules
ls -lh /opt/xnulinux/fki-ko/fki.ko /opt/xnulinux/xnu-ko/xnu.ko

# Extract PureDarwin root from read-only /dev/vdb, inject xnu-agent launchd
# daemon, and build a 2 GiB journaled HFS+ disk image (/opt/xnulinux/pd.img).
PD_WORK=$(mktemp -d)
trap 'rm -rf "$PD_WORK"' EXIT
bash /opt/xnulinux/scripts/puredarwin-root.sh /dev/vdb "$PD_WORK/root.tar.gz"
mkdir -p "$PD_WORK/r"
tar -C "$PD_WORK/r" -xzf "$PD_WORK/root.tar.gz"
install -d "$PD_WORK/r/usr/local/bin" "$PD_WORK/r/System/Library/LaunchDaemons"
install -m 0755 -o 0 -g 0 /usr/local/bin/xnu-agent "$PD_WORK/r/usr/local/bin/xnu-agent"
cat > "$PD_WORK/r/System/Library/LaunchDaemons/org.ostopia.xnu-agent.plist" << 'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>org.ostopia.xnu-agent</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/local/bin/xnu-agent</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>/dev/console</string>
	<key>StandardErrorPath</key>
	<string>/dev/console</string>
</dict>
</plist>
PLIST
chown 0:0 "$PD_WORK/r/System/Library/LaunchDaemons/org.ostopia.xnu-agent.plist"
chmod 0644 "$PD_WORK/r/System/Library/LaunchDaemons/org.ostopia.xnu-agent.plist"

tar -C "$PD_WORK/r" --numeric-owner -czf "$PD_WORK/root-agent.tar.gz" .
bash /opt/xnulinux/scripts/mk-puredarwin-disk.sh "$PD_WORK/root-agent.tar.gz" /opt/xnulinux/pd.img 2g > /opt/xnulinux/pd.conf
cat /opt/xnulinux/pd.conf

# Allow non-root darwin user to talk to /dev/xnu-chan1 via xnu-exec.
cat > /etc/udev/rules.d/90-xnulinux.rules << 'UDEV'
KERNEL=="xnu-chan*", MODE="0666"
UDEV

# Install fast auto-boot script and systemd unit using CMA reserve_mb=2048
# (portable across QEMU, thv-kvm, and thv-nitro with zero hardcoded addresses).
cat > /usr/local/sbin/ostopia-xnulinux-start << 'START'
#!/bin/bash
set -euo pipefail
source /opt/xnulinux/pd.conf
dmesg -n 2 || true

# Load prebuilt fki.ko with 1920 MiB reserved from CMA (allocated via cma=2048M@0x100000000-0x10000000000).
if [ ! -d /sys/module/fki ]; then
	insmod /opt/xnulinux/fki-ko/fki.ko reserve_mb=1920
fi
chmod 0666 /dev/xnu-chan* 2>/dev/null || true

bash /opt/xnulinux/scripts/vm-net-up.sh || true

# Move Linux device IRQs off XNU's CPUs (0..CPUS-1) when more than CPUS exist.
CPUS=2
NCPU=$(nproc --all)
if [ "$NCPU" -le 2 ]; then
	CPUS=1
fi
if [ "$NCPU" -gt "$CPUS" ]; then
	MASK=$(python3 -c "
m = ((1 << $NCPU) - 1) & ~((1 << $CPUS) - 1)
print(format(m, 'x'))")
	echo "$MASK" > /proc/irq/default_smp_affinity 2>/dev/null || true
	for f in /proc/irq/*/smp_affinity; do
		echo "$MASK" > "$f" 2>/dev/null || true
	done
fi

: > /var/tmp/xnu-input
: > /var/tmp/xnu-fb.raw
rm -f /var/tmp/xnu-keystore.bin
truncate -s 1M /var/tmp/xnu-keystore.bin

ID=$(printf %s "$BOOT_UUID" | sha256sum | tr a-f A-F)
SERIAL="XN${ID:0:10}"
ECID="0x${ID:10:12}"

exec insmod /opt/xnulinux/xnu-ko/xnu.ko \
	mode=3 cpus="$CPUS" ram_mb=1536 \
	image=xnu/kc-free.bin \
	disk=/opt/xnulinux/pd.img \
	root_uuid="$ROOT_UUID" boot_uuid="$BOOT_UUID" preboot_uuid="$BOOT_UUID" \
	input_in=/var/tmp/xnu-input fb_dump=/var/tmp/xnu-fb.raw keystore=/var/tmp/xnu-keystore.bin \
	bootargs="amfi_get_out_of_my_way=1 lp-sip0=2050 bt-transport-override=10" \
	serial="$SERIAL" ecid="$ECID"
START
chmod 0755 /usr/local/sbin/ostopia-xnulinux-start

cat > /etc/systemd/system/xnulinux.service << 'UNIT'
[Unit]
Description=Hosted XNU + PureDarwin (xnulinux)
After=local-fs.target network.target

[Service]
Type=simple
ExecStart=/usr/local/sbin/ostopia-xnulinux-start
ExecStop=/bin/bash -c 'if [ -e /sys/module/xnu/parameters/stop_run ]; then echo 1 > /sys/module/xnu/parameters/stop_run; fi'
TimeoutStopSec=15
Restart=no

[Install]
WantedBy=multi-user.target
UNIT
systemctl enable xnulinux.service

# Reserve 2048 MiB CMA strictly inside ZONE_NORMAL (>= 4 GiB, never crossing the
# 4 GiB ZONE_DMA32/ZONE_NORMAL boundary; nokaslr keeps the kernel image in low
# RAM so ZONE_NORMAL stays unfragmented on QEMU, thv-kvm, and Nitro with 6+ GiB RAM).
mkdir -p /etc/default/grub.d
cat > /etc/default/grub.d/90-xnulinux.cfg << 'GRUBCFG'
GRUB_TIMEOUT=0
GRUB_CMDLINE_LINUX_DEFAULT="console=ttyAMA0,115200 nokaslr cma=2048M@0x100000000-0x10000000000"
GRUBCFG
update-grub

# Configure darwin CI user with passwordless sudo and password SSH.
echo '` + guestUser + ` ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/90-ci
chmod 0440 /etc/sudoers.d/90-ci

mkdir -p /etc/ssh/sshd_config.d
rm -f /etc/ssh/sshd_config.d/50-cloud-init.conf
printf 'PasswordAuthentication yes\nUseDNS no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/10-ci.conf
rm -f /home/` + guestUser + `/.ssh/authorized_keys /root/.ssh/authorized_keys
touch /etc/cloud/cloud-init.disabled

# Clean build artifacts and apt caches.
rm -rf /tmp/xnu-bundle /var/lib/apt/lists/*
apt-get clean
sync
`
}

func ensureGitCommit(ctx context.Context, tc *buildy.TargetContext, cacheDir, repoURL, commit string) error {
	if _, err := os.Stat(filepath.Join(cacheDir, ".git")); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(cacheDir), 0o755); err != nil {
			return err
		}
		if err := tc.Command(ctx, "git", "init", cacheDir); err != nil {
			return err
		}
		if err := tc.Command(ctx, "git", "-C", cacheDir, "remote", "add", "origin", repoURL); err != nil {
			return err
		}
	}
	if err := exec.CommandContext(ctx, "git", "-C", cacheDir, "cat-file", "-e", commit+"^{commit}").Run(); err != nil {
		if err := tc.Command(ctx, "git", "-C", cacheDir, "fetch", "--depth=1", "origin", commit); err != nil {
			return err
		}
	}
	return tc.Command(ctx, "git", "-C", cacheDir, "checkout", "--force", commit)
}

func gitArchiveTo(ctx context.Context, repo, dest string, paths ...string) error {
	args := append([]string{"-C", repo, "archive", "HEAD", "--"}, paths...)
	gitCmd := exec.CommandContext(ctx, "git", args...)
	tarCmd := exec.CommandContext(ctx, "tar", "-xf", "-", "-C", dest)
	pipe, err := gitCmd.StdoutPipe()
	if err != nil {
		return err
	}
	tarCmd.Stdin = pipe
	var gitErr, tarErr bytes.Buffer
	gitCmd.Stderr = &gitErr
	tarCmd.Stderr = &tarErr
	if err := tarCmd.Start(); err != nil {
		return err
	}
	if err := gitCmd.Run(); err != nil {
		return fmt.Errorf("git archive: %w (%s)", err, gitErr.String())
	}
	if err := tarCmd.Wait(); err != nil {
		return fmt.Errorf("tar extract: %w (%s)", err, tarErr.String())
	}
	return nil
}

func uploadTarball(sc *ssh.Client, localTar, remoteDir string, logf func(string, ...any)) error {
	f, err := os.Open(localTar)
	if err != nil {
		return err
	}
	defer f.Close()

	sess, err := sc.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	sess.Stdin = f
	var out bytes.Buffer
	sess.Stdout = &out
	sess.Stderr = &out
	cmd := fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -xzf - -C %s", remoteDir, remoteDir, remoteDir)
	if err := sess.Run(cmd); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out.String()))
	}
	if s := strings.TrimSpace(out.String()); s != "" {
		logf("%s", s)
	}
	return nil
}
