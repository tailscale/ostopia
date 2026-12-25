// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	jsonv1 "encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tailscale/ostopia/buildy"
	"golang.org/x/sync/errgroup"
)

// TerraformConfig configures the Terraform provider cache component.
type TerraformConfig struct {
	SearchRoot   string   // directory walked for .terraform.lock.hcl files
	SkipDirNames []string // directory names skipped during walk (default ["lib"])
	HostCacheDir string   // optional host-side cache dir
}

// TerraformProvider is a unique (source, version) pair from .terraform.lock.hcl.
type TerraformProvider struct {
	Source  string
	Version string
}

// String returns the canonical "source/version" form of p.
func (p TerraformProvider) String() string { return p.Source + "/" + p.Version }

// Terraform returns the component that pre-downloads Terraform providers for
// the target architecture into /home/ubuntu/.terraform.d/plugin-cache and
// writes /home/ubuntu/.terraformrc.
func Terraform(cfg TerraformConfig) Component {
	return &terraformComponent{cfg: cfg}
}

type terraformComponent struct {
	cfg   TerraformConfig
	inner Component
}

func (c *terraformComponent) Name() string { return "terraform" }

func (c *terraformComponent) Register(b *buildy.Build, env *Env) (string, error) {
	skip := c.cfg.SkipDirNames
	if len(skip) == 0 {
		skip = []string{"lib"}
	}
	arch := env.Spec.Arch
	if arch == "" {
		arch = "amd64"
	}
	hostCache := c.cfg.HostCacheDir
	if hostCache == "" {
		hostCache = filepath.Join(env.Config.CacheRoot, "terraform-providers-"+arch)
	}

	c.inner = NewDockerHomeComponent(DockerHomeSpec{
		ComponentName: "terraform",
		Desc:          "Pre-download Terraform providers from .terraform.lock.hcl",
		Inputs: buildy.Inputs{
			HashFunc: func(_ context.Context, w io.Writer) error {
				provs, err := DiscoverTerraformProviders(c.cfg.SearchRoot, skip)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "tf=%s arch=%s\n", TerraformProvidersHash(provs), arch)
				return err
			},
		},
		Stage: func(ctx context.Context, env *Env, tc *buildy.TargetContext, staging string) error {
			provs, err := DiscoverTerraformProviders(c.cfg.SearchRoot, skip)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(hostCache, 0755); err != nil {
				return err
			}
			tc.Logf("terraform: syncing %d unique providers (%s) into %s", len(provs), arch, hostCache)

			eg, gctx := errgroup.WithContext(ctx)
			eg.SetLimit(8)
			for _, p := range provs {
				dest := filepath.Join(hostCache, p.Source, p.Version, "linux_"+arch)
				if _, err := os.Stat(dest); err == nil {
					continue
				}
				eg.Go(func() error {
					dlCtx, cancel := context.WithTimeout(gctx, 2*time.Minute)
					defer cancel()
					tc.Logf("terraform: downloading %s", p)
					return downloadTerraformProvider(dlCtx, p, arch, dest)
				})
			}
			if err := eg.Wait(); err != nil {
				return err
			}
			if err := cleanTerraformCache(hostCache, provs); err != nil {
				return err
			}

			homeDir := filepath.Join(staging, "rootfs/home/ubuntu")
			if err := os.MkdirAll(homeDir, 0755); err != nil {
				return err
			}
			tfrc := "plugin_cache_dir = \"/home/ubuntu/.terraform.d/plugin-cache\"\n"
			if err := os.WriteFile(filepath.Join(homeDir, ".terraformrc"), []byte(tfrc), 0644); err != nil {
				return err
			}
			dstCache := filepath.Join(homeDir, ".terraform.d", "plugin-cache")
			if err := os.MkdirAll(filepath.Dir(dstCache), 0755); err != nil {
				return err
			}
			return tc.Command(ctx, "cp", "-a", hostCache, dstCache)
		},
	})
	return c.inner.Register(b, env)
}

func (c *terraformComponent) Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Extract(ctx, env, tc, mnt)
}

func (c *terraformComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Finalize(ctx, env, tc, mnt)
}

// DiscoverTerraformProviders walks root for .terraform.lock.hcl files and
// returns the deduplicated sorted set of providers.
func DiscoverTerraformProviders(root string, skipDirNames []string) ([]TerraformProvider, error) {
	skip := make(map[string]bool, len(skipDirNames))
	for _, s := range skipDirNames {
		skip[s] = true
	}
	seen := make(map[TerraformProvider]bool)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ".terraform.lock.hcl" {
			return nil
		}
		provs, err := parseTerraformLockFile(p)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		for _, pr := range provs {
			seen[pr] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]TerraformProvider, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

func parseTerraformLockFile(path string) ([]TerraformProvider, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var providers []TerraformProvider
	var currentSource string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "provider ") {
			if parts := strings.SplitN(line, `"`, 3); len(parts) >= 2 {
				currentSource = parts[1]
			}
			continue
		}
		if currentSource != "" && strings.HasPrefix(line, "version") {
			if parts := strings.SplitN(line, `"`, 3); len(parts) >= 2 {
				providers = append(providers, TerraformProvider{Source: currentSource, Version: parts[1]})
				currentSource = ""
			}
		}
	}
	return providers, nil
}

// TerraformProvidersHash returns a deterministic hex SHA-256 of providers.
func TerraformProvidersHash(providers []TerraformProvider) string {
	h := sha256.New()
	for _, p := range providers {
		fmt.Fprintf(h, "%s\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cleanTerraformCache(cacheDir string, providers []TerraformProvider) error {
	want := make(map[string]bool, len(providers))
	for _, p := range providers {
		want[filepath.Join(cacheDir, p.Source, p.Version)] = true
	}
	return filepath.WalkDir(cacheDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(cacheDir, p)
		if len(strings.Split(rel, string(filepath.Separator))) != 4 {
			return nil
		}
		if !want[p] {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
			return filepath.SkipDir
		}
		return filepath.SkipDir
	})
}

func downloadTerraformProvider(ctx context.Context, p TerraformProvider, arch, dest string) error {
	parts := strings.SplitN(p.Source, "/", 3)
	if len(parts) != 3 {
		return fmt.Errorf("unexpected provider source %q", p.Source)
	}
	apiURL := fmt.Sprintf("https://%s/v1/providers/%s/%s/%s/download/linux/%s", parts[0], parts[1], parts[2], p.Version, arch)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("registry API %s: %s", apiURL, resp.Status)
	}
	var meta struct {
		DownloadURL string `json:"download_url"`
		SHA256Sum   string `json:"shasum"`
	}
	if err := jsonv1.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return err
	}

	tmp, err := os.CreateTemp("", "tfinit-*.zip")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, meta.DownloadURL, nil)
	if err != nil {
		tmp.Close()
		return err
	}
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		tmp.Close()
		return err
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		tmp.Close()
		return fmt.Errorf("GET %s: %s", meta.DownloadURL, dlResp.Status)
	}
	h := sha256.New()
	_, copyErr := io.Copy(tmp, io.TeeReader(dlResp.Body, h))
	closeErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != meta.SHA256Sum {
		return fmt.Errorf("%s sha256 mismatch: got %s, want %s", p, got, meta.SHA256Sum)
	}
	return extractZipToDir(tmpName, dest)
}

func extractZipToDir(zipPath, dest string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.MkdirAll(dest, 0755); err != nil {
		return err
	}
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		outPath := filepath.Join(dest, filepath.Base(f.Name))
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode())
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		closeErr := out.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}
