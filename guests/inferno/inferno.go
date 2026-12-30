// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package inferno builds a native Inferno OS (4th Edition, 386) Multiboot1
// kernel and VirtIO 1.0 kfs QCOW2 image for QEMU, thv-kvm, and AWS Nitro
// Sandboxes.
//
// It downloads a pinned upstream inferno-os source tarball, applies the
// embedded OStopia patch (Multiboot1 relocation/cmdline, APIC MSI-X, modern
// VirtIO 1.0 PCI net and block drivers, Bochs VBE DISPI VGA for optional
// wm/wm GUI, and a pure-Limbo SSH-2 + SFTP v3 server), compiles the native
// 386 kernel and userland inside a Docker container, builds a 128 MiB kfs
// root disk offline with headless emu-g, and verifies live SSH over VirtIO 1.0.
package inferno

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	_ "embed"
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

//go:embed inferno-ostopia.patch
var infernoPatch []byte

const (
	infernoVersion = "4e"
	infernoCommit  = "36616fe590c21a8d04981dcce15db66639f7bbd7"
	tarballName    = "inferno-os-" + infernoCommit + ".tar.gz"
	tarballURL     = "https://github.com/inferno-os/inferno-os/archive/" + infernoCommit + ".tar.gz"
	tarballSHA256  = "f211e1eb3b035d4d4ce472ea0ea5b2f353fd8e76f8d071a77c76d079751deedf"

	guestUser      = "inferno"
	guestPassword  = "admin"
	kernelFile     = "iostopia"
	plan9iniFile   = "plan9.ini"
	plan9iniBody   = "console=0\n*ncpu=1\n"
	dockerImageTag = "ostopia-inferno-build:1"
)

var spec = image.Spec{OS: "inferno", Version: infernoVersion, Arch: "386"}

type builder struct{}

// New returns the builder for the native Inferno OS (4e 386) CI guest image.
func New() ostopia.Builder { return builder{} }

func (builder) Spec() image.Spec  { return spec }
func (builder) Aliases() []string { return []string{"inferno", "inferno-" + infernoVersion} }
func (builder) Desc() string {
	return "Inferno OS " + infernoVersion + " (native 386 Multiboot1 + VirtIO 1.0 + Limbo SSH/SFTP)"
}

func (builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	cacheDir := filepath.Join(cfg.CacheRoot, "inferno")
	tarballPath := filepath.Join(cacheDir, tarballName)

	qemubuild.RegisterLifecycle(bd, cfg, qemubuild.LifecycleSpec{
		Spec:         spec,
		RequiredBins: []string{"docker"},
		Downloads: []ostopia.DownloadSpec{
			{
				Dest:   tarballPath,
				URL:    tarballURL,
				SHA256: tarballSHA256,
			},
		},
		Manifest: ostopia.ManifestSpec{
			Spec:       spec,
			Hypervisor: image.HypervisorQEMU,
			DiskFile:   "disk.qcow2",
			KernelFile: kernelFile,
			InitrdFile: plan9iniFile,
		},
		UploadFiles: []string{"disk.qcow2", kernelFile, plan9iniFile},
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return buildImage(ctx, tc, cfg, tarballPath, vd.Dir)
		},
	})
	return nil
}

// generateRSAHostKeyFile writes a 2048-bit RSA private key as 5 lowercase hex
// lines (n, e, d, p, q) matching appl/cmd/sshd.b's Keyring->RSAsk.fill format.
func generateRSAHostKeyFile(path string) error {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	if len(key.Primes) < 2 {
		return fmt.Errorf("RSA key missing primes")
	}
	body := fmt.Sprintf("%x\n%x\n%x\n%x\n%x\n",
		key.N,
		key.E,
		key.D,
		key.Primes[0],
		key.Primes[1],
	)
	return os.WriteFile(path, []byte(body), 0o600)
}

func buildImage(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, tarballPath, outDir string) error {
	tmpDir, err := os.MkdirTemp("", "inferno-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	dockerfile := `FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends \
    gcc-multilib libc6-dev-i386 patch ca-certificates \
    && rm -rf /var/lib/apt/lists/*
`
	dockerDir := filepath.Join(tmpDir, "docker")
	if err := os.MkdirAll(dockerDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dockerDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	tc.Logf("building Inferno Docker build image %s...", dockerImageTag)
	if err := tc.Command(ctx, "docker", "build", "-q", "-t", dockerImageTag, dockerDir); err != nil {
		return fmt.Errorf("docker build %s: %w", dockerImageTag, err)
	}

	inDir := filepath.Join(tmpDir, "in")
	stageOut := filepath.Join(tmpDir, "out")
	if err := os.MkdirAll(inDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(stageOut, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(inDir, "inferno-ostopia.patch"), infernoPatch, 0o644); err != nil {
		return err
	}
	tc.Logf("generating 2048-bit RSA SSH host key...")
	if err := generateRSAHostKeyFile(filepath.Join(inDir, "ssh_host_rsa")); err != nil {
		return fmt.Errorf("generating RSA host key: %w", err)
	}

	buildScript := fmt.Sprintf(`#!/bin/bash
set -euo pipefail

INFERNO=/build/inferno-os
mkdir -p "$INFERNO"
tar -xzf /src.tar.gz --strip-components=1 -C "$INFERNO"
cd "$INFERNO"
patch -p1 < /in/inferno-ostopia.patch

cat > "$INFERNO/mkconfig" << EOF
ROOT=$INFERNO
TKSTYLE=std
SYSHOST=Linux
SYSTARG=\$SYSHOST
OBJTYPE=386
OBJDIR=\$SYSTARG/\$OBJTYPE
<\$ROOT/mkfiles/mkhost-\$SYSHOST
<\$ROOT/mkfiles/mkfile-\$SYSTARG-\$OBJTYPE
EOF

mkdir -p Linux/386/lib Linux/386/bin Inferno/386/lib Inferno/386/bin
while IFS= read -r d; do
    [ -n "$d" ] && mkdir -p "$d"
done < lib/emptydirs

./makemk.sh
# makemk.sh compiles host 64-bit archives into Linux/386/lib; remove them so
# mk rebuilds lib9, libbio, and libregexp as 32-bit (-m32) libraries.
rm -f Linux/386/lib/lib9.a Linux/386/lib/libbio.a Linux/386/lib/libregexp.a lib9/*.o libbio/*.o utils/libregexp/*.o
export PATH="$INFERNO/Linux/386/bin:$PATH"

for d in \
    lib9 libbio libmp libsec libmath \
    utils/iyacc limbo libinterp libkeyring \
    utils/data2c utils/ndate utils/libmach utils/libregexp \
    utils/cc utils/8a utils/8c utils/8l utils/iar utils/ksize utils/data2s; do
    echo "building $d..."
    (cd "$d" && mk install) >/tmp/step.log 2>&1 || { tail -n 40 /tmp/step.log >&2; exit 1; }
done

echo "building emu-g..."
(cd emu/Linux && mk CONF=emu-g install) >/tmp/step.log 2>&1 || { tail -n 40 /tmp/step.log >&2; exit 1; }

echo "compiling sshd.dis, poweroff.dis, and os/pc/iostopia..."
limbo -gw -I module -o dis/sshd.dis appl/cmd/sshd.b
limbo -gw -I module -o dis/poweroff.dis appl/cmd/poweroff.b

(cd os/pc && mk CONF=ostopia) >/tmp/step.log 2>&1 || { tail -n 40 /tmp/step.log >&2; exit 1; }

# Build the 128 MiB kfs root disk image offline using headless emu-g.
mkdir -p "$INFERNO/tmp" "$INFERNO/n/kfs"
cp /in/ssh_host_rsa "$INFERNO/tmp/ssh_host_rsa"

cat > "$INFERNO/tmp/users" << 'EOF'
-1:adm:adm:
0:none:adm:
1:inferno:inferno:
9999:noworld::
10000:sys::
EOF

cat > "$INFERNO/tmp/wmsetup" << 'EOF'
wmrun wm/sh
EOF

cat > "$INFERNO/tmp/ostopia.proto" << 'EOF'
dis
	+
fonts
	+
icons
	+
lib
	+
locale
	+
man
	+
services
	+
EOF

truncate -s 128M "$INFERNO/tmp/kfs.img"

# emu-g terminates with SIGKILL on "echo halt > /dev/sysctl", so check for
# the explicit KFS_BUILD_OK marker rather than the process exit status.
echo "populating 128 MiB kfs root disk via emu-g..."
set +e
emu-g -r "$INFERNO" /dis/sh.dis -c '
mount -c {disk/kfs -r -b 4096 -n main /tmp/kfs.img} /n/kfs
disk/mkfs -d /n/kfs -s / /tmp/ostopia.proto
mkdir -p /n/kfs/adm /n/kfs/chan /n/kfs/dev /n/kfs/env /n/kfs/fd /n/kfs/keydb /n/kfs/mnt /n/kfs/n /n/kfs/n/kfs /n/kfs/net /n/kfs/nvfs /n/kfs/prog /n/kfs/tmp /n/kfs/usr /n/kfs/usr/inferno /n/kfs/usr/inferno/lib
cp /tmp/users /n/kfs/adm/users
cp /tmp/ssh_host_rsa /n/kfs/keydb/ssh_host_rsa
chmod 644 /n/kfs/keydb/ssh_host_rsa
cp /tmp/wmsetup /n/kfs/usr/inferno/lib/wmsetup
disk/kfscmd -n main sync
ls -l /n/kfs/dis/sshd.dis
unmount /n/kfs
echo KFS_BUILD_OK
echo halt > /dev/sysctl
' | tee /tmp/kfs-build.log
set -e

if ! grep -q "KFS_BUILD_OK" /tmp/kfs-build.log || ! grep -q "/n/kfs/dis/sshd.dis" /tmp/kfs-build.log; then
    echo "kfs build failed: missing KFS_BUILD_OK or sshd.dis" >&2
    exit 1
fi

cp "$INFERNO/os/pc/iostopia" /out/%s
cp "$INFERNO/tmp/kfs.img" /out/disk.raw
chmod 644 /out/%s /out/disk.raw
`, kernelFile, kernelFile)

	scriptPath := filepath.Join(inDir, "build.sh")
	if err := os.WriteFile(scriptPath, []byte(buildScript), 0o755); err != nil {
		return err
	}

	tc.Logf("compiling native Inferno 386 kernel and kfs root disk in Docker...")
	if err := tc.Command(ctx, "docker", "run", "--rm",
		"-v", tarballPath+":/src.tar.gz:ro",
		"-v", inDir+":/in:ro",
		"-v", stageOut+":/out",
		dockerImageTag, "bash", "/in/build.sh"); err != nil {
		return fmt.Errorf("building Inferno in Docker: %w", err)
	}

	kernelOut := filepath.Join(outDir, kernelFile)
	initrdOut := filepath.Join(outDir, plan9iniFile)
	qcow2Out := filepath.Join(outDir, "disk.qcow2")
	rawDisk := filepath.Join(stageOut, "disk.raw")

	kernelData, err := os.ReadFile(filepath.Join(stageOut, kernelFile))
	if err != nil {
		return fmt.Errorf("reading built kernel: %w", err)
	}
	if err := os.WriteFile(kernelOut, kernelData, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(initrdOut, []byte(plan9iniBody), 0o644); err != nil {
		return err
	}

	tc.Logf("converting kfs disk to compacted QCOW2 -> %s...", qcow2Out)
	if err := tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-f", "raw", "-O", "qcow2",
		"-o", "cluster_size=65536,compression_type=zstd", rawDisk, qcow2Out); err != nil {
		return fmt.Errorf("converting disk to qcow2: %w", err)
	}

	if err := verifyInfernoVM(ctx, tc, kernelOut, initrdOut, qcow2Out, tmpDir); err != nil {
		return err
	}

	if fi, err := os.Stat(qcow2Out); err == nil {
		tc.Logf("built %s (%s)", qcow2Out, qemubuild.FormatSize(fi.Size()))
	}
	return nil
}

func verifyInfernoVM(ctx context.Context, tc *buildy.TargetContext, kernelPath, initrdPath, qcow2Path, tmpDir string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	bin, machine, cpu := qemu.BootDefaultsForArch("386")
	serialLog := filepath.Join(tmpDir, "verify.log")
	args := []string{
		"-name", "inferno-4e-verify",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", "1",
		"-m", "512",
		"-nodefaults",
		"-no-reboot",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,snapshot=on,cache=writeback", qcow2Path),
		"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on",
		"-device", "virtio-net-pci,netdev=net0,disable-legacy=on",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-kernel", kernelPath,
		"-initrd", initrdPath,
		"-serial", "file:" + serialLog,
		"-display", "none",
	}

	tc.Logf("verifying Inferno 4e SSH over VirtIO 1.0 (port %d)...", sshPort)
	start := time.Now()
	vm, err := qemubuild.StartRawVM(ctx, bin, args, serialLog, tc.Output(), tc.Logf)
	if err != nil {
		return fmt.Errorf("starting Inferno verify VM: %w", err)
	}
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{ssh.Password(guestPassword)}, 2*time.Minute, tc.Logf)
	if err != nil {
		vm.Kill()
		return fmt.Errorf("waiting for Inferno SSH: %w", err)
	}
	tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))
	for _, cmd := range []string{"cat /dev/sysname", "cat /net/ipifc/0/status"} {
		tc.Logf("  $ %s", cmd)
		if err := qemubuild.SSHRun(sc, cmd, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("verify command %q failed: %w", cmd, err)
		}
	}
	tc.Logf("shutting down Inferno verify VM...")
	_ = qemubuild.SSHRun(sc, "poweroff", tc.Logf)
	sc.Close()
	if err := vm.Wait(15 * time.Second); err != nil {
		vm.Kill()
		_ = vm.Wait(5 * time.Second)
	}
	return nil
}
