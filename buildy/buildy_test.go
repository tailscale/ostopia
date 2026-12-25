// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"tailscale.com/util/set"
)

type memCache struct {
	data             map[string][]byte
	hashes           map[string]string
	localFile        string
	materializeCalls atomic.Int32
	storeCalls       atomic.Int32
}

func newMemCache(localFile string) *memCache {
	return &memCache{
		data:      map[string][]byte{},
		hashes:    map[string]string{},
		localFile: localFile,
	}
}

func (m *memCache) ResolveHash(_ context.Context, inputHash, channel string) (string, error) {
	return m.hashes[channel+":"+inputHash], nil
}

func (m *memCache) Materialize(_ context.Context, inputHash, channel string, _ io.Writer) error {
	m.materializeCalls.Add(1)
	b, ok := m.data[channel+":"+inputHash]
	if !ok {
		return os.ErrNotExist
	}
	if err := os.MkdirAll(filepath.Dir(m.localFile), 0755); err != nil {
		return err
	}
	return os.WriteFile(m.localFile, b, 0644)
}

func (m *memCache) Store(_ context.Context, inputHash, outputHash, channel string, _ io.Writer) error {
	m.storeCalls.Add(1)
	b, err := os.ReadFile(m.localFile)
	if err != nil {
		return err
	}
	m.data[channel+":"+inputHash] = b
	m.hashes[channel+":"+inputHash] = outputHash
	return nil
}

func (m *memCache) InjectVars(map[string]string, bool, bool, string) {}
func (m *memCache) Describe() map[string]string                      { return map[string]string{"type": "mem"} }

func TestTwoPhaseZeroDownloadAndLazyMaterialize(t *testing.T) {
	dir := t.TempDir()
	inA := filepath.Join(dir, "a.in")
	outA := filepath.Join(dir, "a.out")
	outB := filepath.Join(dir, "b.out")
	if err := os.WriteFile(inA, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	cacheA := newMemCache(outA)
	cacheB := newMemCache(outB)

	var buildsA, buildsB atomic.Int32
	makeBuild := func(extraB string) *Build {
		b := New()
		b.Target("a", &Target{
			Desc:   "build a",
			Inputs: Inputs{Files: []string{inA}},
			Output: FileOutput(outA),
			Cache:  cacheA,
			Run: func(_ context.Context, _ *TargetContext) error {
				buildsA.Add(1)
				data, err := os.ReadFile(inA)
				if err != nil {
					return err
				}
				return os.WriteFile(outA, append([]byte("A:"), data...), 0644)
			},
		})
		b.Target("b", &Target{
			Desc: "build b",
			Deps: []string{"a"},
			Inputs: Inputs{
				HashFunc: func(_ context.Context, w io.Writer) error {
					_, err := io.WriteString(w, extraB)
					return err
				},
			},
			Output: FileOutput(outB),
			Cache:  cacheB,
			Run: func(_ context.Context, _ *TargetContext) error {
				buildsB.Add(1)
				data, err := os.ReadFile(outA)
				if err != nil {
					return err
				}
				return os.WriteFile(outB, append([]byte("B("+extraB+"):"), data...), 0644)
			},
		})
		return b
	}

	// First run: cold build populates caches A and B.
	var stderr bytes.Buffer
	opts := RunOptions{
		StateDir:  filepath.Join(dir, "state1"),
		UseCache:  true,
		PushCache: "true",
		Jobs:      2,
		Stderr:    &stderr,
	}
	if err := makeBuild("v1").Execute(context.Background(), opts, "b"); err != nil {
		t.Fatalf("cold build: %v\n%s", err, stderr.String())
	}
	if buildsA.Load() != 1 || buildsB.Load() != 1 {
		t.Fatalf("got builds A=%d B=%d, want 1, 1", buildsA.Load(), buildsB.Load())
	}

	// Clean local outputs + fresh state dir: simulate a clean CI machine with warm remote cache.
	os.Remove(outA)
	os.Remove(outB)

	// Dry-run null build on clean machine must do ZERO materializations!
	opts2 := RunOptions{
		StateDir:  filepath.Join(dir, "state2"),
		UseCache:  true,
		PushCache: "false",
		DryRun:    true,
		Jobs:      2,
		Stderr:    &stderr,
	}
	if err := makeBuild("v1").Execute(context.Background(), opts2, "b"); err != nil {
		t.Fatalf("dry-run warm build: %v", err)
	}
	if cacheA.materializeCalls.Load() != 0 || cacheB.materializeCalls.Load() != 0 {
		t.Fatalf("expected 0 materializations on dry-run, got A=%d B=%d",
			cacheA.materializeCalls.Load(), cacheB.materializeCalls.Load())
	}

	// Now change B's input (v2) on a clean machine: A should be lazily materialized
	// from cache (not rebuilt), and B should rebuild using A's materialized output.
	opts3 := RunOptions{
		StateDir:  filepath.Join(dir, "state3"),
		UseCache:  true,
		PushCache: "true",
		Jobs:      2,
		Stderr:    &stderr,
	}
	if err := makeBuild("v2").Execute(context.Background(), opts3, "b"); err != nil {
		t.Fatalf("incremental build: %v\n%s", err, stderr.String())
	}
	if buildsA.Load() != 1 {
		t.Fatalf("A should not have rebuilt, buildsA=%d", buildsA.Load())
	}
	if buildsB.Load() != 2 {
		t.Fatalf("B should have rebuilt once, buildsB=%d", buildsB.Load())
	}
	if cacheA.materializeCalls.Load() != 1 {
		t.Fatalf("A should have been materialized once, got %d", cacheA.materializeCalls.Load())
	}
	gotB, err := os.ReadFile(outB)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotB) != "B(v2):A:hello" {
		t.Fatalf("outB = %q, want %q", gotB, "B(v2):A:hello")
	}
}

func TestCycleDetection(t *testing.T) {
	b := New()
	b.Target("a", &Target{Deps: []string{"b"}})
	b.Target("b", &Target{Deps: []string{"a"}})
	err := b.Execute(context.Background(), RunOptions{StateDir: t.TempDir(), Stderr: io.Discard}, "a")
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}
}

func TestDockerContextAndEmbedHashing(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	fsys := fstest.MapFS{
		"Dockerfile": &fstest.MapFile{Data: []byte("FROM scratch\n")},
		"script.sh":  &fstest.MapFile{Data: []byte("#!/bin/sh\necho hi\n")},
	}

	var runs atomic.Int32
	var seenCtx string
	b := New()
	b.Target("img", &Target{
		Inputs: Inputs{
			Embed: []EmbedInput{{FS: fsys, Paths: []string{"script.sh"}}},
			DockerContext: map[string]ContextSource{
				"Dockerfile": EmbedFileSource(fsys, "Dockerfile"),
				"hello.txt":  BytesSource([]byte("world")),
			},
		},
		Output: FileOutput(out),
		Run: func(_ context.Context, tc *TargetContext) error {
			runs.Add(1)
			seenCtx = tc.DockerContextDir
			b1, err := os.ReadFile(filepath.Join(tc.DockerContextDir, "Dockerfile"))
			if err != nil {
				return err
			}
			b2, err := os.ReadFile(filepath.Join(tc.DockerContextDir, "hello.txt"))
			if err != nil {
				return err
			}
			return os.WriteFile(out, append(b1, b2...), 0644)
		},
	})

	opts := RunOptions{StateDir: filepath.Join(dir, "state"), Jobs: 1, Stderr: io.Discard}
	if err := b.Execute(context.Background(), opts, "img"); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
	// Context temp dir should be cleaned up after Run returns.
	if _, err := os.Stat(seenCtx); !os.IsNotExist(err) {
		t.Fatalf("expected docker context dir %s to be cleaned up", seenCtx)
	}

	// Second run must be a local hit.
	if err := b.Execute(context.Background(), opts, "img"); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 1 {
		t.Fatalf("second run should have hit local cache, runs = %d", runs.Load())
	}

	// Force-target must rebuild.
	opts.ForceTargets = set.Of("img")
	if err := b.Execute(context.Background(), opts, "img"); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 2 {
		t.Fatalf("force-target should have rebuilt, runs = %d", runs.Load())
	}
}

func TestCleanRespectsNoClean(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.iso")
	drop := filepath.Join(dir, "drop.img")
	os.WriteFile(keep, []byte("iso"), 0644)
	os.WriteFile(drop, []byte("img"), 0644)

	b := New()
	b.Target("iso", &Target{Output: FileOutput(keep), NoClean: true})
	b.Target("img", &Target{Output: FileOutput(drop)})

	if err := b.Clean(RunOptions{StateDir: filepath.Join(dir, "state")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("NoClean file should remain: %v", err)
	}
	if _, err := os.Stat(drop); !os.IsNotExist(err) {
		t.Fatalf("drop file should have been removed")
	}
}

func TestWebStatusHandler(t *testing.T) {
	b := New()
	b.Target("t1", &Target{Desc: "first target"})
	s := newStatusReporter(io.Discard, false, "unstable", []string{"t1"}, b.targets)
	s.SetResolved("t1", "abcdef0123456789", "9876543210fedcba", StateLocalHit)

	h := s.StatusHandler()

	// HTML dashboard
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "first target") {
		t.Fatalf("HTML response unexpected: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// JSON endpoint
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON status = %d", rec.Code)
	}
	var snap BuildSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if snap.Channel != "unstable" || len(snap.Targets) != 1 || snap.Targets[0].State != StateLocalHit {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestBuildxCacheUnstableFallback(t *testing.T) {
	c := NewDockerBuildxCache(DockerBuildxCacheConfig{
		ECRRepo:  "123.dkr.ecr.us-east-1.amazonaws.com/ubuntu",
		CacheTag: "kernel-buildcache",
	})
	vars := map[string]string{}
	c.InjectVars(vars, true, true, "unstable")

	from := CacheFromArgs(vars)
	if len(from) != 2 {
		t.Fatalf("CacheFromArgs = %v, want 2 entries (unstable + stable fallback)", from)
	}
	if !strings.Contains(from[0], ":unstable-kernel-buildcache") || !strings.Contains(from[1], ":kernel-buildcache") {
		t.Fatalf("unexpected CacheFromArgs: %v", from)
	}
	if !strings.Contains(vars["CACHE_TO"], ":unstable-kernel-buildcache") {
		t.Fatalf("CACHE_TO must write only to unstable tag, got %q", vars["CACHE_TO"])
	}
}

func TestColdThenWarmFullChainCacheHit(t *testing.T) {
	dir := t.TempDir()
	inA := filepath.Join(dir, "a.in")
	outA := filepath.Join(dir, "a.out")
	outB := filepath.Join(dir, "b.out")
	outC := filepath.Join(dir, "c.out")
	os.WriteFile(inA, []byte("seed"), 0644)

	var runsA, runsB, runsC atomic.Int32
	newDAG := func() *Build {
		b := New()
		b.Target("a", &Target{
			Inputs: Inputs{Files: []string{inA}},
			Output: FileOutput(outA),
			Run: func(context.Context, *TargetContext) error {
				runsA.Add(1)
				return os.WriteFile(outA, []byte("A-output"), 0644)
			},
		})
		b.Target("b", &Target{
			Deps:   []string{"a"},
			Output: FileOutput(outB),
			Run: func(context.Context, *TargetContext) error {
				runsB.Add(1)
				return os.WriteFile(outB, []byte("B-output"), 0644)
			},
		})
		b.Target("c", &Target{
			Deps:   []string{"b"},
			Output: FileOutput(outC),
			Run: func(context.Context, *TargetContext) error {
				runsC.Add(1)
				return os.WriteFile(outC, []byte("C-output"), 0644)
			},
		})
		return b
	}

	opts := RunOptions{StateDir: filepath.Join(dir, "state"), Jobs: 2, Stderr: io.Discard}
	if err := newDAG().Execute(context.Background(), opts, "c"); err != nil {
		t.Fatalf("cold build: %v", err)
	}
	if runsA.Load() != 1 || runsB.Load() != 1 || runsC.Load() != 1 {
		t.Fatalf("cold builds = (%d,%d,%d), want (1,1,1)", runsA.Load(), runsB.Load(), runsC.Load())
	}

	// Second run on the same state must hit local cache for ALL three targets.
	if err := newDAG().Execute(context.Background(), opts, "c"); err != nil {
		t.Fatalf("warm build: %v", err)
	}
	if runsA.Load() != 1 || runsB.Load() != 1 || runsC.Load() != 1 {
		t.Fatalf("warm builds = (%d,%d,%d), want (1,1,1) (all local hits)", runsA.Load(), runsB.Load(), runsC.Load())
	}
}
