// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ostopia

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
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/tailscale/ostopia/vmm/qemu"
)

const (
	qemuCacheFormatVersion = "6"
	qemuCacheMarker        = ".installdep-cache-version"
	maxFirecrackerBinSize  = 64 << 20
)

var pkgMap = map[string]struct {
	dnf string
	apt string
}{
	"qemu-img":  {dnf: "qemu-img", apt: "qemu-utils"},
	"xorriso":   {dnf: "xorriso", apt: "xorriso"},
	"socat":     {dnf: "socat", apt: "socat"},
	"mke2fs":    {dnf: "e2fsprogs", apt: "e2fsprogs"},
	"debugfs":   {dnf: "e2fsprogs", apt: "e2fsprogs"},
	"e2fsck":    {dnf: "e2fsprogs", apt: "e2fsprogs"},
	"resize2fs": {dnf: "e2fsprogs", apt: "e2fsprogs"},
	"unzip":     {dnf: "unzip", apt: "unzip"},
	"xz":        {dnf: "xz", apt: "xz-utils"},
	"gcc":       {dnf: "gcc", apt: "gcc"},
	"patch":     {dnf: "patch", apt: "patch"},
}

// EnsureBins verifies that every binary in bins is available on PATH.
// On Buildkite hosts (BUILDKITE=true), missing binaries are auto-installed via
// dnf, yum, or apt-get under an exclusive flock so parallel build targets never
// race on package-manager locks.
func EnsureBins(ctx context.Context, bins []string, logf func(string, ...any)) error {
	missing := missingBins(bins)
	if len(missing) == 0 {
		return nil
	}
	if os.Getenv("BUILDKITE") != "true" {
		return fmt.Errorf("missing required build tools on PATH: %s (install them via your system package manager)", strings.Join(missing, ", "))
	}

	lockPath := filepath.Join(os.TempDir(), "ostopia-installdep.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0666)
	if err != nil {
		return fmt.Errorf("opening %s: %w", lockPath, err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("locking %s: %w", lockPath, err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	// Re-check after acquiring the lock in case a sibling target installed them.
	missing = missingBins(bins)
	if len(missing) == 0 {
		return nil
	}

	var mgr string
	switch {
	case hasBin("dnf"):
		mgr = "dnf"
	case hasBin("yum"):
		mgr = "yum"
	case hasBin("apt-get"):
		mgr = "apt-get"
	default:
		return fmt.Errorf("missing %s and no supported package manager (dnf/yum/apt-get) found", strings.Join(missing, ", "))
	}

	var pkgs []string
	seen := map[string]bool{}
	for _, b := range missing {
		pm, ok := pkgMap[b]
		if !ok {
			return fmt.Errorf("unknown package mapping for required binary %q", b)
		}
		p := pm.dnf
		if mgr == "apt-get" {
			p = pm.apt
		}
		if !seen[p] {
			seen[p] = true
			pkgs = append(pkgs, p)
		}
	}

	logf("deps: installing %v via %s", pkgs, mgr)
	if mgr == "apt-get" {
		if err := runSudo(ctx, "apt-get", "update", "-qq"); err != nil {
			return err
		}
		return runSudo(ctx, append([]string{"apt-get", "install", "-y", "-qq"}, pkgs...)...)
	}
	return runSudo(ctx, append([]string{mgr, "install", "-y", "-q"}, pkgs...)...)
}

func missingBins(bins []string) []string {
	var missing []string
	for _, b := range bins {
		if !hasBin(b) {
			missing = append(missing, b)
		}
	}
	return missing
}

func hasBin(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// hasQEMUImgZstd reports whether qemuImgBin supports zstd-compressed qcow2
// images.
func hasQEMUImgZstd(qemuImgBin string) bool {
	tmp, err := os.CreateTemp("", "ostopia-zstd-check-*.qcow2")
	if err != nil {
		return false
	}
	p := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(p)
	return exec.Command(qemuImgBin, "create", "-q", "-f", "qcow2", "-o", "compression_type=zstd", p, "64K").Run() == nil
}

// EnsureQEMU ensures that a usable QEMU is installed.
// On Buildkite hosts (BUILDKITE=true), it installs the pinned release in
// vmm/qemu at qemu.InstallDir. Elsewhere (local dev and GitHub Actions), any
// system qemu-system-x86_64 >= qemu.MinSystemVersion (10.2) is accepted
// without building QEMU from source.
func EnsureQEMU(ctx context.Context, cfg Config, logf func(string, ...any)) error {
	return ensureQEMU(ctx, cfg, "", qemu.MinSystemVersion, false, logf)
}

// EnsureQEMUForArch ensures that a usable QEMU for targetArch is installed.
// Outside Buildkite, arm64 and riscv64 builds accept any system QEMU >= 8.0
// (since both use the unversioned virt machine type) along with qemu-img,
// without requiring qemu-system-x86_64 or a source build.
func EnsureQEMUForArch(ctx context.Context, cfg Config, targetArch string, logf func(string, ...any)) error {
	minVer := qemu.MinSystemVersion
	if targetArch == "arm64" || targetArch == "riscv64" {
		minVer = "8.0"
	}
	return ensureQEMU(ctx, cfg, targetArch, minVer, false, logf)
}

// EnsureQEMUPinned ensures that at least the pinned qemu.Version (11.1.4) is
// installed at qemu.InstallDir (or on PATH outside Buildkite). Use this for
// guests whose artifacts depend on exact QEMU version compatibility, such as
// Windows migration snapshots.
func EnsureQEMUPinned(ctx context.Context, cfg Config, logf func(string, ...any)) error {
	return ensureQEMU(ctx, cfg, "", qemu.Version, false, logf)
}

// EnsureQEMUAIX ensures that a patched qemu-system-ppc64 supporting the
// x-aix-vscsi-id property is installed at qemu.InstallDir (or on PATH during
// local dev).
func EnsureQEMUAIX(ctx context.Context, cfg Config, logf func(string, ...any)) error {
	return ensureQEMU(ctx, cfg, "ppc64", qemu.Version, true, logf)
}

func ensureQEMU(ctx context.Context, cfg Config, targetArch, minSystemVersion string, needAIXPPC64 bool, logf func(string, ...any)) error {
	inBuildkite := os.Getenv("BUILDKITE") == "true"

	localOK, err := hasLocalQEMUInstall(qemu.InstallDir, qemu.Version)
	if err != nil {
		return err
	}
	if localOK && !hasQEMUImgZstd(filepath.Join(qemu.InstallDir, "bin", "qemu-img")) {
		localOK = false
	}
	if localOK && needAIXPPC64 && !hasAIXPatchedPPC64(filepath.Join(qemu.InstallDir, "bin", qemu.PPC64Binary)) {
		localOK = false
	}
	if !localOK && !inBuildkite {
		checkBin := "qemu-system-x86_64"
		switch targetArch {
		case "arm64":
			checkBin = qemu.ARM64Binary
		case "riscv64":
			checkBin = qemu.RISCV64Binary
		}
		if needAIXPPC64 {
			if p, err := exec.LookPath(qemu.PPC64Binary); err == nil && hasAIXPatchedPPC64(p) && hasQEMUImgZstd(qemu.ResolveBin("qemu-img")) {
				logf("qemu: found system AIX-patched %s; skipping pinned install", p)
				return nil
			}
		} else if ver, err := qemuBinVersion(checkBin); err == nil && compareDottedVersion(ver, minSystemVersion) >= 0 && hasBin("qemu-img") && hasQEMUImgZstd(qemu.ResolveBin("qemu-img")) {
			logf("qemu: found system %s %s >= %s; skipping source build", checkBin, ver, minSystemVersion)
			return nil
		}
	}

	var cli *s3.Client
	var keyPrefix string
	var s3Available, s3Complete bool
	if cfg.S3Bucket != "" {
		cli, err = NewS3Client(ctx, cfg.S3Region)
		if err == nil {
			keyPrefix = path.Join(strings.Trim(cfg.QEMUS3Prefix, "/"), qemu.Version, runtime.GOOS+"-"+runtime.GOARCH)
			s3Complete, err = s3QEMUComplete(ctx, cli, cfg.S3Bucket, keyPrefix+"/_COMPLETE")
			if err != nil && inBuildkite {
				return fmt.Errorf("checking s3://%s/%s/_COMPLETE: %w", cfg.S3Bucket, keyPrefix, err)
			}
			s3Available = err == nil
		}
	}

	if localOK && (!s3Available || s3Complete) {
		return nil
	}

	if err := prepareInstallPrefix(ctx, qemu.InstallDir); err != nil {
		return fmt.Errorf("preparing %s: %w", qemu.InstallDir, err)
	}

	if !localOK {
		if s3Complete {
			logf("qemu: downloading s3://%s/%s/ -> %s", cfg.S3Bucket, keyPrefix, qemu.InstallDir)
			if err := downloadQEMUFromS3(ctx, cli, cfg.S3Bucket, keyPrefix, qemu.InstallDir); err != nil {
				return fmt.Errorf("downloading qemu from S3: %w", err)
			}
		} else if runtime.GOOS == "linux" {
			logf("qemu: S3 cache miss; building %s via Docker", qemu.Version)
			if err := buildQEMUInDocker(ctx, qemu.Version, qemu.InstallDir); err != nil {
				return fmt.Errorf("building qemu in Docker: %w", err)
			}
		} else {
			return fmt.Errorf("install QEMU >= %s via your system package manager", qemu.Version)
		}
		ok, err := hasQEMUVersion(qemu.InstallDir, qemu.Version)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s/bin/qemu-system-x86_64 does not report version %s", qemu.InstallDir, qemu.Version)
		}
		if needAIXPPC64 && !hasAIXPatchedPPC64(filepath.Join(qemu.InstallDir, "bin", qemu.PPC64Binary)) {
			return fmt.Errorf("%s/bin/%s does not support aix-compat pseries machine property", qemu.InstallDir, qemu.PPC64Binary)
		}
		if err := os.WriteFile(filepath.Join(qemu.InstallDir, qemuCacheMarker), []byte(qemuCacheFormatVersion+"\n"), 0644); err != nil {
			return err
		}
	}

	if s3Available && !s3Complete {
		logf("qemu: uploading %s -> s3://%s/%s/", qemu.InstallDir, cfg.S3Bucket, keyPrefix)
		if err := uploadQEMUToS3(ctx, cli, cfg.S3Bucket, keyPrefix, qemu.InstallDir, cfg.S3KMSKey); err != nil {
			return fmt.Errorf("uploading qemu to S3: %w", err)
		}
	}
	return nil
}

// EnsureFirecrackerInS3 ensures the pinned Firecracker binary is present in
// cfg.S3Bucket at s3Key with wantSHA256, uploading it from releaseURL if missing.
func EnsureFirecrackerInS3(ctx context.Context, cfg Config, s3Key, releaseURL, tarballPath, wantSHA256 string, logf func(string, ...any)) error {
	if cfg.S3Bucket == "" {
		return nil
	}
	cli, err := NewS3Client(ctx, cfg.S3Region)
	if err != nil {
		return err
	}
	dst := fmt.Sprintf("s3://%s/%s", cfg.S3Bucket, s3Key)

	got, err := s3ObjectSHA256(ctx, cli, cfg.S3Bucket, s3Key)
	switch {
	case err == nil && got == wantSHA256:
		logf("firecracker: %s already present with matching sha256", dst)
		return nil
	case err == nil:
		return fmt.Errorf("%s has sha256 %s, want %s", dst, got, wantSHA256)
	case !errors.Is(err, errS3NotFound):
		return fmt.Errorf("checking %s: %w", dst, err)
	}

	logf("firecracker: %s missing; fetching %s", dst, releaseURL)
	bin, err := fetchTarballFile(ctx, releaseURL, tarballPath, wantSHA256)
	if err != nil {
		return err
	}
	in := &s3.PutObjectInput{
		Bucket:   aws.String(cfg.S3Bucket),
		Key:      aws.String(s3Key),
		Body:     bytes.NewReader(bin),
		Metadata: map[string]string{"mode": "0755"},
	}
	if cfg.S3KMSKey != "" {
		in.ServerSideEncryption = s3types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(cfg.S3KMSKey)
	}
	if _, err := cli.PutObject(ctx, in); err != nil {
		return fmt.Errorf("uploading %s: %w", dst, err)
	}
	logf("firecracker: uploaded %s (%d bytes)", dst, len(bin))
	return nil
}

var errS3NotFound = errors.New("S3 object not found")

func s3ObjectSHA256(ctx context.Context, cli *s3.Client, bucket, key string) (string, error) {
	out, err := cli.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return "", fmt.Errorf("%w: %v", errS3NotFound, err)
		}
		return "", err
	}
	defer out.Body.Close()
	h := sha256.New()
	if _, err := io.Copy(h, out.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isS3NotFound(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NotFound", "NoSuchKey":
			return true
		}
	}
	return false
}

func fetchTarballFile(ctx context.Context, url, name, wantSHA256 string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s not found in %s", name, url)
		}
		if err != nil {
			return nil, err
		}
		if hdr.Name != name {
			continue
		}
		if hdr.Size > maxFirecrackerBinSize {
			return nil, fmt.Errorf("%s is %d bytes (limit %d)", name, hdr.Size, maxFirecrackerBinSize)
		}
		bin, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(bin)
		if got := hex.EncodeToString(sum[:]); got != wantSHA256 {
			return nil, fmt.Errorf("%s sha256 = %s, want %s", name, got, wantSHA256)
		}
		return bin, nil
	}
}

func hasLocalQEMUInstall(prefix, want string) (bool, error) {
	b, err := os.ReadFile(filepath.Join(prefix, qemuCacheMarker))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if strings.TrimSpace(string(b)) != qemuCacheFormatVersion {
		return false, nil
	}
	return hasQEMUVersion(prefix, want)
}

func hasQEMUVersion(prefix, want string) (bool, error) {
	bin := filepath.Join(prefix, "bin", "qemu-system-x86_64")
	if _, err := os.Stat(bin); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	ver, err := qemuBinVersion(bin)
	if err != nil {
		return false, nil
	}
	return ver == want, nil
}

func hasAIXPatchedPPC64(bin string) bool {
	out, err := exec.Command(bin, "-device", "scsi-hd,help").CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "x-aix-vscsi-id")
}

func qemuBinVersion(bin string) (string, error) {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return "", err
	}
	for tok := range strings.FieldsSeq(string(out)) {
		if isDottedVersion(tok) {
			return tok, nil
		}
	}
	return "", fmt.Errorf("no version in %q", strings.TrimSpace(string(out)))
}

func isDottedVersion(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	return true
}

func compareDottedVersion(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := max(len(pa), len(pb))
	for i := range n {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func prepareInstallPrefix(ctx context.Context, prefix string) error {
	me, err := user.Current()
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(me.Uid)
	if err != nil {
		return err
	}
	if st, err := os.Stat(prefix); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) == uid {
			return nil
		}
	}
	if err := runSudo(ctx, "mkdir", "-p", prefix); err != nil {
		return err
	}
	group, err := user.LookupGroupId(me.Gid)
	if err != nil {
		return err
	}
	return runSudo(ctx, "chown", "-R", me.Username+":"+group.Name, prefix)
}

func buildQEMUInDocker(ctx context.Context, version, prefix string) error {
	tag := "qemu-builder:" + version
	ctxDir, err := os.MkdirTemp("", "qemu-docker-ctx-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(ctxDir)
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), qemu.Dockerfile, 0644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "aix73-pseries.patch"), qemu.AIX73Patch, 0644); err != nil {
		return err
	}

	build := exec.CommandContext(ctx, "docker", "build",
		"-t", tag,
		"--build-arg", "QEMU_VERSION="+version,
		"--build-arg", "QEMU_PREFIX="+prefix,
		"--build-arg", "QEMU_SHA256="+qemu.TarballSHA256,
		ctxDir)
	build.Stdout = os.Stderr
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		return err
	}

	cidOut, err := exec.CommandContext(ctx, "docker", "create", tag).Output()
	if err != nil {
		return err
	}
	cid := strings.TrimSpace(string(cidOut))
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = exec.CommandContext(rmCtx, "docker", "rm", cid).Run()
	}()

	cp := exec.CommandContext(ctx, "docker", "cp", cid+":"+prefix+"/.", prefix)
	cp.Stdout = os.Stderr
	cp.Stderr = os.Stderr
	return cp.Run()
}

func s3QEMUComplete(ctx context.Context, cli *s3.Client, bucket, key string) (bool, error) {
	out, err := cli.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return false, nil
		}
		return false, err
	}
	return out.Metadata["cache-version"] == qemuCacheFormatVersion, nil
}

func downloadQEMUFromS3(ctx context.Context, cli *s3.Client, bucket, keyPrefix, localPrefix string) error {
	pager := s3.NewListObjectsV2Paginator(cli, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(keyPrefix + "/"),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			rel := strings.TrimPrefix(key, keyPrefix+"/")
			if rel == "" || rel == "_COMPLETE" {
				continue
			}
			dst := filepath.Join(localPrefix, filepath.FromSlash(rel))
			if err := downloadQEMUObject(ctx, cli, bucket, key, dst); err != nil {
				return err
			}
		}
	}
	return nil
}

func downloadQEMUObject(ctx context.Context, cli *s3.Client, bucket, key, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := cli.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return err
	}
	defer out.Body.Close()

	mode := os.FileMode(0644)
	if s := out.Metadata["mode"]; s != "" {
		if m, err := strconv.ParseUint(s, 0, 32); err == nil {
			mode = os.FileMode(m) & fs.ModePerm
		}
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.ReadFrom(out.Body); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

func uploadQEMUToS3(ctx context.Context, cli *s3.Client, bucket, keyPrefix, localPrefix, kmsKey string) error {
	err := filepath.WalkDir(localPrefix, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(localPrefix, p)
		if err != nil {
			return err
		}
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		in := &s3.PutObjectInput{
			Bucket:   aws.String(bucket),
			Key:      aws.String(keyPrefix + "/" + filepath.ToSlash(rel)),
			Body:     f,
			Metadata: map[string]string{"mode": fmt.Sprintf("0%o", st.Mode().Perm())},
		}
		if kmsKey != "" {
			in.ServerSideEncryption = s3types.ServerSideEncryptionAwsKms
			in.SSEKMSKeyId = aws.String(kmsKey)
		}
		_, err = cli.PutObject(ctx, in)
		return err
	})
	if err != nil {
		return err
	}
	in := &s3.PutObjectInput{
		Bucket:   aws.String(bucket),
		Key:      aws.String(keyPrefix + "/_COMPLETE"),
		Body:     strings.NewReader(qemuCacheFormatVersion + "\n"),
		Metadata: map[string]string{"cache-version": qemuCacheFormatVersion},
	}
	if kmsKey != "" {
		in.ServerSideEncryption = s3types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(kmsKey)
	}
	_, err = cli.PutObject(ctx, in)
	return err
}

func runSudo(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "sudo", args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
