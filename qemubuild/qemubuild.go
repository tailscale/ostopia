// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package qemubuild provides shared helpers for building QEMU-based guest VM
// images across architectures (VM lifecycle, dynamic SSH ports, ephemeral SSH
// keys, cloud-init seed ISOs, serial console automation, and QMP control).
package qemubuild

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

// FreeTCPPort allocates an unused localhost TCP port for QEMU hostfwd.
func FreeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port, nil
}

// EphemeralSSHKey generates a temporary ed25519 SSH key pair for build-time
// guest provisioning.
func EphemeralSSHKey() (ssh.Signer, string, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, "", err
	}
	authorizedKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, authorizedKey, nil
}

// VM represents a running QEMU build VM.
type VM struct {
	Cmd       *exec.Cmd
	Done      chan error
	SerialLog string
	Logf      func(string, ...any)
}

// VMConfig configures a QEMU build VM.
// Arch selects default binary, machine, and CPU via [qemu.DefaultsForArch]
// when Binary, Machine, or CPU are left empty.
type VMConfig struct {
	Name      string
	Arch      string // defaults to "amd64"
	Binary    string
	Machine   string
	CPU       string
	RAMMB     string // defaults to "2048"
	CPUs      string // defaults to "2"
	Disk      string // qcow2 disk path
	SeedISO   string // optional CD-ROM ISO path
	SSHPort   int    // optional host port forwarded to guest :22
	SerialLog string // optional path to capture serial console output
	UEFI      bool   // boot amd64 with OVMF UEFI firmware instead of SeaBIOS
	ExtraArgs []string
	Out       io.Writer
	Logf      func(string, ...any)
}

// StartVM boots a QEMU VM with the specified configuration.
func StartVM(ctx context.Context, cfg VMConfig) (*VM, error) {
	defBin, defMachine, defCPU := qemu.DefaultsForArch(cfg.Arch)
	bin := cfg.Binary
	if bin == "" {
		bin = defBin
	}
	machine := cfg.Machine
	if machine == "" {
		machine = defMachine
	}
	cpu := cfg.CPU
	if cpu == "" {
		cpu = defCPU
	}
	ram := cfg.RAMMB
	if ram == "" {
		ram = "2048"
	}
	cpus := cfg.CPUs
	if cpus == "" {
		cpus = "2"
	}

	args := []string{
		"-name", cfg.Name,
		"-machine", machine,
		"-cpu", cpu,
		"-smp", cpus,
		"-m", ram,
		"-nodefaults",
	}
	if cfg.Disk != "" {
		args = append(args,
			"-drive", fmt.Sprintf("file=%s,format=qcow2,if=none,id=hd0,cache=writeback", cfg.Disk),
			"-device", "virtio-blk-pci,drive=hd0",
		)
	}
	if cfg.SSHPort > 0 {
		args = append(args,
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", cfg.SSHPort),
		)
	}
	if cfg.SeedISO != "" {
		if cfg.Arch == "arm64" || cfg.Arch == "riscv64" {
			// QEMU's arm64 and riscv64 virt machines have no IDE bus, so attach
			// the seed ISO over virtio-scsi instead of -cdrom.
			args = append(args,
				"-device", "virtio-scsi-pci,id=scsi-seed",
				"-drive", fmt.Sprintf("file=%s,format=raw,media=cdrom,readonly=on,if=none,id=cd0", cfg.SeedISO),
				"-device", "scsi-cd,drive=cd0,bus=scsi-seed.0",
			)
		} else {
			args = append(args, "-cdrom", cfg.SeedISO)
		}
	}
	if cfg.Arch == "arm64" || cfg.Arch == "riscv64" {
		// Provide hardware entropy for UEFI (EFI_RNG_PROTOCOL) and Linux
		// (virtio-rng), especially under TCG emulation.
		args = append(args, "-device", "virtio-rng-pci")
	}
	if cfg.UEFI && (cfg.Arch == "" || cfg.Arch == "amd64") && !hasArgFlag(cfg.ExtraArgs, "-bios") && !hasArgFlag(cfg.ExtraArgs, "-kernel") {
		fw := qemu.FindAMD64Firmware()
		if fw == "" {
			return nil, fmt.Errorf("amd64 UEFI firmware not found (install ovmf)")
		}
		args = append(args, "-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", fw))
	}
	if cfg.Arch == "arm64" && !hasArgFlag(cfg.ExtraArgs, "-bios") && !hasArgFlag(cfg.ExtraArgs, "-kernel") {
		fw := qemu.FindARM64Firmware()
		if fw == "" {
			return nil, fmt.Errorf("arm64 UEFI firmware not found (install qemu-efi-aarch64 on Debian/Ubuntu or brew install qemu on macOS)")
		}
		args = append(args, "-bios", fw)
	}
	if cfg.Arch == "riscv64" && !hasArgFlag(cfg.ExtraArgs, "-bios") && !hasArgFlag(cfg.ExtraArgs, "-kernel") {
		code, vars := qemu.FindRISCV64Firmware()
		if code == "" || vars == "" {
			return nil, fmt.Errorf("riscv64 UEFI firmware not found (install qemu-efi-riscv64 on Debian/Ubuntu or brew install qemu on macOS)")
		}
		args = append(args,
			"-drive", fmt.Sprintf("if=pflash,format=raw,unit=0,readonly=on,file=%s", code),
			"-drive", fmt.Sprintf("if=pflash,format=raw,unit=1,snapshot=on,file=%s", vars),
		)
	}
	if cfg.SerialLog != "" {
		args = append(args, "-serial", "file:"+cfg.SerialLog)
	}
	args = append(args, "-display", "none")
	args = append(args, cfg.ExtraArgs...)

	return StartRawVM(ctx, bin, args, cfg.SerialLog, cfg.Out, cfg.Logf)
}

func hasArgFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// StartRawVM launches QEMU directly with explicit binary and arguments.
func StartRawVM(ctx context.Context, bin string, args []string, serialLog string, out io.Writer, logf func(string, ...any)) (*VM, error) {
	cmd := exec.CommandContext(ctx, qemu.ResolveBin(bin), args...)
	if out != nil {
		cmd.Stdout = out
		cmd.Stderr = out
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", bin, err)
	}
	v := &VM{
		Cmd:       cmd,
		Done:      make(chan error, 1),
		SerialLog: serialLog,
		Logf:      logf,
	}
	go func() { v.Done <- cmd.Wait() }()
	return v, nil
}

// Kill terminates the VM and logs the serial console output if available.
func (v *VM) Kill() {
	if v == nil || v.Cmd == nil || v.Cmd.Process == nil {
		return
	}
	_ = v.Cmd.Process.Kill()
	if v.SerialLog != "" && v.Logf != nil {
		if b, err := os.ReadFile(v.SerialLog); err == nil && len(b) > 0 {
			v.Logf("Console (%s):\n%s", v.SerialLog, b)
		}
	}
}

// Wait waits up to timeout for the VM to exit cleanly.
func (v *VM) Wait(timeout time.Duration) error {
	select {
	case err := <-v.Done:
		return err
	case <-time.After(timeout):
		v.Kill()
		return fmt.Errorf("VM did not exit within %v", timeout)
	}
}

// WaitForSSH polls 127.0.0.1:<port> over SSH trying each auth method until one
// succeeds or timeout elapses.
func WaitForSSH(ctx context.Context, port int, login string, auths []ssh.AuthMethod, timeout time.Duration, logf func(string, ...any)) (*ssh.Client, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if logf != nil {
		logf("waiting for SSH on %s as %s...", addr, login)
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, auth := range auths {
			cfg := &ssh.ClientConfig{
				User:            login,
				Auth:            []ssh.AuthMethod{auth},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(),
				Timeout:         45 * time.Second,
			}
			sc, err := ssh.Dial("tcp", addr, cfg)
			if err == nil {
				if logf != nil {
					logf("SSH connected to %s", addr)
				}
				return sc, nil
			}
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("SSH on %s not available after %v: %w", addr, timeout, lastErr)
}

// SSHRun runs command over sc and logs combined output via logf.
func SSHRun(sc *ssh.Client, command string, logf func(string, ...any)) error {
	return SSHRunStdin(sc, command, "", logf)
}

// SSHRunStdin runs command over sc with stdin and streams combined stdout and
// stderr line-by-line to logf as output arrives.
func SSHRunStdin(sc *ssh.Client, command, stdin string, logf func(string, ...any)) error {
	sess, err := sc.NewSession()
	if err != nil {
		return fmt.Errorf("creating SSH session: %w", err)
	}
	defer sess.Close()
	if stdin != "" {
		sess.Stdin = strings.NewReader(stdin)
	}
	if logf != nil {
		lw := &lineLogWriter{logf: logf}
		sess.Stdout = lw
		sess.Stderr = lw
		err = sess.Run(command)
		lw.Flush()
		return err
	}
	return sess.Run(command)
}

type lineLogWriter struct {
	mu   sync.Mutex
	logf func(string, ...any)
	buf  []byte
}

func (w *lineLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf[:idx]), "\r")
		w.buf = w.buf[idx+1:]
		w.logf("    %s", line)
	}
	return len(p), nil
}

func (w *lineLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		line := strings.TrimRight(string(w.buf), "\r")
		w.buf = w.buf[:0]
		if line != "" {
			w.logf("    %s", line)
		}
	}
}

// SSHCopy copies a local file to dst inside the guest over a single SSH session.
func SSHCopy(sc *ssh.Client, localPath, dst string) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", localPath, err)
	}
	return SSHWrite(sc, data, dst)
}

// SSHWrite writes data to dst inside the guest over a single SSH session.
func SSHWrite(sc *ssh.Client, data []byte, dst string) error {
	sess, err := sc.NewSession()
	if err != nil {
		return fmt.Errorf("creating SSH session: %w", err)
	}
	defer sess.Close()
	sess.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	if err := sess.Run("cat > " + dst); err != nil {
		return errors.Join(err, errors.New(stderr.String()))
	}
	return nil
}

// SSHFetch copies guest file src to local path dst over a single SSH session.
func SSHFetch(sc *ssh.Client, src, dst string) error {
	sess, err := sc.NewSession()
	if err != nil {
		return fmt.Errorf("creating SSH session: %w", err)
	}
	defer sess.Close()
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	sess.Stdout = f
	runErr := sess.Run("cat " + src)
	if err := f.Close(); err != nil && runErr == nil {
		runErr = err
	}
	if runErr != nil {
		os.Remove(dst)
		return runErr
	}
	return nil
}

// CreateNoCloudISO builds a NoCloud seed ISO labeled "cidata" containing
// meta-data and user-data using xorriso.
func CreateNoCloudISO(ctx context.Context, tmpDir, metaData, userData string) (string, error) {
	return CreateNoCloudISOWithNetwork(ctx, tmpDir, metaData, userData, "")
}

// CreateNoCloudISOWithNetwork builds a NoCloud seed ISO labeled "cidata"
// containing meta-data, user-data, and an optional network-config file.
func CreateNoCloudISOWithNetwork(ctx context.Context, tmpDir, metaData, userData, networkConfig string) (string, error) {
	ciDir := filepath.Join(tmpDir, "cidata")
	if err := os.MkdirAll(ciDir, 0755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(ciDir, "meta-data"), []byte(metaData), 0644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(ciDir, "user-data"), []byte(userData), 0644); err != nil {
		return "", err
	}
	if networkConfig != "" {
		if err := os.WriteFile(filepath.Join(ciDir, "network-config"), []byte(networkConfig), 0644); err != nil {
			return "", err
		}
	}
	ciISO := filepath.Join(tmpDir, "cidata.iso")
	cmd := exec.CommandContext(ctx, "xorriso", "-as", "mkisofs", "-quiet", "-o", ciISO, "-V", "cidata", "-J", "-r", ciDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("xorriso failed: %w\n%s", err, out)
	}
	return ciISO, nil
}

// BuildGoBinary cross-compiles pkgPath to dst using cfg.GoBin.
func BuildGoBinary(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, pkgPath, dst, goos, goarch, extraLDFlags string) error {
	args := []string{"build", "-trimpath"}
	if extraLDFlags != "" {
		args = append(args, "-ldflags="+extraLDFlags)
	}
	args = append(args, "-o", dst, pkgPath)
	cmd := exec.CommandContext(ctx, cfg.GoBin, args...)
	cmd.Env = append(os.Environ(),
		"GOOS="+goos,
		"GOARCH="+goarch,
		"CGO_ENABLED=0",
	)
	if goarch == "386" {
		cmd.Env = append(cmd.Env, "GO386=softfloat")
	}
	return tc.RunCmd(ctx, cmd)
}

// CopyFile copies src to dst.
func CopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ResizeQCOW2 resizes qcow2 image path to size (e.g. "20G").
func ResizeQCOW2(ctx context.Context, tc *buildy.TargetContext, path, size string) error {
	return tc.Command(ctx, qemu.ResolveBin("qemu-img"), "resize", "-q", path, size)
}

// CompactQCOW2 converts src to a freshly compacted zstd-compressed QCOW2 at dst.
func CompactQCOW2(ctx context.Context, tc *buildy.TargetContext, src, dst string) error {
	return tc.Command(ctx, qemu.ResolveBin("qemu-img"), "convert", "-c", "-O", "qcow2", "-o", "compression_type=zstd", src, dst)
}

// FormatSize formats a byte count as a human-readable string (K, M, or G).
func FormatSize(b int64) string {
	const (
		MB = 1 << 20
		GB = 1 << 30
	)
	switch {
	case b >= GB:
		return fmt.Sprintf("%.1fG", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.1fM", float64(b)/float64(MB))
	default:
		return fmt.Sprintf("%dK", b>>10)
	}
}

// LifecycleSpec wires the standard QEMU image target DAG (deps, download,
// build, push) onto a [buildy.Build].
type LifecycleSpec struct {
	Spec         image.Spec
	RequiredBins []string
	Downloads    []ostopia.DownloadSpec
	Manifest     ostopia.ManifestSpec
	UploadFiles  []string
	BuildFn      func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error
}

// RegisterLifecycle registers standard "deps", "download", "build", and "push"
// targets onto b for a QEMU guest image.
func RegisterLifecycle(b *buildy.Build, cfg ostopia.Config, spec LifecycleSpec) {
	if spec.Manifest.Spec.OS == "" {
		spec.Manifest.Spec = spec.Spec
	}
	if spec.Manifest.Hypervisor == "" {
		spec.Manifest.Hypervisor = image.HypervisorQEMU
	}
	if spec.Manifest.DiskFile == "" {
		spec.Manifest.DiskFile = "disk.qcow2"
	}
	if len(spec.UploadFiles) == 0 {
		spec.UploadFiles = []string{spec.Manifest.DiskFile}
	}

	var minted *ostopia.VersionDir

	b.Target("deps", &buildy.Target{
		Desc:      "Ensure QEMU and required host tools are installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if len(spec.RequiredBins) > 0 {
				if err := ostopia.EnsureBins(ctx, spec.RequiredBins, tc.Logf); err != nil {
					return err
				}
			}
			return ostopia.EnsureQEMUForArch(ctx, cfg, spec.Spec.Arch, tc.Logf)
		},
	})

	b.Target("download", &buildy.Target{
		Desc:      "Download and verify upstream base image(s)",
		NoClean:   true,
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			for _, dl := range spec.Downloads {
				if err := ostopia.Download(ctx, cfg, dl, tc.Logf); err != nil {
					return err
				}
			}
			return nil
		},
	})

	b.Target("build", &buildy.Target{
		Desc:      fmt.Sprintf("Build %s QCOW2 image into a fresh version dir", spec.Spec.ID()),
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, spec.Spec)
			if err != nil {
				return err
			}
			minted = vd
			tc.Logf("building %s image into %s", spec.Spec.ID(), vd.Dir)
			if err := spec.BuildFn(ctx, tc, vd); err != nil {
				return err
			}
			_, err = ostopia.WriteManifest(vd, spec.Manifest)
			return err
		},
	})

	b.Target("push", &buildy.Target{
		Desc:      fmt.Sprintf("Build, record boot extents, and upload %s image to S3", spec.Spec.ID()),
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("no built version dir available to push")
			}
			return ostopia.Publish(ctx, cfg, minted, spec.Manifest, spec.UploadFiles, tc.Logf)
		},
	})
}
