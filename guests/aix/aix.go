// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package aix builds an IBM AIX 7.3 (ppc64) QCOW2 image for QEMU-based CI VMs.
//
// Because IBM AIX is proprietary software, this package does not embed or
// hardcode any upstream download URL. Callers supply a base image source via
// [Options.Source], the --extra=source=<url-or-path> CLI flag, the
// OSTOPIA_AIX_SOURCE environment variable, or an S3 mirror configured via
// [Options.S3MirrorName] / --extra=s3-mirror=<name>.
//
// Supported source formats are bare .qcow2 files and tar archives (.tar,
// .tar.lz, .tar.gz, .tgz, .tar.xz). When extracting a tar archive, only the
// matched .qcow2 disk image is extracted; any bundled host binaries (such as
// bin/*) and launch scripts are ignored, and the image is always booted using
// OStopia's own source-built patched qemu-system-ppc64.
package aix

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-compressions/lzip"
	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/qemubuild"
	"github.com/tailscale/ostopia/vmm/qemu"
	"github.com/ulikunitz/xz"
	"golang.org/x/crypto/ssh"
)

const (
	aixRelease = "7.3"

	// guestUser and guestPassword are the CI guest's SSH credentials.
	guestUser     = "root"
	guestPassword = "admin"

	// slofNVRAMRC raises SLOF's PReP boot-image read limit from 32 MiB to
	// 256 MiB (AIX 7.3's boot logical volume exceeds 32 MiB) and sets a stable
	// system-id property on the root node.
	slofNVRAMRC = `dev /packages/disk-label h# 80000 to max-prep-partition-blocks device-end dev / s" IBM,0210A73A1" encode-string s" system-id" property device-end`

	// cigocacherPkg is the Go package cross-compiled into /usr/local/bin/cigocacher.
	cigocacherPkg = "tailscale.com/cmd/cigocacher"
)

var (
	qcow2Magic = []byte{'Q', 'F', 'I', 0xfb}
	loginRe    = regexp.MustCompile(`(?i)login:\s*$`)
	shellRe    = regexp.MustCompile(`(?m)(?:#\s*$|\$\s*$)`)
)

// Options configures the AIX 7.3 image builder.
// Every field can also be overridden at invocation time via --extra=... flags
// (source, sha256, tar-member, s3-mirror, vscsi-id, ram, cpus) or environment
// variables (OSTOPIA_AIX_SOURCE, OSTOPIA_AIX_SHA256).
type Options struct {
	// Source is a local path or http(s):// URL pointing to an AIX 7.3 base
	// .qcow2 image or a tar archive (.tar.lz, .tar.gz, .tgz, .tar.xz, .tar)
	// containing one.
	Source string

	// SourceSHA256 is an optional hex SHA-256 digest verified against the
	// downloaded archive or disk image before extraction.
	SourceSHA256 string

	// TarMember optionally selects which archive member to extract (matched
	// against the cleaned archive path or its basename, supporting glob
	// patterns). When empty, prefers "aix73.qcow2" and otherwise selects the
	// first regular *.qcow2 file outside bin/.
	TarMember string

	// S3MirrorName optionally names the object under cfg.ISOMirrorS3Prefix in
	// cfg.S3Bucket when building in CI.
	S3MirrorName string
}

type builder struct {
	opts Options
}

// New returns the builder for the IBM AIX 7.3 (ppc64) QEMU guest image with
// default options (source provided via --extra=source=... or OSTOPIA_AIX_SOURCE).
func New() ostopia.Builder { return NewWithOptions(Options{}) }

// NewWithOptions returns an AIX 7.3 builder with caller-supplied defaults.
func NewWithOptions(opts Options) ostopia.Builder { return builder{opts: opts} }

func (builder) Spec() image.Spec {
	return image.Spec{OS: "aix", Version: aixRelease, Arch: "ppc64"}
}

func (builder) Aliases() []string { return []string{"aix", "aix-7.3"} }
func (builder) Desc() string {
	return "IBM AIX " + aixRelease + " (caller-supplied base image)"
}

type resolvedSource struct {
	source       string
	sha256       string
	tarMember    string
	s3MirrorName string
	vscsiID      string
}

func (b builder) resolveSource(cfg ostopia.Config) resolvedSource {
	src := cfg.ExtraOr("source", "")
	if src == "" {
		src = b.opts.Source
	}
	if src == "" {
		src = os.Getenv("OSTOPIA_AIX_SOURCE")
	}

	sum := cfg.ExtraOr("sha256", "")
	if sum == "" {
		sum = b.opts.SourceSHA256
	}
	if sum == "" {
		sum = os.Getenv("OSTOPIA_AIX_SHA256")
	}

	member := cfg.ExtraOr("tar-member", b.opts.TarMember)
	s3Name := cfg.ExtraOr("s3-mirror", b.opts.S3MirrorName)
	vscsiID := cfg.ExtraOr("vscsi-id", qemu.AIX73VSCSIID)
	return resolvedSource{
		source:       src,
		sha256:       sum,
		tarMember:    member,
		s3MirrorName: s3Name,
		vscsiID:      vscsiID,
	}
}

func (rs resolvedSource) cacheKey() string {
	h := sha256.New()
	io.WriteString(h, rs.source+"\x00"+rs.sha256+"\x00"+rs.tarMember+"\x00"+rs.s3MirrorName)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (b builder) Register(bd *buildy.Build, cfg ostopia.Config) error {
	spec := b.Spec()
	rs := b.resolveSource(cfg)
	cacheDir := filepath.Join(cfg.CacheRoot, "aix-image", aixRelease, rs.cacheKey())
	baseQCOW2 := filepath.Join(cacheDir, "base.qcow2")

	var minted *ostopia.VersionDir

	bd.Target("deps", &buildy.Target{
		Desc:      "Ensure AIX-patched qemu-system-ppc64 and qemu-img are installed",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if err := ostopia.EnsureBins(ctx, []string{"qemu-img"}, tc.Logf); err != nil {
				return err
			}
			return ostopia.EnsureQEMUAIX(ctx, cfg, tc.Logf)
		},
	})

	bd.Target("download", &buildy.Target{
		Desc:      "Fetch and extract the caller-supplied AIX 7.3 QCOW2 disk image",
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			return ensureBaseQCOW2(ctx, cfg, rs, cacheDir, baseQCOW2, tc.Logf)
		},
	})

	bd.Target("build", &buildy.Target{
		Desc:      "Provision and verify " + spec.ID() + " image into a fresh version dir",
		Deps:      []string{"deps", "download"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			vd, err := ostopia.MintVersionDir(cfg, spec)
			if err != nil {
				return err
			}
			minted = vd
			if err := buildAIX(ctx, tc, cfg, rs, baseQCOW2, filepath.Join(vd.Dir, "disk.qcow2")); err != nil {
				return err
			}
			_, err = ostopia.WriteManifest(vd, ostopia.ManifestSpec{
				Spec:       spec,
				Hypervisor: image.HypervisorQEMU,
				DiskFile:   "disk.qcow2",
			})
			return err
		},
	})

	bd.Target("push", &buildy.Target{
		Desc:      "Build and publish " + spec.ID() + " image to S3",
		Deps:      []string{"build"},
		AlwaysRun: true,
		Run: func(ctx context.Context, tc *buildy.TargetContext) error {
			if minted == nil {
				return errors.New("build target did not produce a version directory")
			}
			return ostopia.Publish(ctx, cfg, minted, ostopia.ManifestSpec{
				Spec:       spec,
				Hypervisor: image.HypervisorQEMU,
				DiskFile:   "disk.qcow2",
			}, []string{"disk.qcow2"}, tc.Logf)
		},
	})

	return nil
}

func ensureBaseQCOW2(ctx context.Context, cfg ostopia.Config, rs resolvedSource, cacheDir, baseQCOW2 string, logf func(string, ...any)) error {
	if _, err := os.Stat(baseQCOW2); err == nil {
		if err := verifyQCOW2Magic(baseQCOW2); err == nil {
			logf("using cached base disk %s", baseQCOW2)
			return nil
		}
		_ = os.Remove(baseQCOW2)
	}

	if rs.source == "" && (rs.s3MirrorName == "" || cfg.S3Bucket == "") {
		return errors.New(
			"AIX 7.3 base image source is not configured; supply a local path or URL via " +
				"--extra=source=<url-or-path> (with optional --extra=sha256=<hex> and --extra=tar-member=<glob>) " +
				"or OSTOPIA_AIX_SOURCE")
	}

	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return err
	}

	var rawPath string
	var cleanupRaw bool
	switch {
	case rs.source != "" && !isHTTPURL(rs.source):
		rawPath = rs.source
		if _, err := os.Stat(rawPath); err != nil {
			return fmt.Errorf("stat AIX source %s: %w", rawPath, err)
		}
		if rs.sha256 != "" {
			if err := verifyFileSHA256(rawPath, rs.sha256); err != nil {
				return err
			}
		}
	default:
		name := sourceBaseName(rs.source, rs.s3MirrorName)
		rawPath = filepath.Join(cacheDir, name)
		if err := ostopia.Download(ctx, cfg, ostopia.DownloadSpec{
			Dest:         rawPath,
			URL:          rs.source,
			S3MirrorName: rs.s3MirrorName,
			SHA256:       rs.sha256,
		}, logf); err != nil {
			return err
		}
		cleanupRaw = false
	}
	if cleanupRaw {
		defer os.Remove(rawPath)
	}

	tmpOut := baseQCOW2 + ".tmp"
	defer os.Remove(tmpOut)

	if isArchiveName(rawPath) {
		logf("extracting QCOW2 disk image from %s (ignoring any bundled binaries/scripts)...", filepath.Base(rawPath))
		matched, err := extractQCOW2FromArchive(rawPath, tmpOut, rs.tarMember, logf)
		if err != nil {
			return err
		}
		logf("extracted %s -> %s", matched, baseQCOW2)
	} else {
		logf("copying base QCOW2 %s -> %s", rawPath, baseQCOW2)
		if err := qemubuild.CopyFile(rawPath, tmpOut); err != nil {
			return err
		}
	}

	if err := verifyQCOW2Magic(tmpOut); err != nil {
		return fmt.Errorf("extracted AIX disk %s is not a valid QCOW2 image: %w", tmpOut, err)
	}
	return os.Rename(tmpOut, baseQCOW2)
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func sourceBaseName(src, s3Name string) string {
	cand := src
	if cand == "" {
		cand = s3Name
	}
	if i := strings.IndexAny(cand, "?#"); i >= 0 {
		cand = cand[:i]
	}
	base := path.Base(cand)
	if base == "" || base == "." || base == "/" {
		return "aix73-source.tar.lz"
	}
	return base
}

func isArchiveName(p string) bool {
	lower := strings.ToLower(p)
	for _, suf := range []string{".tar.lz", ".tlz", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar"} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

// extractQCOW2FromArchive opens a .tar, .tar.lz, .tar.gz/.tgz, or .tar.xz
// archive and extracts only the matched regular .qcow2 member to dstPath.
// Any bundled executables, libraries, scripts, or non-regular files are skipped.
func extractQCOW2FromArchive(archivePath, dstPath, memberPattern string, logf func(string, ...any)) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var tr *tar.Reader
	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".tar.lz"), strings.HasSuffix(lower, ".tlz"):
		lr, err := lzip.NewReader(f)
		if err != nil {
			return "", fmt.Errorf("opening lzip archive %s: %w", archivePath, err)
		}
		tr = tar.NewReader(lr)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		gr, err := gzip.NewReader(f)
		if err != nil {
			return "", fmt.Errorf("opening gzip archive %s: %w", archivePath, err)
		}
		defer gr.Close()
		tr = tar.NewReader(gr)
	case strings.HasSuffix(lower, ".tar.xz"), strings.HasSuffix(lower, ".txz"):
		xr, err := xz.NewReader(f)
		if err != nil {
			return "", fmt.Errorf("opening xz archive %s: %w", archivePath, err)
		}
		tr = tar.NewReader(xr)
	case strings.HasSuffix(lower, ".tar"):
		tr = tar.NewReader(f)
	default:
		return "", fmt.Errorf("unsupported archive format for %s", archivePath)
	}

	var matchedName string
	var skipped int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("reading tar archive %s: %w", archivePath, err)
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if hdr.Typeflag != tar.TypeReg {
			skipped++
			continue
		}
		if isIgnoredArchiveMember(clean) {
			skipped++
			continue
		}
		if !matchesDiskMember(clean, memberPattern) {
			skipped++
			continue
		}

		// If no explicit pattern was given and we already extracted a fallback
		// *.qcow2, only replace it if this member is specifically aix73.qcow2.
		if matchedName != "" {
			if memberPattern != "" || strings.EqualFold(path.Base(matchedName), "aix73.qcow2") || !strings.EqualFold(path.Base(clean), "aix73.qcow2") {
				skipped++
				continue
			}
		}

		if logf != nil {
			logf("  extracting %s (%s)...", clean, qemubuild.FormatSize(hdr.Size))
		}
		out, err := os.Create(dstPath)
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return "", fmt.Errorf("extracting %s: %w", clean, err)
		}
		if err := out.Close(); err != nil {
			return "", err
		}
		matchedName = clean

		// Stop early once we have the exact preferred disk image so we do not
		// waste CPU decompressing trailing bundled binaries in large .tar.lz files.
		if memberPattern != "" || strings.EqualFold(path.Base(clean), "aix73.qcow2") {
			break
		}
	}

	if matchedName == "" {
		return "", fmt.Errorf("no matching .qcow2 disk image found in %s (skipped %d non-disk entries)", archivePath, skipped)
	}
	return matchedName, nil
}

// isIgnoredArchiveMember reports whether cleanPath points into a bundled binary
// directory or matches a known host script/executable we never want to extract.
func isIgnoredArchiveMember(cleanPath string) bool {
	if strings.HasPrefix(cleanPath, "/") || strings.HasPrefix(cleanPath, "..") {
		return true
	}
	for seg := range strings.SplitSeq(cleanPath, "/") {
		if seg == "bin" || seg == "lib" || seg == "lib64" {
			return true
		}
	}
	base := strings.ToLower(path.Base(cleanPath))
	switch {
	case strings.HasPrefix(base, "qemu-"),
		strings.HasSuffix(base, ".sh"),
		strings.HasSuffix(base, ".cmd"),
		strings.HasSuffix(base, ".bat"),
		strings.HasSuffix(base, ".exe"),
		strings.HasSuffix(base, ".dll"),
		strings.HasSuffix(base, ".dylib"),
		strings.HasSuffix(base, ".so"):
		return true
	}
	return false
}

func matchesDiskMember(cleanPath, pattern string) bool {
	base := path.Base(cleanPath)
	if pattern != "" {
		if cleanPath == pattern || base == pattern {
			return true
		}
		if ok, _ := path.Match(pattern, cleanPath); ok {
			return true
		}
		if ok, _ := path.Match(pattern, base); ok {
			return true
		}
		return false
	}
	return strings.HasSuffix(strings.ToLower(base), ".qcow2")
}

func verifyQCOW2Magic(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	var buf [4]byte
	if _, err := io.ReadFull(f, buf[:]); err != nil {
		return err
	}
	if !bytes.Equal(buf[:], qcow2Magic) {
		return fmt.Errorf("got magic %x, want QCOW2 magic %x", buf[:], qcow2Magic)
	}
	return nil
}

func verifyFileSHA256(p, want string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", p, got, want)
	}
	return nil
}

// QEMUArgs returns the qemu-system-ppc64 arguments for booting an AIX 7.3
// pseries guest with the patched sPAPR machine and vSCSI identity.
func QEMUArgs(name, diskPath, vscsiID string, ramMB, cpus, sshPort int, serialArg string) []string {
	if ramMB < 2048 {
		ramMB = 4096
	}
	if cpus < 2 {
		cpus = 2
	}
	if vscsiID == "" {
		vscsiID = qemu.AIX73VSCSIID
	}

	// Split RAM and vCPUs evenly across 2 NUMA nodes so aix-papr's 5-level
	// associativity topology matches what AIX 7.3 expects.
	halfRAM := ramMB / 2
	node0CPUs := cpus / 2
	if node0CPUs < 1 {
		node0CPUs = 1
	}
	if cpus%2 != 0 {
		cpus = node0CPUs * 2
	}

	args := []string{
		"-name", name,
		"-M", qemu.PPC64Machine,
		"-cpu", qemu.PPC64CPU,
		"-smp", fmt.Sprintf("%d,sockets=2,cores=%d,threads=1", cpus, node0CPUs),
		"-m", fmt.Sprintf("%dM", halfRAM*2),
		"-object", fmt.Sprintf("memory-backend-ram,id=ram0,size=%dM", halfRAM),
		"-object", fmt.Sprintf("memory-backend-ram,id=ram1,size=%dM", halfRAM),
		"-numa", fmt.Sprintf("node,nodeid=0,cpus=0-%d,memdev=ram0", node0CPUs-1),
		"-numa", fmt.Sprintf("node,nodeid=1,cpus=%d-%d,memdev=ram1", node0CPUs, cpus-1),
		"-display", "none",
		"-vga", "none",
		"-prom-env", "input-device=/vdevice/vty@71000000",
		"-prom-env", "output-device=/vdevice/vty@71000000",
		"-prom-env", "use-nvramrc?=true",
		"-prom-env", "nvramrc=" + slofNVRAMRC,
		"-boot", "order=c",
		"-device", "spapr-vscsi,id=scsi0",
		"-drive", fmt.Sprintf("file=%s,if=none,id=hd0,format=qcow2,cache=writeback", diskPath),
		"-device", fmt.Sprintf("scsi-hd,drive=hd0,bus=scsi0.0,x-aix-vscsi-id=%s", vscsiID),
		"-nic", fmt.Sprintf("user,model=spapr-vlan,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
	}
	if serialArg != "" {
		args = append(args, "-serial", serialArg)
	}
	return args
}

func buildAIX(ctx context.Context, tc *buildy.TargetContext, cfg ostopia.Config, rs resolvedSource, baseQCOW2, outQCOW2 string) error {
	tmpDir, err := os.MkdirTemp("", "aix-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	ramMB := parseIntOr(cfg.ExtraOr("ram", "4096"), 4096)
	cpus := parseIntOr(cfg.ExtraOr("cpus", "4"), 4)

	workDisk := filepath.Join(tmpDir, "work.qcow2")
	tc.Logf("copying base disk %s -> %s...", baseQCOW2, workDisk)
	if err := qemubuild.CopyFile(baseQCOW2, workDisk); err != nil {
		return err
	}

	// Cross-compile cigocacher for aix/ppc64 on the host.
	cigocacherBin := filepath.Join(tmpDir, "cigocacher")
	tc.Logf("cross-compiling cigocacher for aix/ppc64...")
	if err := qemubuild.BuildGoBinary(ctx, tc, cfg, cigocacherPkg, cigocacherBin, "aix", "ppc64", "-s -w"); err != nil {
		return fmt.Errorf("building cigocacher for aix/ppc64: %w", err)
	}

	signer, authorizedKey, err := qemubuild.EphemeralSSHKey()
	if err != nil {
		return err
	}

	// Boot 1: provision via serial console, then copy cigocacher over SSH and
	// shut down cleanly.
	tc.Logf("booting AIX 7.3 under patched qemu-system-ppc64 for provisioning (TCG boot takes ~2-4 min)...")
	if err := provisionAIX(ctx, tc, tmpDir, workDisk, rs.vscsiID, ramMB, cpus, signer, authorizedKey, cigocacherBin); err != nil {
		return err
	}

	// Boot 2: verify clean boot and password SSH login.
	tc.Logf("verifying provisioned AIX 7.3 image over password SSH...")
	if err := verifyAIX(ctx, tc, tmpDir, workDisk, rs.vscsiID, ramMB, cpus); err != nil {
		return err
	}

	tc.Logf("compacting final QCOW2 -> %s...", outQCOW2)
	if err := qemubuild.CompactQCOW2(ctx, tc, workDisk, outQCOW2); err != nil {
		return err
	}
	if st, err := os.Stat(outQCOW2); err == nil {
		tc.Logf("final AIX 7.3 image: %s (%s)", outQCOW2, qemubuild.FormatSize(st.Size()))
	}
	return nil
}

func provisionAIX(ctx context.Context, tc *buildy.TargetContext, tmpDir, workDisk, vscsiID string, ramMB, cpus int, signer ssh.Signer, authorizedKey, cigocacherBin string) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialSock := filepath.Join(tmpDir, "serial.sock")
	args := QEMUArgs("aix-provision", workDisk, vscsiID, ramMB, cpus, sshPort, fmt.Sprintf("unix:%s,server,nowait", serialSock))

	vm, err := qemubuild.StartRawVM(ctx, qemu.PPC64Binary, args, "", nil, tc.Logf)
	if err != nil {
		return err
	}
	defer func() {
		if vm != nil {
			vm.Kill()
		}
	}()

	con, err := qemubuild.DialSerialUnix(serialSock, vm.Done, 30*time.Second, tc.Logf)
	if err != nil {
		return err
	}
	defer con.Close()

	tc.Logf("waiting for AIX console login prompt...")
	if _, err := con.ExpectRegexp(loginRe, 12*time.Minute); err != nil {
		return fmt.Errorf("waiting for AIX login prompt: %w", err)
	}

	tc.Logf("logging in as root on serial console...")
	if err := con.SendLine("root"); err != nil {
		return err
	}
	if _, err := con.ExpectRegexp(shellRe, 2*time.Minute); err != nil {
		return fmt.Errorf("waiting for AIX root shell prompt: %w", err)
	}

	// runConsole runs cmd on the AIX root serial shell and waits for a
	// split-quoted marker so TTY echo of the command line never false-matches.
	runConsole := func(step, cmd string, timeout time.Duration) (string, error) {
		want := fmt.Sprintf("__OSTOPIA_%s_DONE__", step)
		send := fmt.Sprintf("%s; printf '__OSTOPIA_%s_%%s__\\n' DONE", cmd, step)
		if err := con.SendLine(send); err != nil {
			return "", fmt.Errorf("sending console step %s: %w", step, err)
		}
		out, err := con.Expect(want, timeout)
		if err != nil {
			return out, fmt.Errorf("waiting for console step %s (%s): %w", step, cmd, err)
		}
		return out, nil
	}

	// Confirm the interactive shell is synced before issuing provisioning commands.
	if _, err := runConsole("SYNC", "id", 2*time.Minute); err != nil {
		return err
	}

	// Relax password policy so the standard CI password ("admin") is accepted,
	// set root password without ADMCHG, install the ephemeral build SSH key in
	// root's actual home directory ("/" on AIX), update /etc/ssh/sshd_config so
	// root + password + pubkey auth take precedence over any existing directives,
	// add /usr/local/bin and /opt/freeware/bin to /etc/environment PATH, and
	// restart sshd.
	steps := []struct {
		name string
		cmd  string
	}{
		{"PWDPOL", `chsec -f /etc/security/user -s default -a minlen=0 -a minalpha=0 -a minother=0 -a maxage=0`},
		{"CHPASSWD", `echo "root:` + guestPassword + `" | chpasswd -c && pwdadm -c root`},
		{"SSHKEY", `ROOTHOME=$(awk -F: '$1=="root"{print $6}' /etc/passwd); [ -n "$ROOTHOME" ] || ROOTHOME=/; mkdir -p "$ROOTHOME/.ssh" /usr/local/bin && chmod 700 "$ROOTHOME/.ssh" && echo '` + authorizedKey + `' > "$ROOTHOME/.ssh/authorized_keys" && chmod 600 "$ROOTHOME/.ssh/authorized_keys"`},
		{"SSHDCFG", `cp /etc/ssh/sshd_config /etc/ssh/sshd_config.orig && (echo 'PermitRootLogin yes'; echo 'PasswordAuthentication yes'; echo 'PubkeyAuthentication yes'; echo 'UseDNS no'; awk '!/^[ \t]*(PermitRootLogin|PasswordAuthentication|PubkeyAuthentication|UseDNS)[ \t]/' /etc/ssh/sshd_config.orig) > /etc/ssh/sshd_config`},
		{"ENVPATH", `grep -q '/opt/freeware/bin' /etc/environment || (sed 's|^\(PATH=.*\)$|\1:/usr/local/bin:/opt/freeware/bin|' /etc/environment > /etc/environment.new && [ -s /etc/environment.new ] && mv /etc/environment.new /etc/environment) || true`},
		{"SSHD", `stopsrc -s sshd 2>/dev/null || true; sleep 1; startsrc -s sshd; sleep 2; lssrc -s sshd; lsdev -Cc adapter; ifconfig -a; netstat -an | grep '\.22 '`},
	}
	for _, st := range steps {
		out, err := runConsole(st.name, st.cmd, 3*time.Minute)
		if err != nil {
			return err
		}
		if st.name == "SSHD" {
			tc.Logf("AIX sshd/network status:\n%s", strings.TrimSpace(out))
		}
	}

	// Connect over SSH to upload cigocacher cleanly and remove the ephemeral key.
	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{
		ssh.PublicKeys(signer),
		ssh.Password(guestPassword),
	}, 3*time.Minute, tc.Logf)
	if err != nil {
		if diag, derr := runConsole("DIAG", `lssrc -s sshd; ifconfig -a; netstat -an | grep '\.22 '; tail -n 20 /var/adm/messages 2>/dev/null || true`, 30*time.Second); derr == nil {
			tc.Logf("AIX SSH diagnostics:\n%s", strings.TrimSpace(diag))
		}
		return fmt.Errorf("connecting to AIX over SSH during provisioning: %w", err)
	}

	tc.Logf("installing /usr/local/bin/cigocacher over SSH...")
	if err := qemubuild.SSHCopy(sc, cigocacherBin, "/usr/local/bin/cigocacher"); err != nil {
		sc.Close()
		return fmt.Errorf("copying cigocacher to AIX guest: %w", err)
	}
	if err := qemubuild.SSHRun(sc, `ROOTHOME=$(awk -F: '$1=="root"{print $6}' /etc/passwd); chmod 755 /usr/local/bin/cigocacher && rm -f "${ROOTHOME:-/}/.ssh/authorized_keys" && sync && uname -a && oslevel -s`, tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("finalizing AIX provisioning over SSH: %w", err)
	}

	tc.Logf("shutting down AIX provisioning VM...")
	aixShutdown(sc, tc.Logf)
	sc.Close()

	if err := vm.Wait(3 * time.Minute); err != nil {
		return fmt.Errorf("waiting for AIX provisioning VM shutdown: %w", err)
	}
	vm = nil
	return nil
}

// aixShutdown triggers a clean AIX poweroff over SSH without blocking forever
// when AIX stops sshd mid-shutdown and leaves QEMU slirp's TCP socket open.
func aixShutdown(sc *ssh.Client, logf func(string, ...any)) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = qemubuild.SSHRun(sc, `shutdown -F`, logf)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

func verifyAIX(ctx context.Context, tc *buildy.TargetContext, tmpDir, workDisk, vscsiID string, ramMB, cpus int) error {
	sshPort, err := qemubuild.FreeTCPPort()
	if err != nil {
		return err
	}
	serialLog := filepath.Join(tmpDir, "verify-serial.log")
	args := QEMUArgs("aix-verify", workDisk, vscsiID, ramMB, cpus, sshPort, "file:"+serialLog)

	vm, err := qemubuild.StartRawVM(ctx, qemu.PPC64Binary, args, serialLog, nil, tc.Logf)
	if err != nil {
		return err
	}
	defer func() {
		if vm != nil {
			vm.Kill()
		}
	}()

	sc, err := qemubuild.WaitForSSH(ctx, sshPort, guestUser, []ssh.AuthMethod{
		ssh.Password(guestPassword),
	}, 10*time.Minute, tc.Logf)
	if err != nil {
		return fmt.Errorf("verify boot SSH failed: %w", err)
	}

	if err := qemubuild.SSHRun(sc, `uname -a && oslevel -s && df -g / && ls -l /usr/local/bin/cigocacher`, tc.Logf); err != nil {
		sc.Close()
		return fmt.Errorf("verify smoke check failed: %w", err)
	}

	aixShutdown(sc, tc.Logf)
	sc.Close()

	if err := vm.Wait(3 * time.Minute); err != nil {
		return fmt.Errorf("waiting for AIX verify VM shutdown: %w", err)
	}
	vm = nil
	return nil
}

func parseIntOr(s string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return def
	}
	return n
}
