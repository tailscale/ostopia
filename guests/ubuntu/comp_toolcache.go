// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
	"golang.org/x/sync/errgroup"
)

// ToolCacheSpec describes one repo tool wrapper to pre-warm into
// /home/ubuntu/.cache/<CacheSubdir>.
type ToolCacheSpec struct {
	Name        string
	Wrapper     string // path relative to RepoRoot (defaults to "tool/"+Name)
	RevFile     string // path relative to RepoRoot
	VersionArg  string // argument passed to trigger download
	CacheSubdir string // directory under ~/.cache
}

// ToolCacheConfig configures the pre-downloaded CLI tools component.
// OStopia owns the implementation; callers supply their repo's tool list.
type ToolCacheConfig struct {
	RepoRoot    string
	DownloadLib string // optional shared helper script hashed as an input
	Tools       []ToolCacheSpec
	StripPaths  []string // optional paths under ~/.cache removed after warming
}

// ToolCache returns the component that runs each configured tool wrapper in
// parallel against a scratch HOME and packs the resulting /home/ubuntu/.cache
// subtrees into a cached Docker image.
func ToolCache(cfg ToolCacheConfig) Component {
	return &toolCacheComponent{cfg: cfg}
}

type toolCacheComponent struct {
	cfg   ToolCacheConfig
	inner Component
}

func (c *toolCacheComponent) Name() string { return "toolcache" }

func (c *toolCacheComponent) Register(b *buildy.Build, env *Env) (string, error) {
	c.inner = NewDockerHomeComponent(DockerHomeSpec{
		ComponentName: "toolcache",
		Desc:          "Pre-populate /home/ubuntu/.cache for repo tool wrappers",
		Inputs: buildy.Inputs{
			HashFunc: func(_ context.Context, w io.Writer) error {
				return HashToolCacheInputs(w, c.cfg)
			},
		},
		Stage: func(ctx context.Context, _ *Env, tc *buildy.TargetContext, staging string) error {
			if err := ostopia.EnsureBins(ctx, []string{"unzip"}, tc.Logf); err != nil {
				return err
			}
			return stageToolCache(ctx, tc, c.cfg, staging)
		},
	})
	return c.inner.Register(b, env)
}

func (c *toolCacheComponent) Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Extract(ctx, env, tc, mnt)
}

func (c *toolCacheComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Finalize(ctx, env, tc, mnt)
}

// HashToolCacheInputs hashes the shared download lib, every tool wrapper, its
// rev file, and the strip list into w.
func HashToolCacheInputs(w io.Writer, cfg ToolCacheConfig) error {
	var rels []string
	if cfg.DownloadLib != "" {
		rels = append(rels, cfg.DownloadLib)
	}
	for _, t := range cfg.Tools {
		wrapper := t.Wrapper
		if wrapper == "" {
			wrapper = filepath.Join("tool", t.Name)
		}
		rels = append(rels, wrapper)
		if t.RevFile != "" {
			rels = append(rels, t.RevFile)
		}
	}
	sort.Strings(rels)
	for _, rel := range rels {
		p := filepath.Join(cfg.RepoRoot, rel)
		fmt.Fprintf(w, "%s\x00", filepath.ToSlash(rel))
		data, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("reading toolcache input %s: %w", p, err)
		}
		w.Write(data)
		w.Write([]byte{0})
	}
	for _, s := range cfg.StripPaths {
		fmt.Fprintf(w, "strip:%s\n", s)
	}
	return nil
}

func stageToolCache(ctx context.Context, tc *buildy.TargetContext, cfg ToolCacheConfig, staging string) error {
	guestCache := filepath.Join(staging, "rootfs/home/ubuntu/.cache")
	if err := os.MkdirAll(guestCache, 0755); err != nil {
		return err
	}

	workDir, err := os.MkdirTemp(staging, "work-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	workHome := filepath.Join(workDir, "home")
	workCache := filepath.Join(workHome, ".cache")
	if err := os.MkdirAll(workCache, 0755); err != nil {
		return err
	}

	if hostHome, err := os.UserHomeDir(); err == nil {
		for _, t := range cfg.Tools {
			src := filepath.Join(hostHome, ".cache", t.CacheSubdir)
			if st, err := os.Stat(src); err == nil && st.IsDir() {
				_ = tc.Command(ctx, "cp", "-a", src, filepath.Join(workCache, t.CacheSubdir))
			}
		}
	}

	baseEnv := filterEnv(os.Environ(), "HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME")
	baseEnv = append(baseEnv,
		"HOME="+workHome,
		"CHECKPOINT_DISABLE=1",
		"STRIPE_CLI_TELEMETRY_OPTOUT=1",
	)

	eg, gctx := errgroup.WithContext(ctx)
	for _, t := range cfg.Tools {
		eg.Go(func() error {
			wrapper := t.Wrapper
			if wrapper == "" {
				wrapper = filepath.Join("tool", t.Name)
			}
			var out bytes.Buffer
			cmd := exec.CommandContext(gctx, filepath.Join(cfg.RepoRoot, wrapper), t.VersionArg)
			cmd.Env = baseEnv
			cmd.Stdout = &out
			cmd.Stderr = &out
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("tool/%s failed: %w\n%s", t.Name, err, out.String())
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}

	for _, rel := range cfg.StripPaths {
		_ = os.Remove(filepath.Join(workCache, rel))
	}

	for _, t := range cfg.Tools {
		binPath := filepath.Join(workCache, t.CacheSubdir, t.Name)
		fi, err := os.Stat(binPath)
		if err != nil || fi.Mode().Perm()&0111 == 0 {
			return fmt.Errorf("toolcache: expected executable %s/%s missing after running tool/%s", t.CacheSubdir, t.Name, t.Name)
		}
		if err := tc.Command(ctx, "cp", "-a", filepath.Join(workCache, t.CacheSubdir), filepath.Join(guestCache, t.CacheSubdir)); err != nil {
			return err
		}
	}
	return nil
}
