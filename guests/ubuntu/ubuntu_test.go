// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ubuntu

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/buildy"
)

func TestModularAddComponentPolicy(t *testing.T) {
	// Bare ubuntu.New has no opinionated components until caller attaches them.
	bare := New(Ubuntu2604ARM64())
	if got := bare.Spec().ID(); got != "linux-ubuntu-26.04-arm64" {
		t.Fatalf("Spec.ID() = %q, want linux-ubuntu-26.04-arm64", got)
	}
	if len(bare.Components()) != 0 {
		t.Fatalf("bare New() registered %d components, want 0", len(bare.Components()))
	}

	// Simulate a corp wrapper dynamically wiring its own component policy.
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, "deploy/terraform/app"), 0755)
	os.WriteFile(filepath.Join(repo, "shell.nix"), []byte("{}"), 0644)
	os.MkdirAll(filepath.Join(repo, "tool"), 0755)
	os.WriteFile(filepath.Join(repo, "tool/pnpm"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(repo, "tool/node"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(repo, "tool/terraform"), []byte("#!/bin/sh\n"), 0755)
	os.WriteFile(filepath.Join(repo, "terraform.rev"), []byte("1.0.0\n"), 0644)

	ub := NewDefault(Ubuntu2404AMD64())
	ub.AddComponent(Nix(NixConfig{RepoRoot: repo, InputFiles: []string{"shell.nix"}}))
	ub.AddComponent(Terraform(TerraformConfig{SearchRoot: filepath.Join(repo, "deploy/terraform")}))
	ub.AddComponent(PNPMCache(PNPMCacheConfig{RepoRoot: repo, PNPMWrapper: "tool/pnpm", NodeWrapper: "tool/node"}))
	ub.AddComponent(ToolCache(ToolCacheConfig{
		RepoRoot: repo,
		Tools:    []ToolCacheSpec{{Name: "terraform", RevFile: "terraform.rev", VersionArg: "version", CacheSubdir: "ts-tf"}},
	}))

	cfg, err := (ostopia.Config{
		OutputRoot: filepath.Join(t.TempDir(), "out"),
		CacheRoot:  filepath.Join(t.TempDir(), "cache"),
		RepoRoot:   repo,
		ECRRepo:    "123456789012.dkr.ecr.us-east-1.amazonaws.com/ubuntu",
		S3Bucket:   "test-bucket",
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}

	b := buildy.New()
	if err := ub.Register(b, cfg); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ext4 := b.Lookup("ext4-img")
	if ext4 == nil {
		t.Fatal("missing ext4-img target")
	}
	wantDeps := []string{
		"rootfs-base",
		"component-cigocacher",
		"component-gomodfs",
		"component-gopickgo",
		"component-gosdk",
		"component-ghrunner",
		"component-nix",
		"component-terraform",
		"component-pnpmcache",
		"component-toolcache",
	}
	for _, d := range wantDeps {
		if !slices.Contains(ext4.Deps, d) {
			t.Errorf("ext4-img missing dep %q", d)
		}
		if b.Lookup(d) == nil {
			t.Errorf("target %q not registered", d)
		}
	}

	var buf bytes.Buffer
	if err := b.PrintGraph(&buf, []string{"push"}, true); err != nil {
		t.Fatalf("PrintGraph: %v", err)
	}
}

func TestUbuntuMultiArchKernelConfigs(t *testing.T) {
	for _, opts := range []Options{
		Ubuntu2404AMD64(),
		Ubuntu2404ARM64(),
		Ubuntu2604AMD64(),
		Ubuntu2604ARM64(),
	} {
		t.Run(opts.ImageSpec().ID(), func(t *testing.T) {
			ub := NewDefault(opts)
			cfg, err := (ostopia.Config{
				OutputRoot: filepath.Join(t.TempDir(), "out"),
				CacheRoot:  filepath.Join(t.TempDir(), "cache"),
			}).Normalize()
			if err != nil {
				t.Fatal(err)
			}
			b := buildy.New()
			if err := ub.Register(b, cfg); err != nil {
				t.Fatalf("Register(%s): %v", opts.ImageSpec().ID(), err)
			}
			kt := b.Lookup("kernel")
			if kt == nil {
				t.Fatal("missing kernel target")
			}
			for _, f := range []string{"Dockerfile", "kernel-config", "kernel-config-additions", "kernel-config-additions-arch"} {
				if _, ok := kt.Inputs.DockerContext[f]; !ok {
					t.Errorf("kernel DockerContext missing %q", f)
				}
			}
		})
	}
}

func TestLatestKernelInSums(t *testing.T) {
	sums := []byte("aaa  linux-6.18.tar.xz\nbbb  linux-6.18.10.tar.xz\nccc  linux-6.18.9.tar.xz\n")
	got, err := latestKernelInSums(sums, "6.18")
	if err != nil || got != "6.18.10" {
		t.Fatalf("got (%q, %v), want 6.18.10", got, err)
	}
}

func TestDiscoverWorkflowActionsAndTerraformProviders(t *testing.T) {
	root := t.TempDir()
	wfDir := filepath.Join(root, ".github", "workflows")
	os.MkdirAll(wfDir, 0755)
	os.WriteFile(filepath.Join(wfDir, "ci.yml"), []byte(`
steps:
  - uses: actions/checkout@1111111111111111111111111111111111111111
  - uses: floating/tag@v2
`), 0644)
	actions, err := DiscoverWorkflowActions(root)
	if err != nil || len(actions) != 1 || actions[0].Uses != "actions/checkout" {
		t.Fatalf("DiscoverWorkflowActions = (%+v, %v)", actions, err)
	}

	tfDir := filepath.Join(root, "tf")
	os.MkdirAll(filepath.Join(tfDir, "prod"), 0755)
	os.MkdirAll(filepath.Join(tfDir, "lib/skip"), 0755)
	os.WriteFile(filepath.Join(tfDir, "prod/.terraform.lock.hcl"), []byte(`
provider "registry.terraform.io/hashicorp/aws" {
  version = "5.100.0"
}
`), 0644)
	os.WriteFile(filepath.Join(tfDir, "lib/skip/.terraform.lock.hcl"), []byte(`
provider "registry.terraform.io/hashicorp/aws" {
  version = "99.0.0"
}
`), 0644)
	provs, err := DiscoverTerraformProviders(tfDir, []string{"lib"})
	if err != nil || len(provs) != 1 || provs[0].Version != "5.100.0" {
		t.Fatalf("DiscoverTerraformProviders = (%+v, %v)", provs, err)
	}
}
