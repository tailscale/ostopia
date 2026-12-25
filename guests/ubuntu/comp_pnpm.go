// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tailscale/ostopia/buildy"
)

// PNPMCacheConfig configures the pnpm store and Playwright browser cache
// component. Callers supply repo-specific wrapper paths and rev files.
type PNPMCacheConfig struct {
	RepoRoot          string   // repository root scanned for pnpm-lock.yaml files
	PNPMWrapper       string   // path relative to RepoRoot, e.g. "tool/pnpm"
	NodeWrapper       string   // path relative to RepoRoot, e.g. "tool/node"
	RevFiles          []string // paths relative to RepoRoot, e.g. ["pnpm.rev", "node.rev"]
	SkipPaths         []string // optional relative directory paths to prune while scanning
	RequirePlaywright bool     // if true, fail if no Playwright browsers are installed
}

// PNPMCache returns the component that warms the pnpm package store and
// Playwright Chromium browsers under /home/ubuntu/.cache.
func PNPMCache(cfg PNPMCacheConfig) Component {
	return &pnpmCacheComponent{cfg: cfg}
}

type pnpmCacheComponent struct {
	cfg   PNPMCacheConfig
	inner Component
}

func (c *pnpmCacheComponent) Name() string { return "pnpmcache" }

func (c *pnpmCacheComponent) Register(b *buildy.Build, env *Env) (string, error) {
	c.inner = NewDockerHomeComponent(DockerHomeSpec{
		ComponentName: "pnpmcache",
		Desc:          "Warm pnpm package store and Playwright browser cache",
		Inputs: buildy.Inputs{
			HashFunc: func(_ context.Context, w io.Writer) error {
				return HashPNPMInputs(w, c.cfg)
			},
		},
		Stage: func(ctx context.Context, _ *Env, tc *buildy.TargetContext, staging string) error {
			return stagePNPMCache(ctx, tc, c.cfg, staging)
		},
	})
	return c.inner.Register(b, env)
}

func (c *pnpmCacheComponent) Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Extract(ctx, env, tc, mnt)
}

func (c *pnpmCacheComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Finalize(ctx, env, tc, mnt)
}

// DiscoverPNPMLockfiles finds all pnpm-lock.yaml files under repoRoot,
// pruning node_modules, .git, output, and any configured skipPaths.
func DiscoverPNPMLockfiles(repoRoot string, skipPaths []string) ([]string, error) {
	skip := make(map[string]bool, len(skipPaths))
	for _, s := range skipPaths {
		skip[filepath.Clean(filepath.Join(repoRoot, s))] = true
	}
	var locks []string
	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[filepath.Clean(p)] {
				return filepath.SkipDir
			}
			switch d.Name() {
			case "node_modules", ".git", "output":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "pnpm-lock.yaml" {
			locks = append(locks, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(locks)
	return locks, nil
}

// HashPNPMInputs writes all pnpm lockfiles, wrapper scripts, and rev files into w.
func HashPNPMInputs(w io.Writer, cfg PNPMCacheConfig) error {
	locks, err := DiscoverPNPMLockfiles(cfg.RepoRoot, cfg.SkipPaths)
	if err != nil {
		return err
	}
	var inputs []string
	inputs = append(inputs, locks...)
	for _, rel := range append([]string{cfg.PNPMWrapper, cfg.NodeWrapper}, cfg.RevFiles...) {
		if rel == "" {
			continue
		}
		inputs = append(inputs, filepath.Join(cfg.RepoRoot, rel))
	}
	sort.Strings(inputs)
	for _, p := range inputs {
		rel, _ := filepath.Rel(cfg.RepoRoot, p)
		fmt.Fprintf(w, "%s\x00", filepath.ToSlash(rel))
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		w.Write(data)
		w.Write([]byte{0})
	}
	return nil
}

func stagePNPMCache(ctx context.Context, tc *buildy.TargetContext, cfg PNPMCacheConfig, staging string) error {
	guestHome := filepath.Join(staging, "rootfs/home/ubuntu")
	guestCache := filepath.Join(guestHome, ".cache")
	if err := os.MkdirAll(guestCache, 0755); err != nil {
		return err
	}

	if hostHome, err := os.UserHomeDir(); err == nil {
		for _, sub := range []string{"tailscale-node", "tailscale-pnpm"} {
			src := filepath.Join(hostHome, ".cache", sub)
			if st, err := os.Stat(src); err == nil && st.IsDir() {
				_ = tc.Command(ctx, "cp", "-a", src, filepath.Join(guestCache, sub))
			}
		}
	}

	playwrightDir := filepath.Join(guestHome, ".cache", "ms-playwright")
	baseEnv := filterEnv(os.Environ(), "HOME", "XDG_CACHE_HOME", "PLAYWRIGHT_BROWSERS_PATH")
	baseEnv = append(baseEnv,
		"HOME="+guestHome,
		"PLAYWRIGHT_BROWSERS_PATH="+playwrightDir,
	)

	pnpmBin := filepath.Join(cfg.RepoRoot, cfg.PNPMWrapper)
	verCmd := exec.CommandContext(ctx, pnpmBin, "--version")
	verCmd.Env = baseEnv
	_ = tc.RunCmd(ctx, verCmd)

	workDir, err := os.MkdirTemp(staging, "work-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	locks, err := DiscoverPNPMLockfiles(cfg.RepoRoot, cfg.SkipPaths)
	if err != nil {
		return err
	}

	for _, lock := range locks {
		projDir := filepath.Dir(lock)
		rel, err := filepath.Rel(cfg.RepoRoot, projDir)
		if err != nil {
			return err
		}
		dest := filepath.Join(workDir, rel)
		if err := os.MkdirAll(dest, 0755); err != nil {
			return err
		}
		if err := copyDirExcluding(projDir, dest, "node_modules"); err != nil {
			return err
		}

		installCmd := exec.CommandContext(ctx, pnpmBin, "--dir", dest, "install", "--frozen-lockfile", "--ignore-scripts")
		installCmd.Env = baseEnv
		if err := tc.RunCmd(ctx, installCmd); err != nil {
			tc.Logf("pnpmcache: warning: failed to warm %s: %v", rel, err)
			continue
		}

		pwBin := filepath.Join(dest, "node_modules", ".bin", "playwright")
		if _, err := os.Stat(pwBin); err == nil {
			pwCmd := exec.CommandContext(ctx, pnpmBin, "--dir", dest, "exec", "playwright", "install", "chromium")
			pwCmd.Env = baseEnv
			if err := tc.RunCmd(ctx, pwCmd); err != nil {
				tc.Logf("pnpmcache: warning: failed to install playwright chromium for %s: %v", rel, err)
			}
		}
	}

	if cfg.RequirePlaywright {
		ents, err := os.ReadDir(playwrightDir)
		if err != nil || len(ents) == 0 {
			return fmt.Errorf("pnpmcache: no playwright browsers installed into %s", playwrightDir)
		}
	}
	return nil
}

func filterEnv(env []string, dropKeys ...string) []string {
	drop := make(map[string]bool, len(dropKeys))
	for _, k := range dropKeys {
		drop[k] = true
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	return out
}

func copyDirExcluding(src, dst, skipName string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == skipName {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}
