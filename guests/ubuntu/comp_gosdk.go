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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/ostopia/buildy"
)

type goRelease struct {
	Version  string
	Filename string
	SHA256   string
}

func (r goRelease) String() string {
	return r.Version + " " + r.Filename + " " + r.SHA256
}

func parseGoRelease(s string) (goRelease, error) {
	f := strings.Fields(s)
	if len(f) != 3 {
		return goRelease{}, fmt.Errorf("malformed gosdk release %q", s)
	}
	return goRelease{Version: f[0], Filename: f[1], SHA256: f[2]}, nil
}

// GoSDK returns the component that downloads the latest stable Go release for
// the target architecture from go.dev into /home/ubuntu/sdk/go1.N.M.
func GoSDK() Component {
	return &goSDKComponent{}
}

type goSDKComponent struct {
	mu     sync.Mutex
	cached *goRelease
	inner  Component
}

func (c *goSDKComponent) Name() string { return "gosdk" }

func (c *goSDKComponent) resolve(ctx context.Context, env *Env) (goRelease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil {
		return *c.cached, nil
	}
	arch := env.Spec.Arch
	if arch == "" {
		arch = "amd64"
	}
	rel, err := cachedOrFetchGoSDK(ctx, filepath.Join(env.ComponentsDir, "gosdk-"+arch+".latest"), arch)
	if err != nil {
		return goRelease{}, err
	}
	c.cached = &rel
	return rel, nil
}

func (c *goSDKComponent) Register(b *buildy.Build, env *Env) (string, error) {
	c.inner = NewDockerHomeComponent(DockerHomeSpec{
		ComponentName: "gosdk",
		Desc:          "Download latest stable Go SDK into /home/ubuntu/sdk",
		Inputs: buildy.Inputs{
			HashFunc: func(ctx context.Context, w io.Writer) error {
				rel, err := c.resolve(ctx, env)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(w, "gosdk=%s arch=%s\n", rel.Version, env.Spec.Arch)
				return err
			},
		},
		Stage: func(ctx context.Context, env *Env, tc *buildy.TargetContext, staging string) error {
			rel, err := c.resolve(ctx, env)
			if err != nil {
				return err
			}
			sdkDir := filepath.Join(staging, "rootfs/home/ubuntu/sdk", rel.Version)
			if err := os.MkdirAll(sdkDir, 0755); err != nil {
				return err
			}
			tmp, err := os.CreateTemp(staging, rel.Filename+".*")
			if err != nil {
				return err
			}
			tmpName := tmp.Name()
			defer os.Remove(tmpName)

			tc.Logf("gosdk: downloading %s...", rel.Filename)
			url := "https://go.dev/dl/" + rel.Filename
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				tmp.Close()
				return err
			}
			cli := &http.Client{Timeout: 5 * time.Minute}
			resp, err := cli.Do(req)
			if err != nil {
				tmp.Close()
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				tmp.Close()
				return fmt.Errorf("GET %s: %s", url, resp.Status)
			}
			h := sha256.New()
			_, copyErr := io.Copy(io.MultiWriter(tmp, h), resp.Body)
			closeErr := tmp.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != rel.SHA256 {
				return fmt.Errorf("%s sha256 mismatch: got %s, want %s", rel.Filename, got, rel.SHA256)
			}
			if err := tc.Command(ctx, "tar", "xzf", tmpName, "--strip-components=1", "-C", sdkDir); err != nil {
				return err
			}
			ver, err := os.ReadFile(filepath.Join(sdkDir, "VERSION"))
			if err != nil {
				return err
			}
			if first, _, _ := strings.Cut(string(ver), "\n"); strings.TrimSpace(first) != rel.Version {
				return fmt.Errorf("extracted VERSION is %q, want %q", strings.TrimSpace(first), rel.Version)
			}
			return nil
		},
	})
	return c.inner.Register(b, env)
}

func (c *goSDKComponent) Extract(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Extract(ctx, env, tc, mnt)
}

func (c *goSDKComponent) Finalize(ctx context.Context, env *Env, tc *buildy.TargetContext, mnt string) error {
	return c.inner.Finalize(ctx, env, tc, mnt)
}

func cachedOrFetchGoSDK(ctx context.Context, latestPath, arch string) (goRelease, error) {
	if info, err := os.Stat(latestPath); err == nil && time.Since(info.ModTime()) < time.Hour {
		if data, err := os.ReadFile(latestPath); err == nil {
			if rel, err := parseGoRelease(string(data)); err == nil {
				return rel, nil
			}
		}
	}
	rel, err := fetchLatestGoSDK(ctx, arch)
	if err != nil {
		return goRelease{}, err
	}
	if err := os.MkdirAll(filepath.Dir(latestPath), 0755); err == nil {
		_ = os.WriteFile(latestPath, []byte(rel.String()+"\n"), 0644)
	}
	return rel, nil
}

func fetchLatestGoSDK(ctx context.Context, arch string) (goRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://go.dev/dl/?mode=json", nil)
	if err != nil {
		return goRelease{}, err
	}
	cli := &http.Client{Timeout: 30 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return goRelease{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return goRelease{}, fmt.Errorf("go.dev/dl: %s", resp.Status)
	}
	var rels []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
		Files   []struct {
			Filename string `json:"filename"`
			OS       string `json:"os"`
			Arch     string `json:"arch"`
			Kind     string `json:"kind"`
			SHA256   string `json:"sha256"`
		} `json:"files"`
	}
	if err := jsonv1.NewDecoder(resp.Body).Decode(&rels); err != nil {
		return goRelease{}, err
	}
	for _, r := range rels {
		if !r.Stable {
			continue
		}
		for _, f := range r.Files {
			if f.OS == "linux" && f.Arch == arch && f.Kind == "archive" && f.SHA256 != "" {
				return goRelease{Version: r.Version, Filename: f.Filename, SHA256: f.SHA256}, nil
			}
		}
	}
	return goRelease{}, fmt.Errorf("go.dev/dl: no stable linux-%s release found", arch)
}
