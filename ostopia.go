// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package ostopia is the core library for OStopia, Tailscale's Go-native
// multi-OS, multi-version, multi-architecture VM image builder.
package ostopia

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/buildy"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/vmm/qemu"
)

// Config holds deployment and runtime parameters for image builds.
// External callers (such as tailscale/corp's image build wrapper) populate
// S3Bucket, S3KMSKey, ECRRepo, RepoRoot, LayoutFunc, and RecordBootExtents;
// standalone OStopia builds work locally with zero AWS configuration.
type Config struct {
	// OutputRoot is the local root directory for built version dirs.
	// Defaults to "./output".
	OutputRoot string

	// CacheRoot is the host cache directory for downloaded ISOs, cloud images,
	// debs, and component state. Defaults to $HOME/.cache.
	CacheRoot string

	// RepoRoot is an optional git repository checkout path used for revision
	// stamping and repo-backed components. Defaults to the current git
	// top-level or working directory.
	RepoRoot string

	// GoBin is the path to the Go toolchain binary (defaults to "go").
	GoBin string

	// S3Bucket is the S3 bucket for publishing images, ISO mirrors, cached
	// QEMU/Firecracker binaries, and component cache metadata.
	S3Bucket string

	// S3Region is the AWS region for S3Bucket and ECRRepo (defaults to us-east-1).
	S3Region string

	// S3KMSKey is an optional KMS key ARN for SSE-KMS on S3 uploads.
	S3KMSKey string

	// ECRRepo is an optional ECR repository URL for component Docker caches.
	ECRRepo string

	// ISOMirrorS3Prefix is the S3 key prefix under S3Bucket holding mirrored
	// base ISOs and cloud images (defaults to "iso"). Used when BUILDKITE=true.
	ISOMirrorS3Prefix string

	// QEMUS3Prefix is the S3 key prefix under S3Bucket holding cached static
	// QEMU builds (defaults to "qemu").
	QEMUS3Prefix string

	// Channel is the release channel (ChannelStable or ChannelUnstable).
	Channel image.Channel

	// LayoutFunc optionally maps a [image.Spec] to the relative directory/S3
	// prefix under which its version directories are written.
	// When nil, defaults to spec.ID() (e.g. "linux-ubuntu-24.04-amd64").
	// Callers migrating from legacy bucket layouts (such as "<os>/<vmm>") can
	// override this without changing any builder implementation.
	LayoutFunc func(spec image.Spec) string

	// Buildy holds buildy execution options (Jobs, UseCache, PushCache,
	// DryRun, Force, ForceTargets, Verbose, WebAddr, Stdout, Stderr).
	Buildy buildy.RunOptions

	// RecordBootExtents optionally boots the freshly packaged image in dir and
	// writes boot-extents.tar.zst inside dir. When nil, boot-extents recording
	// is skipped.
	RecordBootExtents func(ctx context.Context, spec image.Spec, dir string) error

	// Extra carries optional key=value overrides (such as disk-size, ram, cpus,
	// kernel-series, or kernel-version).
	Extra map[string]string
}

// Normalize fills in default values on a copy of c.
func (c Config) Normalize() (Config, error) {
	if c.OutputRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return c, err
		}
		c.OutputRoot = filepath.Join(wd, "output")
	}
	absOut, err := filepath.Abs(c.OutputRoot)
	if err != nil {
		return c, err
	}
	c.OutputRoot = absOut

	if c.CacheRoot == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return c, err
		}
		c.CacheRoot = filepath.Join(home, ".cache")
	}
	if c.RepoRoot == "" {
		if out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output(); err == nil {
			c.RepoRoot = strings.TrimSpace(string(out))
		} else if wd, err := os.Getwd(); err == nil {
			c.RepoRoot = wd
		}
	}
	if c.GoBin == "" {
		c.GoBin = "go"
	}
	if c.S3Region == "" {
		c.S3Region = "us-east-1"
	}
	if c.ISOMirrorS3Prefix == "" {
		c.ISOMirrorS3Prefix = "iso"
	}
	if c.QEMUS3Prefix == "" {
		c.QEMUS3Prefix = "qemu"
	}
	if c.Channel == "" {
		c.Channel = image.ChannelStable
	}
	if c.Channel != image.ChannelStable && c.Channel != image.ChannelUnstable {
		return c, fmt.Errorf("invalid channel %q (want %q or %q)", c.Channel, image.ChannelStable, image.ChannelUnstable)
	}
	c.Buildy.Channel = string(c.Channel)
	if c.Buildy.StateDir == "" {
		c.Buildy.StateDir = filepath.Join(c.OutputRoot, ".buildy")
	}
	return c, nil
}

// LayoutPrefix returns the slash-separated output/S3 prefix for spec.
func (c Config) LayoutPrefix(spec image.Spec) string {
	if c.LayoutFunc != nil {
		if p := strings.Trim(c.LayoutFunc(spec), "/"); p != "" {
			return p
		}
	}
	return spec.ID()
}

// ExtraOr returns Extra[key] if non-empty, else fallback.
func (c Config) ExtraOr(key, fallback string) string {
	if c.Extra != nil {
		if v := c.Extra[key]; v != "" {
			return v
		}
	}
	return fallback
}

// Builder registers an image's build targets onto a [buildy.Build].
// Standard target names across all builders are:
//   - "download": fetch and verify upstream base images/ISOs (where applicable)
//   - "build":    produce local image artifacts into a fresh version dir
//   - "push":     record boot extents (if hooked) and upload artifacts to S3
type Builder interface {
	// Spec returns the structured multi-distro/multi-version/multi-arch
	// identity of the image (e.g. linux-ubuntu-24.04-amd64).
	Spec() image.Spec

	// Aliases returns optional short convenience names (e.g. "ubuntu",
	// "alpine", "windows") that also resolve to this builder in a Registry.
	Aliases() []string

	// Desc returns a concise one-line description of the image.
	Desc() string

	// Register populates b with all targets for this image using cfg.
	Register(b *buildy.Build, cfg Config) error
}

// Registry holds a set of image builders indexed by canonical [image.Spec.ID]
// and optional short aliases.
type Registry struct {
	byID    map[string]Builder
	aliases map[string]string // alias -> canonical ID
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		byID:    make(map[string]Builder),
		aliases: make(map[string]string),
	}
}

// Register adds b to r under its canonical Spec.ID() and any declared aliases.
// It panics on duplicate canonical IDs or conflicting aliases.
func (r *Registry) Register(b Builder) {
	id := b.Spec().ID()
	if id == "" {
		panic("ostopia: builder has empty Spec.ID()")
	}
	if _, dup := r.byID[id]; dup {
		panic(fmt.Sprintf("ostopia: duplicate builder %q", id))
	}
	r.byID[id] = b
	for _, a := range b.Aliases() {
		if a == "" || a == id {
			continue
		}
		if prev, dup := r.aliases[a]; dup {
			panic(fmt.Sprintf("ostopia: alias %q already mapped to %q (cannot map to %q)", a, prev, id))
		}
		r.aliases[a] = id
	}
}

// Lookup finds a builder by its canonical Spec.ID() or a registered alias.
func (r *Registry) Lookup(name string) Builder {
	if b, ok := r.byID[name]; ok {
		return b
	}
	if id, ok := r.aliases[name]; ok {
		return r.byID[id]
	}
	return nil
}

// LookupForArch finds a builder by canonical Spec.ID() or alias, preferring
// the sibling variant matching arch when name does not carry an explicit
// architecture suffix (such as "-amd64" or "-arm64") and a matching sibling is
// registered.
func (r *Registry) LookupForArch(name, arch string) Builder {
	b := r.Lookup(name)
	if b == nil || arch == "" {
		return b
	}
	if _, exactID := r.byID[name]; exactID || hasArchSuffix(name) {
		return b
	}
	spec := b.Spec()
	if spec.Arch == arch {
		return b
	}
	want := spec
	want.Arch = arch
	if sib, ok := r.byID[want.ID()]; ok {
		return sib
	}
	return b
}

func hasArchSuffix(name string) bool {
	for _, suf := range []string{"-amd64", "-arm64", "-s390x", "-ppc64", "-386", "-i386", "-riscv64"} {
		if strings.HasSuffix(name, suf) {
			return true
		}
	}
	return false
}

// CompareImageID compares two hyphen-separated image IDs component by
// component without allocating. When corresponding components both begin with
// an ASCII digit and parse as floating-point numbers, they are compared
// numerically before falling back to lexical comparison, so
// "android-aosp-8.1-arm64" sorts before "android-aosp-14-amd64" and
// "linux-rocky-8-amd64" sorts before "linux-rocky-10-amd64".
func CompareImageID(a, b string) int {
	for {
		ac, arest, ahas := strings.Cut(a, "-")
		bc, brest, bhas := strings.Cut(b, "-")
		if ac != bc {
			if len(ac) > 0 && len(bc) > 0 && isASCIIDigit(ac[0]) && isASCIIDigit(bc[0]) {
				af, aerr := strconv.ParseFloat(ac, 64)
				bf, berr := strconv.ParseFloat(bc, 64)
				if aerr == nil && berr == nil {
					if c := cmp.Compare(af, bf); c != 0 {
						return c
					}
				}
			}
			return cmp.Compare(ac, bc)
		}
		if !ahas || !bhas {
			if ahas == bhas {
				return 0
			}
			if !ahas {
				return -1
			}
			return 1
		}
		a, b = arest, brest
	}
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// Matching returns all registered builders whose Spec satisfies f, sorted by ID.
func (r *Registry) Matching(f image.Filter) []Builder {
	ids := make([]string, 0, len(r.byID))
	for id, b := range r.byID {
		if b.Spec().Matches(f) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, CompareImageID)
	out := make([]Builder, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.byID[id])
	}
	return out
}

// IDs returns all registered canonical image IDs in sorted order.
func (r *Registry) IDs() []string {
	ids := make([]string, 0, len(r.byID))
	for id := range r.byID {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, CompareImageID)
	return ids
}

// List writes a formatted table of builders matching f to w.
func (r *Registry) List(w io.Writer, f image.Filter) {
	for _, b := range r.Matching(f) {
		var aliasNote string
		if al := b.Aliases(); len(al) > 0 {
			aliasNote = " [" + strings.Join(al, ", ") + "]"
		}
		fmt.Fprintf(w, "  %-30s %s%s\n", b.Spec().ID(), b.Desc(), aliasNote)
	}
}

// VersionDir holds the path and parsed metadata of a newly minted local image
// version directory.
type VersionDir struct {
	Dir       string // absolute path: <OutputRoot>/<Prefix>/<Version>
	Prefix    string // slash-separated prefix (e.g. "linux-ubuntu-24.04-amd64")
	Version   string // <Timestamp>-<GitHash>[-unstable]
	Timestamp string // UTC RFC3339-basic timestamp
	GitHash   string // 10-char hex commit hash
	Channel   image.Channel
}

// MintVersionDir creates a fresh <OutputRoot>/<prefix>/<ts>-<hash>[-unstable]
// directory for spec and returns its metadata.
func MintVersionDir(cfg Config, spec image.Spec) (*VersionDir, error) {
	prefix := cfg.LayoutPrefix(spec)
	ts := time.Now().UTC().Format(image.VersionTimeLayout)
	gitHash := shortGitHash(cfg.RepoRoot)
	ver := ts + "-" + gitHash
	if cfg.Channel == image.ChannelUnstable {
		ver += image.UnstableVersionSuffix
	}
	dir := filepath.Join(cfg.OutputRoot, filepath.FromSlash(prefix), ver)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("creating version dir %s: %w", dir, err)
	}
	return &VersionDir{
		Dir:       dir,
		Prefix:    prefix,
		Version:   ver,
		Timestamp: ts,
		GitHash:   gitHash,
		Channel:   cfg.Channel,
	}, nil
}

// S3Prefix returns the slash-separated S3 key prefix for vd.
func (vd *VersionDir) S3Prefix() string {
	return path.Join(vd.Prefix, vd.Version)
}

func shortGitHash(repoRoot string) string {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	if repoRoot != "" {
		cmd.Dir = repoRoot
	}
	out, err := cmd.Output()
	if err != nil {
		return "0000000000"
	}
	h := strings.TrimSpace(string(out))
	if len(h) > 10 {
		h = h[:10]
	}
	return h
}

// ManifestSpec describes the artifacts in a version directory for manifest.json.
type ManifestSpec struct {
	Spec            image.Spec
	Hypervisor      image.Hypervisor
	DiskFile        string // defaults to "disk.qcow2"
	KernelFile      string
	InitrdFile      string
	EFIKernelFile   string
	SnapshotFile    string
	BootExtentsFile string
	USBTablet       bool
	KernelVersion   string
}

// WriteManifest constructs an [image.Manifest] for vd and writes manifest.json
// inside vd.Dir.
func WriteManifest(vd *VersionDir, spec ManifestSpec) (*image.Manifest, error) {
	if spec.DiskFile == "" {
		spec.DiskFile = "disk.qcow2"
	}
	m := &image.Manifest{
		Schema:          1,
		ID:              spec.Spec.ID(),
		OS:              spec.Spec.OS,
		Distro:          spec.Spec.Distro,
		OSVersion:       spec.Spec.Version,
		Arch:            spec.Spec.Arch,
		Hypervisor:      spec.Hypervisor,
		DiskFile:        spec.DiskFile,
		KernelFile:      spec.KernelFile,
		InitrdFile:      spec.InitrdFile,
		EFIKernelFile:   spec.EFIKernelFile,
		SnapshotFile:    spec.SnapshotFile,
		BootExtentsFile: spec.BootExtentsFile,
		Channel:         vd.Channel,
		BuildTime:       vd.Timestamp,
		GitHash:         vd.GitHash,
		Version:         vd.Version,
		BuildHost: image.BuildHost{
			Hostname: hostnameOrUnknown(),
			GOOS:     runtime.GOOS,
			GOARCH:   runtime.GOARCH,
		},
		Buildkite: collectBuildkiteEnv(),
	}
	switch spec.Hypervisor {
	case image.HypervisorQEMU:
		bin, machine, cpu := qemu.DefaultsForArch(spec.Spec.Arch)
		m.QEMU = &image.QEMUInfo{
			Binary:    bin,
			Version:   qemu.Version,
			CPU:       cpu,
			Machine:   machine,
			USBTablet: spec.USBTablet,
		}
	case image.HypervisorFirecracker:
		if spec.KernelVersion == "" {
			return nil, errors.New("KernelVersion is required when Hypervisor is firecracker")
		}
		m.Firecracker = &image.FirecrackerInfo{
			KernelVersion: spec.KernelVersion,
		}
	default:
		if spec.KernelVersion != "" {
			m.Firecracker = &image.FirecrackerInfo{
				KernelVersion: spec.KernelVersion,
			}
		}
	}
	if err := m.WriteFile(filepath.Join(vd.Dir, "manifest.json")); err != nil {
		return nil, err
	}
	return m, nil
}

// Publish writes manifest.json, optionally runs cfg.RecordBootExtents and
// rewrites manifest.json with boot_extents_file, and uploads files to S3 with
// SSE-KMS and channel object tagging.
func Publish(ctx context.Context, cfg Config, vd *VersionDir, spec ManifestSpec, files []string, logf func(string, ...any)) error {
	if _, err := WriteManifest(vd, spec); err != nil {
		return err
	}

	uploadFiles := append([]string(nil), files...)
	if cfg.RecordBootExtents != nil {
		logf("recording boot extents for %s in %s", spec.Spec.ID(), vd.Dir)
		if err := cfg.RecordBootExtents(ctx, spec.Spec, vd.Dir); err != nil {
			return fmt.Errorf("recording boot extents: %w", err)
		}
		spec.BootExtentsFile = bootextents.FileName
		if _, err := WriteManifest(vd, spec); err != nil {
			return err
		}
		uploadFiles = append(uploadFiles, bootextents.FileName)
	}
	uploadFiles = append(uploadFiles, "manifest.json")

	if cfg.S3Bucket == "" {
		return errors.New("S3Bucket is required to push image artifacts")
	}
	cli, err := NewS3Client(ctx, cfg.S3Region)
	if err != nil {
		return err
	}

	prefix := vd.S3Prefix()
	for _, name := range uploadFiles {
		localPath := filepath.Join(vd.Dir, name)
		key := prefix + "/" + name
		logf("uploading s3://%s/%s", cfg.S3Bucket, key)
		if err := UploadS3File(ctx, cli, cfg.S3Bucket, key, localPath, cfg.S3KMSKey, string(vd.Channel)); err != nil {
			return fmt.Errorf("uploading %s: %w", name, err)
		}
	}
	logf("published %s %s image %s", vd.Channel, spec.Spec.ID(), vd.Version)
	return nil
}

// NewS3Client constructs an AWS S3 client for region.
func NewS3Client(ctx context.Context, region string) (*s3.Client, error) {
	if region == "" {
		region = "us-east-1"
	}
	acfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}
	return s3.NewFromConfig(acfg), nil
}

// UploadS3File uploads localPath to s3://bucket/key with optional SSE-KMS and
// optional channel object tagging.
func UploadS3File(ctx context.Context, cli *s3.Client, bucket, key, localPath, kmsKey, channel string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	in := &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   f,
	}
	if strings.HasSuffix(key, ".json") {
		in.ContentType = aws.String("application/json")
	}
	if kmsKey != "" {
		in.ServerSideEncryption = s3types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(kmsKey)
	}
	if channel != "" {
		in.Tagging = aws.String("channel=" + channel)
	}
	_, err = cli.PutObject(ctx, in)
	return err
}

func hostnameOrUnknown() string {
	h, _ := os.Hostname()
	return cmp.Or(h, "unknown")
}

func collectBuildkiteEnv() map[string]string {
	if os.Getenv("BUILDKITE") != "true" {
		return nil
	}
	m := map[string]string{}
	for _, k := range []string{
		"BUILDKITE_BUILD_NUMBER",
		"BUILDKITE_BUILD_URL",
		"BUILDKITE_BRANCH",
		"BUILDKITE_COMMIT",
		"BUILDKITE_PIPELINE_SLUG",
		"BUILDKITE_AGENT_NAME",
	} {
		if v := os.Getenv(k); v != "" {
			m[k] = v
		}
	}
	return m
}
