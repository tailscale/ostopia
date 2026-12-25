// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"tailscale.com/util/set"
)

type targetResult struct {
	inputHash    string
	outputHash   string
	resolved     bool // output hash known (from local or remote cache)
	localHit     bool // artifact already present locally
	materialized bool // remote artifact has been downloaded locally
	built        bool // Run executed
	err          error
}

// resolveOrder returns the transitive closure of requestedTargets in
// topological order (dependencies before dependents), detecting cycles and
// unknown targets.
func (b *Build) resolveOrder(requested []string) (set.Set[string], []string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(requested) == 0 {
		requested = append([]string(nil), b.order...)
	}

	needed := make(set.Set[string])
	visiting := make(set.Set[string])
	var order []string

	var visit func(name string) error
	visit = func(name string) error {
		if needed.Contains(name) {
			return nil
		}
		if visiting.Contains(name) {
			return fmt.Errorf("buildy: dependency cycle involving %q", name)
		}
		t, ok := b.targets[name]
		if !ok {
			return fmt.Errorf("buildy: unknown target %q", name)
		}
		visiting.Add(name)
		for _, dep := range t.Deps {
			if err := visit(dep); err != nil {
				return err
			}
		}
		visiting.Delete(name)
		needed.Add(name)
		order = append(order, name)
		return nil
	}

	for _, name := range requested {
		if err := visit(name); err != nil {
			return nil, nil, err
		}
	}
	return needed, order, nil
}

// GraphNode describes one target in JSON graph output.
type GraphNode struct {
	Name   string            `json:"name"`
	Desc   string            `json:"desc,omitzero"`
	Deps   []string          `json:"deps,omitzero"`
	Output string            `json:"output,omitzero"`
	Cache  map[string]string `json:"cache,omitzero"`
}

// PrintGraph writes the dependency graph for requestedTargets to w, either as
// a human-readable tree or as JSON.
func (b *Build) PrintGraph(w io.Writer, requested []string, asJSON bool) error {
	_, order, err := b.resolveOrder(requested)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if asJSON {
		nodes := make([]GraphNode, 0, len(order))
		for _, name := range order {
			t := b.targets[name]
			out := t.Output.File
			if out == "" {
				out = t.Output.DockerImage
			}
			var cacheDesc map[string]string
			if t.Cache != nil {
				cacheDesc = t.Cache.Describe()
			}
			nodes = append(nodes, GraphNode{
				Name:   name,
				Desc:   t.Desc,
				Deps:   t.Deps,
				Output: out,
				Cache:  cacheDesc,
			})
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(nodes)
	}

	for _, name := range order {
		t := b.targets[name]
		if len(t.Deps) == 0 {
			fmt.Fprintf(w, "%s\n", name)
		} else {
			fmt.Fprintf(w, "%s -> %s\n", name, strings.Join(t.Deps, ", "))
		}
	}
	return nil
}

// Execute resolves hashes for requestedTargets and builds whatever is stale.
func (b *Build) Execute(ctx context.Context, opts RunOptions, requestedTargets ...string) error {
	opts, err := opts.normalize()
	if err != nil {
		return err
	}
	pushCache, err := resolvePushCache(opts.PushCache, opts.Channel)
	if err != nil {
		return err
	}

	needed, order, err := b.resolveOrder(requestedTargets)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(opts.StateDir, 0755); err != nil {
		return fmt.Errorf("creating state dir %s: %w", opts.StateDir, err)
	}

	b.mu.Lock()
	targets := make(map[string]*Target, len(needed))
	for name := range needed {
		targets[name] = b.targets[name]
	}
	b.mu.Unlock()

	status := newStatusReporter(opts.Stderr, opts.Verbose, opts.Channel, order, targets)
	if opts.WebAddr != "" {
		addr, stop, err := startWebServer(opts.WebAddr, status)
		if err != nil {
			return fmt.Errorf("starting status web server on %s: %w", opts.WebAddr, err)
		}
		defer stop()
		fmt.Fprintf(opts.Stderr, "buildy: status UI at http://%s/\n", addr)
	}

	results := make(map[string]*targetResult, len(order))
	for _, name := range order {
		results[name] = &targetResult{}
	}

	// Phase 1: Parallel metadata-only hash resolution.
	// Each target waits only for its own deps' Phase 1 resolution, so
	// independent targets resolve local hashes and remote S3 HEAD lookups
	// concurrently.
	fmt.Fprintf(opts.Stderr, "buildy: resolving hashes for %d targets...\n", len(order))
	p1Done := make(map[string]chan struct{}, len(order))
	for _, name := range order {
		p1Done[name] = make(chan struct{})
	}
	var p1Mu sync.Mutex
	var p1WG sync.WaitGroup
	for _, name := range order {
		p1WG.Add(1)
		go func(name string) {
			defer p1WG.Done()
			defer close(p1Done[name])
			t := targets[name]

			depHashes := make(map[string]string, len(t.Deps))
			for _, dep := range t.Deps {
				<-p1Done[dep]
				p1Mu.Lock()
				depRes := results[dep]
				p1Mu.Unlock()
				if depRes.err != nil {
					p1Mu.Lock()
					results[name].err = fmt.Errorf("dep %s: %w", dep, depRes.err)
					p1Mu.Unlock()
					return
				}
				if depRes.outputHash != "" {
					depHashes[dep] = depRes.outputHash
				} else if depRes.inputHash != "" {
					depHashes[dep] = depRes.inputHash
				}
			}

			inputHash, err := computeInputHash(ctx, t, depHashes)
			if err != nil {
				p1Mu.Lock()
				results[name].err = err
				p1Mu.Unlock()
				return
			}

			r := results[name]
			r.inputHash = inputHash

			forceThis := opts.Force || opts.ForceTargets.Contains(name) || t.AlwaysRun
			hashFile := filepath.Join(opts.StateDir, name+".inputhash")
			outHashFile := filepath.Join(opts.StateDir, name+".outputhash")

			if !forceThis && readHashFile(hashFile) == inputHash && checkLocalArtifact(ctx, t) {
				outHash := readHashFile(outHashFile)
				if outHash == "" {
					outHash, _ = computeOutputHash(ctx, t)
					if outHash != "" {
						_ = writeHashFile(outHashFile, outHash)
					}
				}
				if outHash == "" {
					outHash = inputHash
				}
				p1Mu.Lock()
				r.outputHash = outHash
				r.resolved = true
				r.localHit = true
				r.materialized = true
				p1Mu.Unlock()
				status.SetResolved(name, inputHash, outHash, StateLocalHit)
				return
			}

			cache := t.Cache
			if cache == nil {
				cache = NoCache()
			}
			if opts.UseCache && !forceThis {
				outHash, err := cache.ResolveHash(ctx, inputHash, opts.Channel)
				if err == nil && outHash != "" {
					p1Mu.Lock()
					r.outputHash = outHash
					r.resolved = true
					p1Mu.Unlock()
					status.SetResolved(name, inputHash, outHash, StateRemoteHit)
					return
				}
			}
		}(name)
	}
	p1WG.Wait()

	for _, name := range order {
		r := results[name]
		switch {
		case r.err != nil:
			fmt.Fprintf(opts.Stderr, "  %-28s error (%v)\n", name, r.err)
		case r.localHit:
			fmt.Fprintf(opts.Stderr, "  %-28s local hit  (%s)\n", name, shortHash(r.inputHash))
		case r.resolved:
			fmt.Fprintf(opts.Stderr, "  %-28s remote hit (%s)\n", name, shortHash(r.inputHash))
		default:
			fmt.Fprintf(opts.Stderr, "  %-28s needs build (%s)\n", name, shortHash(r.inputHash))
		}
	}

	for _, name := range order {
		if results[name].err != nil {
			status.FinishBuild(results[name].err)
			return results[name].err
		}
	}

	if opts.DryRun {
		status.FinishBuild(nil)
		return nil
	}

	// Phase 2: Execute stale targets in parallel, lazily materializing remote
	// cache hits only when a building target (or an explicitly requested target
	// with OnHit or an output artifact) needs them locally.
	status.SetPhase("building")
	tickCtx, tickCancel := context.WithCancel(ctx)
	defer tickCancel()
	go status.RunTicker(tickCtx, opts.Jobs > 1)

	sem := make(chan struct{}, opts.Jobs)
	p2Done := make(map[string]chan struct{}, len(order))
	for _, name := range order {
		p2Done[name] = make(chan struct{})
	}
	requestedSet := set.Of(requestedTargets...)

	var mu sync.Mutex
	var firstErr error
	matMu := make(map[string]*sync.Mutex, len(order))
	for _, name := range order {
		matMu[name] = &sync.Mutex{}
	}

	materializeDep := func(depName string) error {
		matMu[depName].Lock()
		defer matMu[depName].Unlock()

		mu.Lock()
		dr := results[depName]
		already := dr.materialized || !dr.resolved || dr.localHit
		inputHash := dr.inputHash
		mu.Unlock()
		if already {
			return nil
		}

		dt := targets[depName]
		cache := dt.Cache
		if cache == nil {
			return nil
		}

		var capture *outputCapture
		var out io.Writer = opts.Stderr
		if opts.Jobs > 1 {
			capture = newOutputCapture()
			defer capture.Close()
			out = capture
		}

		status.StartMaterialize(depName, capture)
		if err := cache.Materialize(ctx, inputHash, opts.Channel, out); err != nil {
			status.FailTarget(depName, err, capture)
			return fmt.Errorf("materializing %s: %w", depName, err)
		}
		if dt.OnHit != nil {
			tc := &TargetContext{
				Name:      depName,
				InputHash: inputHash,
				Channel:   opts.Channel,
				StateDir:  opts.StateDir,
				UseCache:  opts.UseCache,
				PushCache: pushCache,
				CacheVars: map[string]string{},
				out:       out,
				status:    status,
			}
			if err := dt.OnHit(ctx, tc); err != nil {
				status.FailTarget(depName, err, capture)
				return fmt.Errorf("target %s OnHit: %w", depName, err)
			}
		}
		_ = writeHashFile(filepath.Join(opts.StateDir, depName+".inputhash"), inputHash)
		if dr.outputHash != "" {
			_ = writeHashFile(filepath.Join(opts.StateDir, depName+".outputhash"), dr.outputHash)
		}
		mu.Lock()
		dr.materialized = true
		mu.Unlock()
		status.FinishTarget(depName, dr.outputHash, StateRemoteHit)
		return nil
	}

	var p2WG sync.WaitGroup
	for _, name := range order {
		p2WG.Add(1)
		go func(name string) {
			defer p2WG.Done()
			defer close(p2Done[name])

			t := targets[name]
			if len(t.Deps) > 0 {
				status.SetBlocked(name)
			}
			var anyDepBuilt bool
			for _, dep := range t.Deps {
				<-p2Done[dep]
				mu.Lock()
				depErr := results[dep].err
				if results[dep].built {
					anyDepBuilt = true
				}
				mu.Unlock()
				if depErr != nil {
					mu.Lock()
					results[name].err = fmt.Errorf("dep %s failed: %w", dep, depErr)
					if firstErr == nil {
						firstErr = results[name].err
					}
					mu.Unlock()
					return
				}
			}

			r := results[name]

			// If any dependency was built in Phase 2, its outputHash was not
			// known during Phase 1. Recompute this target's inputHash using
			// the real dependency outputHashes so persisted .inputhash files
			// and remote cache keys match subsequent warm runs, and allow
			// early-cutoff cache hits when rebuilt deps produced identical outputs.
			if anyDepBuilt {
				depHashes := make(map[string]string, len(t.Deps))
				mu.Lock()
				for _, dep := range t.Deps {
					dr := results[dep]
					if dr.outputHash != "" {
						depHashes[dep] = dr.outputHash
					} else if dr.inputHash != "" {
						depHashes[dep] = dr.inputHash
					}
				}
				mu.Unlock()
				newHash, err := computeInputHash(ctx, t, depHashes)
				if err != nil {
					mu.Lock()
					r.err = err
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				mu.Lock()
				r.inputHash = newHash
				mu.Unlock()

				forceThis := opts.Force || opts.ForceTargets.Contains(name) || t.AlwaysRun
				if !forceThis && !r.resolved {
					hashFile := filepath.Join(opts.StateDir, name+".inputhash")
					outHashFile := filepath.Join(opts.StateDir, name+".outputhash")
					if readHashFile(hashFile) == newHash && checkLocalArtifact(ctx, t) {
						outHash := readHashFile(outHashFile)
						if outHash == "" {
							outHash, _ = computeOutputHash(ctx, t)
							if outHash != "" {
								_ = writeHashFile(outHashFile, outHash)
							}
						}
						if outHash == "" {
							outHash = newHash
						}
						mu.Lock()
						r.outputHash = outHash
						r.resolved = true
						r.localHit = true
						r.materialized = true
						mu.Unlock()
					} else if opts.UseCache && t.Cache != nil {
						if outHash, err := t.Cache.ResolveHash(ctx, newHash, opts.Channel); err == nil && outHash != "" {
							mu.Lock()
							r.outputHash = outHash
							r.resolved = true
							mu.Unlock()
						}
					}
				}
			}
			if r.resolved {
				if r.localHit {
					status.FinishTarget(name, r.outputHash, StateLocalHit)
					return
				}
				// Remote cache hit: materialize immediately only if this target
				// was explicitly requested by the user AND has an OnHit hook or
				// is a leaf requested output. Intermediate remote hits stay
				// un-downloaded unless a downstream building target needs them.
				if requestedSet.Contains(name) || (t.OnHit != nil && slices.Contains(requestedTargets, name)) {
					sem <- struct{}{}
					err := materializeDep(name)
					<-sem
					if err != nil {
						mu.Lock()
						r.err = err
						if firstErr == nil {
							firstErr = err
						}
						mu.Unlock()
					}
				}
				return
			}

			// Target needs building: materialize any remote-cached deps first.
			for _, dep := range t.Deps {
				if err := materializeDep(dep); err != nil {
					mu.Lock()
					r.err = err
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}

			sem <- struct{}{}
			defer func() { <-sem }()

			err := executeTargetBuild(ctx, name, t, r, opts, pushCache, status)
			if err != nil {
				mu.Lock()
				r.err = err
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(name)
	}

	p2WG.Wait()
	tickCancel()
	status.FinishBuild(firstErr)
	return firstErr
}

func executeTargetBuild(
	ctx context.Context,
	name string,
	t *Target,
	r *targetResult,
	opts RunOptions,
	pushCache bool,
	status *statusReporter,
) error {
	cache := t.Cache
	if cache == nil {
		cache = NoCache()
	}

	cacheVars := make(map[string]string)
	cache.InjectVars(cacheVars, opts.UseCache, pushCache, opts.Channel)

	var capture *outputCapture
	var out io.Writer = opts.Stderr
	if opts.Jobs > 1 {
		capture = newOutputCapture()
		defer capture.Close()
		out = capture
	}

	status.StartBuild(name, capture)

	var dockerCtxDir string
	if len(t.Inputs.DockerContext) > 0 {
		dir, err := materializeDockerContext(t.Inputs.DockerContext)
		if err != nil {
			status.FailTarget(name, err, capture)
			return fmt.Errorf("target %s: docker context: %w", name, err)
		}
		defer os.RemoveAll(dir)
		dockerCtxDir = dir
	}

	tc := &TargetContext{
		Name:             name,
		InputHash:        r.inputHash,
		Channel:          opts.Channel,
		StateDir:         opts.StateDir,
		DockerContextDir: dockerCtxDir,
		UseCache:         opts.UseCache,
		PushCache:        pushCache,
		CacheVars:        cacheVars,
		out:              out,
		status:           status,
	}

	if t.Run != nil {
		if err := t.Run(ctx, tc); err != nil {
			status.FailTarget(name, err, capture)
			return fmt.Errorf("target %s: %w", name, err)
		}
	}
	if t.OnBuilt != nil {
		if err := t.OnBuilt(ctx, tc); err != nil {
			status.FailTarget(name, err, capture)
			return fmt.Errorf("target %s OnBuilt: %w", name, err)
		}
	}

	outHash, err := computeOutputHash(ctx, t)
	if err != nil {
		status.FailTarget(name, err, capture)
		return fmt.Errorf("target %s: output hash: %w", name, err)
	}
	if outHash == "" {
		outHash = r.inputHash
	}
	r.outputHash = outHash
	r.built = true
	r.materialized = true

	if !t.AlwaysRun {
		_ = writeHashFile(filepath.Join(opts.StateDir, name+".inputhash"), r.inputHash)
		_ = writeHashFile(filepath.Join(opts.StateDir, name+".outputhash"), outHash)
	}

	if pushCache && t.Cache != nil {
		if err := cache.Store(ctx, r.inputHash, outHash, opts.Channel, out); err != nil {
			status.FailTarget(name, err, capture)
			return fmt.Errorf("target %s: cache store: %w", name, err)
		}
	}

	status.FinishTarget(name, outHash, StateDone)
	return nil
}

func checkLocalArtifact(ctx context.Context, t *Target) bool {
	switch {
	case t.Output.File != "":
		_, err := os.Stat(t.Output.File)
		return err == nil
	case t.Output.DockerImage != "":
		return dockerImageExists(ctx, t.Output.DockerImage)
	default:
		return true
	}
}
