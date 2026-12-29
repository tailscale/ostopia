// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package qemubuild

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmm/qemu"
	"golang.org/x/crypto/ssh"
)

// CloudInitSpec declaratively describes a cloud-init-based QEMU guest image
// build (Alpine, Arch, Fedora, Rocky Linux, illumos, FreeBSD).
type CloudInitSpec struct {
	Spec           image.Spec
	Aliases        []string
	Desc           string
	Download       func(cfg ostopia.Config) ostopia.DownloadSpec
	DefaultDisk    string
	DefaultRAM     string
	DefaultCPUs    string
	UEFI           bool     // boot amd64 with OVMF UEFI firmware instead of SeaBIOS
	BuildExtraArgs []string // extra QEMU args for the initial cloud-init boot only

	User           string
	Password       string
	BuildLogin     string
	BuildPasswords []string
	UserData       func(authorizedKey string) string
	MetaData       string
	NetworkConfig  string // optional NoCloud network-config YAML

	CrossGOOS      string
	CacherGuestTmp string

	SetupCmd        string
	SetupScript     string
	SetupCmds       []string
	ExtraGuestFiles map[string][]byte

	ExtractKernelFrom string
	ExtractInitrdFrom string
	PoweroffCmd       string
	VerifyCmds        []string
	Compact           bool
}

// CloudInitBuilder implements [ostopia.Builder] for a [CloudInitSpec].
type CloudInitBuilder struct {
	Cfg CloudInitSpec
}

// Spec implements [ostopia.Builder].
func (c *CloudInitBuilder) Spec() image.Spec { return c.Cfg.Spec }

// Aliases implements [ostopia.Builder].
func (c *CloudInitBuilder) Aliases() []string { return c.Cfg.Aliases }

// Desc implements [ostopia.Builder].
func (c *CloudInitBuilder) Desc() string { return c.Cfg.Desc }

// Register implements [ostopia.Builder].
func (c *CloudInitBuilder) Register(b *buildy.Build, cfg ostopia.Config) error {
	dl := c.Cfg.Download(cfg)
	manifest := ostopia.ManifestSpec{
		Spec:       c.Cfg.Spec,
		Hypervisor: image.HypervisorQEMU,
		DiskFile:   "disk.qcow2",
	}
	uploadFiles := []string{"disk.qcow2"}
	if c.Cfg.ExtractKernelFrom != "" {
		manifest.KernelFile = "kernel"
		uploadFiles = append(uploadFiles, "kernel")
	}
	if c.Cfg.ExtractInitrdFrom != "" {
		manifest.InitrdFile = "initrd"
		uploadFiles = append(uploadFiles, "initrd")
	}

	reqBins := []string{"xorriso"}
	if dl.Decompress == ostopia.CompressXZ {
		reqBins = append(reqBins, "xz")
	}

	RegisterLifecycle(b, cfg, LifecycleSpec{
		Spec:         c.Cfg.Spec,
		RequiredBins: reqBins,
		Downloads:    []ostopia.DownloadSpec{dl},
		Manifest:     manifest,
		UploadFiles:  uploadFiles,
		BuildFn: func(ctx context.Context, tc *buildy.TargetContext, vd *ostopia.VersionDir) error {
			return c.build(ctx, tc, cfg, dl.Dest, vd)
		},
	})
	return nil
}

func (c *CloudInitBuilder) build(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, baseImage string, vd *ostopia.VersionDir) error {
	spec := c.Cfg
	tmpDir, err := os.MkdirTemp("", spec.Spec.ID()+"-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	diskSize := cfg.ExtraOr("disk-size", spec.DefaultDisk)
	ramMB := cfg.ExtraOr("ram", spec.DefaultRAM)
	cpus := cfg.ExtraOr("cpus", spec.DefaultCPUs)

	var cacherOut string
	if spec.CrossGOOS != "" {
		cacherOut = filepath.Join(tmpDir, "cigocacher")
		arch := spec.Spec.Arch
		if arch == "" {
			arch = "amd64"
		}
		tc.Logf("cross-compiling cigocacher (%s/%s)...", spec.CrossGOOS, arch)
		if err := BuildGoBinary(ctx, tc, cfg, "tailscale.com/cmd/cigocacher", cacherOut, spec.CrossGOOS, arch, ""); err != nil {
			return fmt.Errorf("cross-compiling cigocacher: %w", err)
		}
	}

	outDisk := filepath.Join(vd.Dir, "disk.qcow2")
	workDisk := outDisk
	if spec.Compact {
		workDisk = filepath.Join(tmpDir, "disk.qcow2")
	}

	tc.Logf("creating %s disk from %s...", diskSize, baseImage)
	if err := CopyFile(baseImage, workDisk); err != nil {
		return err
	}
	if err := ResizeQCOW2(ctx, tc, workDisk, diskSize); err != nil {
		return err
	}

	var authMethods []ssh.AuthMethod
	var authorizedKey string
	if len(spec.BuildPasswords) > 0 {
		for _, pw := range spec.BuildPasswords {
			authMethods = append(authMethods, ssh.Password(pw))
		}
	} else {
		signer, pub, err := EphemeralSSHKey()
		if err != nil {
			return err
		}
		authorizedKey = pub
		authMethods = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	}

	tc.Logf("creating cloud-init seed ISO...")
	ciISO, err := CreateNoCloudISOWithNetwork(ctx, tmpDir, spec.MetaData, spec.UserData(authorizedKey), spec.NetworkConfig)
	if err != nil {
		return err
	}

	sshPort, err := FreeTCPPort()
	if err != nil {
		return err
	}

	tc.Logf("booting %s for initial configuration (SSH port %d)...", spec.Spec.ID(), sshPort)
	vm, err := StartVM(ctx, VMConfig{
		Name:      spec.Spec.ID() + "-build",
		Arch:      spec.Spec.Arch,
		RAMMB:     ramMB,
		CPUs:      cpus,
		Disk:      workDisk,
		SeedISO:   ciISO,
		SSHPort:   sshPort,
		SerialLog: filepath.Join(tmpDir, "serial.log"),
		UEFI:      spec.UEFI,
		ExtraArgs: spec.BuildExtraArgs,
		Out:       tc.Output(),
		Logf:      tc.Logf,
	})
	if err != nil {
		return err
	}

	_, defMachine, _ := qemu.DefaultsForArch(spec.Spec.Arch)
	isTCG := strings.Contains(defMachine, "accel=tcg")
	initSSHTimeout := 10 * time.Minute
	verifySSHTimeout := 5 * time.Minute
	if isTCG {
		initSSHTimeout = 15 * time.Minute
		verifySSHTimeout = 10 * time.Minute
	}

	login := spec.BuildLogin
	if login == "" {
		login = spec.User
	}
	sc, err := WaitForSSH(ctx, sshPort, login, authMethods, initSSHTimeout, tc.Logf)
	if err != nil {
		vm.Kill()
		return err
	}

	if cacherOut != "" {
		dst := spec.CacherGuestTmp
		if dst == "" {
			dst = "/tmp/cigocacher"
		}
		if err := SSHCopy(sc, cacherOut, dst); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("copying cigocacher: %w", err)
		}
	}
	for dst, data := range spec.ExtraGuestFiles {
		if err := SSHWrite(sc, data, dst); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("writing %s: %w", dst, err)
		}
	}

	if spec.SetupScript != "" {
		setupCmd := spec.SetupCmd
		if setupCmd == "" {
			setupCmd = "sudo sh -eu"
		}
		tc.Logf("running setup script...")
		if err := SSHRunStdin(sc, setupCmd, spec.SetupScript, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("setup script failed: %w", err)
		}
	}
	for _, cmdStr := range spec.SetupCmds {
		tc.Logf("  $ %s", cmdStr)
		if err := SSHRun(sc, cmdStr, tc.Logf); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("setup command %q failed: %w", cmdStr, err)
		}
	}

	if spec.ExtractKernelFrom != "" {
		kernelDst := filepath.Join(vd.Dir, "kernel")
		tc.Logf("extracting %s -> %s", spec.ExtractKernelFrom, kernelDst)
		if err := SSHFetch(sc, spec.ExtractKernelFrom, kernelDst); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("extracting kernel: %w", err)
		}
	}
	if spec.ExtractInitrdFrom != "" {
		initrdDst := filepath.Join(vd.Dir, "initrd")
		tc.Logf("extracting %s -> %s", spec.ExtractInitrdFrom, initrdDst)
		if err := SSHFetch(sc, spec.ExtractInitrdFrom, initrdDst); err != nil {
			sc.Close()
			vm.Kill()
			return fmt.Errorf("extracting initrd: %w", err)
		}
	}

	poweroff := spec.PoweroffCmd
	if poweroff == "" {
		poweroff = "sudo systemctl poweroff"
	}
	tc.Logf("shutting down VM...")
	_ = SSHRun(sc, poweroff, tc.Logf)
	sc.Close()
	if err := vm.Wait(5 * time.Minute); err != nil {
		tc.Logf("QEMU exited with: %v", err)
	}

	if len(spec.VerifyCmds) > 0 {
		verifyPort, err := FreeTCPPort()
		if err != nil {
			return err
		}
		tc.Logf("booting %s without seed ISO to verify...", spec.Spec.ID())
		start := time.Now()
		vm, err = StartVM(ctx, VMConfig{
			Name:      spec.Spec.ID() + "-verify",
			Arch:      spec.Spec.Arch,
			RAMMB:     ramMB,
			CPUs:      cpus,
			Disk:      workDisk,
			SSHPort:   verifyPort,
			SerialLog: filepath.Join(tmpDir, "verify-serial.log"),
			UEFI:      spec.UEFI,
			Out:       tc.Output(),
			Logf:      tc.Logf,
		})
		if err != nil {
			return err
		}
		sc, err = WaitForSSH(ctx, verifyPort, spec.User, []ssh.AuthMethod{ssh.Password(spec.Password)}, verifySSHTimeout, tc.Logf)
		if err != nil {
			vm.Kill()
			return fmt.Errorf("verify SSH: %w", err)
		}
		tc.Logf("verify SSH ready after %v", time.Since(start).Round(time.Millisecond))
		for _, c := range spec.VerifyCmds {
			tc.Logf("  $ %s", c)
			if err := SSHRun(sc, c, tc.Logf); err != nil {
				sc.Close()
				vm.Kill()
				return fmt.Errorf("verify check %q failed: %w", c, err)
			}
		}
		_ = SSHRun(sc, poweroff, tc.Logf)
		sc.Close()
		if err := vm.Wait(5 * time.Minute); err != nil {
			tc.Logf("verify QEMU exited with: %v", err)
		}
	}

	if spec.Compact {
		tc.Logf("compacting qcow2 -> %s", outDisk)
		if err := CompactQCOW2(ctx, tc, workDisk, outDisk); err != nil {
			return err
		}
	}

	fi, err := os.Stat(outDisk)
	if err != nil {
		return err
	}
	tc.Logf("built %s (%s)", outDisk, FormatSize(fi.Size()))
	return nil
}

// StandardUserData builds a cloud-config user-data YAML that creates user with
// password, wheel group, passwordless sudo, shell, and authorizedKey.
func StandardUserData(user, password, shell, authorizedKey string) string {
	return `#cloud-config
ssh_pwauth: true
users:
  - name: ` + user + `
    plain_text_passwd: ` + password + `
    lock_passwd: false
    groups: wheel
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: ` + shell + `
    ssh_authorized_keys:
      - ` + authorizedKey + `
`
}
