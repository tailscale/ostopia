// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	jsonv1 "encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia/buildy"
)

const guestActionArchiveCacheDir = "/home/ubuntu/action-archive-cache"

// GHRunnerConfig configures the GitHub Actions runner component.
type GHRunnerConfig struct {
	// ActionsRepoRoot, if non-empty, is scanned under .github/ for SHA-pinned
	// workflow actions, whose tarballs are baked into the guest image.
	ActionsRepoRoot string

	// Version, if non-empty, pins a specific actions/runner release instead of
	// querying the GitHub API.
	Version string
}

// CachedAction is one SHA-pinned GitHub Action repository baked into the image.
type CachedAction struct {
	Uses string // "owner/repo"
	SHA  string // 40-char lowercase hex commit SHA
}

// String returns the canonical "owner/repo@sha" form of a.
func (a CachedAction) String() string { return a.Uses + "@" + a.SHA }

// GHRunner returns the component that installs the GitHub Actions runner for
// the target architecture, its job-started hook, and (when ActionsRepoRoot is
// set) the baked action archive cache.
func GHRunner(cfg GHRunnerConfig) Component {
	return &ghRunnerComponent{cfg: cfg}
}

type ghRunnerComponent struct {
	cfg   GHRunnerConfig
	inner Component
}

func (c *ghRunnerComponent) Name() string { return "ghrunner" }

func ghRunnerArch(goarch string) string {
	switch goarch {
	case "arm64":
		return "arm64"
	default:
		return "x64"
	}
}

func (c *ghRunnerComponent) Register(b *buildy.Build, env *Env) (string, error) {
	var (
		mu     sync.Mutex
		cached string
	)
	resolveVer := func(ctx context.Context) (string, error) {
		if c.cfg.Version != "" {
			return c.cfg.Version, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if cached != "" {
			return cached, nil
		}
		v, err := cachedOrFetchGHRunnerVersion(ctx, filepath.Join(env.ComponentsDir, "ghrunner.latest"))
		if err != nil {
			return "", err
		}
		cached = v
		return v, nil
	}

	rArch := ghRunnerArch(env.Spec.Arch)
	c.inner = NewDockerHomeComponent(DockerHomeSpec{
		ComponentName: "ghrunner",
		Desc:          "Download GitHub Actions runner and optional action archive cache",
		Inputs: buildy.Inputs{
			HashFunc: func(ctx context.Context, w io.Writer) error {
				ver, err := resolveVer(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "ghrunner=%s arch=%s\n", ver, rArch)
				if c.cfg.ActionsRepoRoot != "" {
					actions, err := DiscoverWorkflowActions(c.cfg.ActionsRepoRoot)
					if err != nil {
						return err
					}
					fmt.Fprintf(w, "actions=%s\n", ActionsHash(actions))
				}
				return nil
			},
		},
		Stage: func(ctx context.Context, env *Env, tc *buildy.TargetContext, staging string) error {
			var actions []CachedAction
			if c.cfg.ActionsRepoRoot != "" {
				var err error
				actions, err = DiscoverWorkflowActions(c.cfg.ActionsRepoRoot)
				if err != nil {
					return err
				}
			}
			ver, err := resolveVer(ctx)
			if err != nil {
				return err
			}
			tc.Logf("ghrunner: downloading actions-runner %s (linux-%s)...", ver, rArch)
			url := fmt.Sprintf("https://github.com/actions/runner/releases/download/v%s/actions-runner-linux-%s-%s.tar.gz", ver, rArch, ver)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return err
			}
			cli := &http.Client{Timeout: 5 * time.Minute}
			resp, err := cli.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("GET %s: %s", url, resp.Status)
			}

			runnerDir := filepath.Join(staging, "rootfs/home/ubuntu/actions-runner")
			if err := os.MkdirAll(runnerDir, 0755); err != nil {
				return err
			}
			tarCmd := exec.CommandContext(ctx, "tar", "xzf", "-", "-C", runnerDir)
			tarCmd.Stdin = resp.Body
			tarCmd.Stdout = tc.Output()
			tarCmd.Stderr = tc.Output()
			if err := tc.RunCmd(ctx, tarCmd); err != nil {
				return err
			}

			hookScript := `#!/usr/bin/env bash
if [ -n "$GH_STATE_TRANSITION_SERVER_ADDR" ]; then
  env -0 | curl --silent -X POST -H "Content-Type: text/plain" --data-binary @- "$GH_STATE_TRANSITION_SERVER_ADDR"
fi
`
			if err := os.WriteFile(filepath.Join(staging, "rootfs/home/ubuntu/on-job-started.sh"), []byte(hookScript), 0755); err != nil {
				return err
			}

			envContent := "ACTIONS_RUNNER_HOOK_JOB_STARTED=/home/ubuntu/on-job-started.sh\n" +
				"ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE=" + guestActionArchiveCacheDir + "\n"
			if err := os.WriteFile(filepath.Join(runnerDir, ".env"), []byte(envContent), 0644); err != nil {
				return err
			}

			if len(actions) > 0 {
				cacheDir := filepath.Join(staging, "rootfs", strings.TrimPrefix(guestActionArchiveCacheDir, "/"))
				tc.Logf("ghrunner: baking %d action tarballs...", len(actions))
				for _, a := range actions {
					dir := filepath.Join(cacheDir, strings.ReplaceAll(a.Uses, "/", "_"))
					if err := os.MkdirAll(dir, 0755); err != nil {
						return err
					}
					dst := filepath.Join(dir, a.SHA+".tar.gz")
					if err := downloadActionTarball(ctx, cli, a, dst); err != nil {
						return err
					}
				}
			}
			return nil
		},
	})
	return c.inner.Register(b, env)
}

func (c *ghRunnerComponent) Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Extract(ctx, env, tc, mnt)
}

func (c *ghRunnerComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Finalize(ctx, env, tc, mnt)
}

func cachedOrFetchGHRunnerVersion(ctx context.Context, latestPath string) (string, error) {
	if info, err := os.Stat(latestPath); err == nil && time.Since(info.ModTime()) < time.Hour {
		if data, err := os.ReadFile(latestPath); err == nil {
			if v := strings.TrimSpace(string(data)); v != "" {
				return v, nil
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/actions/runner/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	cli := &http.Client{Timeout: 30 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub API: %s", resp.Status)
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := jsonv1.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", err
	}
	v := strings.TrimPrefix(rel.TagName, "v")
	if v == "" {
		return "", fmt.Errorf("empty tag_name from GitHub API")
	}
	if err := os.MkdirAll(filepath.Dir(latestPath), 0755); err == nil {
		_ = os.WriteFile(latestPath, []byte(v+"\n"), 0644)
	}
	return v, nil
}

func downloadActionTarball(ctx context.Context, cli *http.Client, a CachedAction, dst string) error {
	url := fmt.Sprintf("https://codeload.github.com/%s/tar.gz/%s", a.Uses, a.SHA)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", a, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: %s", a, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

var usesRE = regexp.MustCompile(`(?m)^[^#\n]*\buses:\s*["']?([^/\s"']+/[^/\s"'@]+)(?:/[^\s"'@]+)?@([0-9a-f]{40})\b`)

// DiscoverWorkflowActions scans root/.github for SHA-pinned "uses:" references
// and returns the deduplicated sorted set of actions.
func DiscoverWorkflowActions(root string) ([]CachedAction, error) {
	seen := make(map[CachedAction]bool)
	dir := filepath.Join(root, ".github")
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch filepath.Ext(p) {
		case ".yml", ".yaml":
		default:
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range usesRE.FindAllStringSubmatch(string(data), -1) {
			seen[CachedAction{Uses: m[1], SHA: m[2]}] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no SHA-pinned actions found under %s", dir)
	}
	out := make([]CachedAction, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

// ActionsHash returns a deterministic hex SHA-256 of actions.
func ActionsHash(actions []CachedAction) string {
	h := sha256.New()
	for _, a := range actions {
		fmt.Fprintf(h, "%s\n", a)
	}
	return hex.EncodeToString(h.Sum(nil))
}
