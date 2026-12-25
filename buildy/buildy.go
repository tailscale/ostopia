// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package buildy is a lightweight, Bazel-inspired DAG build engine using Go
// as the build definition language.
//
// Targets declare dependencies, inputs (files, embedded filesystems, isolated
// Docker contexts, and Go hash callbacks), outputs (files or Docker images),
// optional remote caches (S3, ECR, Docker buildx), and native Go Run functions.
//
// Execution runs in two phases:
//   - Phase 1 resolves the DAG using only metadata (local hash files and remote
//     S3 HEAD lookups). On a clean machine with warm caches, a null build
//     downloads zero artifacts.
//   - Phase 2 runs ready targets in parallel (bounded by Jobs) and materializes
//     remote cache hits lazily only when a downstream target needs to build.
package buildy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"tailscale.com/util/set"
)

// Build holds a graph of named build targets.
type Build struct {
	mu      sync.Mutex
	targets map[string]*Target
	order   []string // insertion order for listing
}

// New returns an empty Build.
func New() *Build {
	return &Build{
		targets: make(map[string]*Target),
	}
}

// Target registers a named target on b.
// It panics on duplicate names or invalid Output declarations.
func (b *Build) Target(name string, t *Target) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if name == "" {
		panic("buildy: empty target name")
	}
	if _, ok := b.targets[name]; ok {
		panic(fmt.Sprintf("buildy: duplicate target %q", name))
	}
	if t.Output.File != "" && t.Output.DockerImage != "" {
		panic(fmt.Sprintf("buildy: target %q: Output.File and Output.DockerImage are mutually exclusive", name))
	}
	t.name = name
	b.targets[name] = t
	b.order = append(b.order, name)
}

// Lookup returns the registered target with the given name, or nil.
func (b *Build) Lookup(name string) *Target {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.targets[name]
}

// Order returns registered target names in registration order.
func (b *Build) Order() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.order))
	copy(out, b.order)
	return out
}

// List writes a formatted summary of all registered targets to w.
func (b *Build) List(w io.Writer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, name := range b.order {
		t := b.targets[name]
		fmt.Fprintf(w, "  %-28s %s\n", name, t.Desc)
	}
}

// Target describes a single node in the build DAG.
type Target struct {
	name string // set by Build.Target

	// Desc is a human-readable description shown by List and the web UI.
	Desc string

	// Deps lists names of prerequisite targets.
	Deps []string

	// Inputs declares what goes into the target's content-addressed input hash.
	Inputs Inputs

	// Output declares the artifact produced by this target for hash tracking.
	Output Output

	// Cache is an optional remote cache backend (nil means local-only).
	Cache Cache

	// AlwaysRun forces the target to execute even if its input hash matches a
	// previous run. This is useful for side-effect targets like S3 publishing
	// or builds that intentionally mint a fresh timestamped image every run.
	AlwaysRun bool

	// NoClean prevents Clean from deleting this target's output artifact.
	// Use for expensive-to-reproduce caches such as downloaded base ISOs.
	NoClean bool

	// Run executes the target to build its output artifact.
	Run func(ctx context.Context, tc *TargetContext) error

	// OnHit optionally runs after a remote cache hit is materialized locally
	// (for example, to extract a kernel file out of a cached Docker image).
	OnHit func(ctx context.Context, tc *TargetContext) error

	// OnBuilt optionally runs immediately after Run succeeds and before the
	// output is stored in the remote cache.
	OnBuilt func(ctx context.Context, tc *TargetContext) error
}

// Output declares the primary artifact a target produces.
// At most one field may be set.
type Output struct {
	// File is a local file path whose content SHA-256 is the output hash.
	// Sparse files are hashed efficiently by skipping holes via tb/sparse.
	File string

	// DockerImage is a local Docker image tag (e.g. "rootfs-base:latest").
	// The image ID is used as the output hash.
	DockerImage string
}

// FileOutput returns an Output tracking a local file at path.
func FileOutput(path string) Output { return Output{File: path} }

// DockerOutput returns an Output tracking a local Docker image tag.
func DockerOutput(image string) Output { return Output{DockerImage: image} }

// EmbedInput identifies files inside an embedded fs.FS to include in a target's
// input hash.
type EmbedInput struct {
	FS    fs.FS
	Paths []string // paths within FS; if empty, walks the entire FS
}

// ContextSource supplies a single file in an isolated Docker build context.
type ContextSource struct {
	// HostPath copies a file from the host filesystem.
	HostPath string
	// FS and FSPath copy a file from an fs.FS (such as an embed.FS).
	FS     fs.FS
	FSPath string
	// Data writes literal bytes into the build context.
	Data []byte
	// Mode optionally overrides the file mode (default 0644).
	Mode fs.FileMode
}

// HostFileSource returns a ContextSource referencing a file on the host.
func HostFileSource(path string) ContextSource { return ContextSource{HostPath: path} }

// EmbedFileSource returns a ContextSource referencing a file in fsys.
func EmbedFileSource(fsys fs.FS, path string) ContextSource {
	return ContextSource{FS: fsys, FSPath: path}
}

// BytesSource returns a ContextSource with literal file content.
func BytesSource(data []byte) ContextSource { return ContextSource{Data: data} }

// Inputs declares what goes into a target's input hash.
type Inputs struct {
	// Files are host file paths or glob patterns whose contents are hashed.
	Files []string

	// Embed lists embedded filesystems (or subpaths within them) to hash.
	Embed []EmbedInput

	// DockerContext maps relative destination paths inside an isolated Docker
	// build context directory to their sources. All declared sources are
	// automatically hashed and materialized into TargetContext.DockerContextDir
	// before Run executes.
	DockerContext map[string]ContextSource

	// HashFunc optionally writes additional deterministic data into the input
	// hash (for example, upstream version metadata or package index checksums).
	HashFunc func(ctx context.Context, w io.Writer) error
}

// TargetContext is passed to a target's Run, OnHit, and OnBuilt callbacks.
type TargetContext struct {
	// Name is the target's registered name.
	Name string
	// InputHash is the computed hex SHA-256 input hash for this target.
	InputHash string
	// Channel is the release channel ("stable" or "unstable").
	Channel string
	// StateDir is the directory where buildy stores hash metadata.
	StateDir string
	// DockerContextDir is the path to the materialized isolated Docker build
	// context when Inputs.DockerContext is non-empty.
	DockerContextDir string
	// UseCache reports whether remote cache reads are enabled.
	UseCache bool
	// PushCache reports whether remote cache writes are enabled.
	PushCache bool
	// CacheVars holds cache-injected parameters such as CACHE_FROM and CACHE_TO.
	CacheVars map[string]string

	out    io.Writer
	status *statusReporter
}

// Output returns the writer for this target's logs and command output.
func (tc *TargetContext) Output() io.Writer {
	if tc.out == nil {
		return os.Stderr
	}
	return tc.out
}

// Logf writes a formatted log line to the target's output stream.
func (tc *TargetContext) Logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	io.WriteString(tc.Output(), msg)
}

// RunCmd runs cmd with its stdout and stderr connected to the target's output
// stream (unless already set by the caller) and tracks its PID for CPU metrics.
func (tc *TargetContext) RunCmd(ctx context.Context, cmd *exec.Cmd) error {
	if cmd.Stdout == nil {
		cmd.Stdout = tc.Output()
	}
	if cmd.Stderr == nil {
		cmd.Stderr = tc.Output()
	}
	desc := strings.Join(cmd.Args, " ")
	if tc.status != nil {
		tc.status.SetStep(tc.Name, desc)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", desc, err)
	}
	if tc.status != nil && cmd.Process != nil {
		tc.status.SetPID(tc.Name, cmd.Process.Pid)
		defer tc.status.SetPID(tc.Name, 0)
	}
	err := cmd.Wait()
	if err != nil {
		return fmt.Errorf("command %q failed: %w", desc, err)
	}
	return nil
}

// Command is a convenience wrapper around RunCmd for running name with args.
func (tc *TargetContext) Command(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	return tc.RunCmd(ctx, cmd)
}

// CommandOutput runs name with args and returns its trimmed stdout.
// Stderr is forwarded to the target's output stream.
func (tc *TargetContext) CommandOutput(ctx context.Context, name string, args ...string) (string, error) {
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = tc.Output()
	if err := tc.RunCmd(ctx, cmd); err != nil {
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

// RunOptions configures a build execution.
type RunOptions struct {
	// StateDir stores local .inputhash and .outputhash files.
	// If empty, defaults to ".buildy" in the current working directory.
	StateDir string

	// Channel is the release channel ("stable" or "unstable").
	// Defaults to "stable".
	Channel string

	// UseCache enables reading from remote caches.
	UseCache bool

	// PushCache controls writing to remote caches: "true", "false", or "auto"
	// (which pushes on main branch in CI or whenever Channel is "unstable").
	PushCache string

	// Jobs bounds concurrent target execution.
	// If <= 0, defaults to runtime.NumCPU().
	// When Jobs == 1, target output streams directly to Stderr.
	Jobs int

	// DryRun resolves hashes and prints the plan without running targets.
	DryRun bool

	// Force ignores local and remote caches and rebuilds all requested targets.
	Force bool

	// ForceTargets forces rebuild of specific named targets.
	ForceTargets set.Set[string]

	// Verbose enables extra progress logging.
	Verbose bool

	// WebAddr, if non-empty, starts an HTTP status server on this address
	// (e.g. ":8080" or "127.0.0.1:0") for the duration of the build.
	WebAddr string

	// Stdout and Stderr default to os.Stdout and os.Stderr.
	Stdout io.Writer
	Stderr io.Writer
}

func (o *RunOptions) normalize() (RunOptions, error) {
	out := *o
	if out.StateDir == "" {
		out.StateDir = ".buildy"
	}
	if out.Channel == "" {
		out.Channel = "stable"
	}
	if out.Channel != "stable" && out.Channel != "unstable" {
		return out, fmt.Errorf("buildy: invalid channel %q (want stable or unstable)", out.Channel)
	}
	if out.PushCache == "" {
		out.PushCache = "auto"
	}
	if out.Jobs <= 0 {
		out.Jobs = runtime.NumCPU()
	}
	if out.Stdout == nil {
		out.Stdout = os.Stdout
	}
	if out.Stderr == nil {
		out.Stderr = os.Stderr
	}
	return out, nil
}

func resolvePushCache(mode, channel string) (bool, error) {
	switch mode {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	case "auto", "":
		if channel == "unstable" {
			return true, nil
		}
		branch := detectCIBranch()
		return branch == "main", nil
	default:
		return false, fmt.Errorf("invalid push-cache value %q (want true, false, or auto)", mode)
	}
}

func detectCIBranch() string {
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		return os.Getenv("GITHUB_REF_NAME")
	}
	if os.Getenv("BUILDKITE") == "true" {
		return os.Getenv("BUILDKITE_BRANCH")
	}
	return ""
}

// Clean removes local outputs (except NoClean targets) and hash state files.
func (b *Build) Clean(opts RunOptions) error {
	opts, err := opts.normalize()
	if err != nil {
		return err
	}
	var errs []error
	b.mu.Lock()
	order := append([]string(nil), b.order...)
	targets := make(map[string]*Target, len(b.targets))
	for k, v := range b.targets {
		targets[k] = v
	}
	b.mu.Unlock()

	sort.Strings(order)
	for _, name := range order {
		t := targets[name]
		if t.NoClean {
			continue
		}
		if t.Output.File != "" {
			if err := os.Remove(t.Output.File); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("removing %s: %w", t.Output.File, err))
			}
		}
		for _, suffix := range []string{".inputhash", ".outputhash"} {
			p := filepath.Join(opts.StateDir, name+suffix)
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("removing %s: %w", p, err))
			}
		}
	}
	return errors.Join(errs...)
}
