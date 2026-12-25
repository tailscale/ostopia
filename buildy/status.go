// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// TargetState represents a target's lifecycle state in the build.
type TargetState string

const (
	StatePending     TargetState = "pending"
	StateBlocked     TargetState = "blocked"
	StateRunning     TargetState = "running"
	StateMaterialize TargetState = "materializing"
	StateLocalHit    TargetState = "local-hit"
	StateRemoteHit   TargetState = "remote-hit"
	StateDone        TargetState = "done"
	StateFailed      TargetState = "failed"
)

// TargetSnapshot is a point-in-time view of a target for the web UI and JSON API.
type TargetSnapshot struct {
	Name       string      `json:"name"`
	Desc       string      `json:"desc"`
	Deps       []string    `json:"deps,omitzero"`
	State      TargetState `json:"state"`
	InputHash  string      `json:"input_hash,omitzero"`
	OutputHash string      `json:"output_hash,omitzero"`
	Step       string      `json:"step,omitzero"`
	ElapsedSec float64     `json:"elapsed_sec"`
	CPUPercent float64     `json:"cpu_percent,omitzero"`
	CPUSeconds float64     `json:"cpu_seconds,omitzero"`
	Error      string      `json:"error,omitzero"`
	Tail       []string    `json:"tail,omitzero"`
}

// BuildSnapshot is a point-in-time view of the entire build.
type BuildSnapshot struct {
	Phase      string           `json:"phase"`
	Channel    string           `json:"channel"`
	StartedAt  time.Time        `json:"started_at"`
	ElapsedSec float64          `json:"elapsed_sec"`
	Finished   bool             `json:"finished"`
	Error      string           `json:"error,omitzero"`
	Targets    []TargetSnapshot `json:"targets"`
}

type targetStatus struct {
	name       string
	desc       string
	deps       []string
	state      TargetState
	inputHash  string
	outputHash string
	step       string
	startedAt  time.Time
	finishedAt time.Time
	pid        int
	errMsg     string
	capture    *outputCapture

	lastCPUSample float64
	lastCPUTime   time.Time
	cpuPercent    float64
	cpuSeconds    float64
}

// statusReporter logs plain CI-friendly status lines and serves snapshots to
// the optional HTTP status UI.
type statusReporter struct {
	mu        sync.Mutex
	w         io.Writer
	verbose   bool
	channel   string
	phase     string
	startedAt time.Time
	finished  bool
	buildErr  string
	order     []string
	targets   map[string]*targetStatus
}

func newStatusReporter(w io.Writer, verbose bool, channel string, order []string, all map[string]*Target) *statusReporter {
	s := &statusReporter{
		w:         w,
		verbose:   verbose,
		channel:   channel,
		phase:     "resolving",
		startedAt: time.Now(),
		order:     append([]string(nil), order...),
		targets:   make(map[string]*targetStatus, len(order)),
	}
	for _, name := range order {
		t := all[name]
		s.targets[name] = &targetStatus{
			name:  name,
			desc:  t.Desc,
			deps:  append([]string(nil), t.Deps...),
			state: StatePending,
		}
	}
	return s
}

func (s *statusReporter) SetPhase(phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phase = phase
}

func (s *statusReporter) SetResolved(name, inputHash, outputHash string, state TargetState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.targets[name]
	if ts == nil {
		return
	}
	ts.inputHash = inputHash
	ts.outputHash = outputHash
	ts.state = state
}

func (s *statusReporter) SetBlocked(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts := s.targets[name]; ts != nil && ts.state == StatePending {
		ts.state = StateBlocked
	}
}

func (s *statusReporter) StartBuild(name string, capture *outputCapture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.targets[name]
	if ts == nil {
		return
	}
	ts.state = StateRunning
	ts.startedAt = time.Now()
	ts.capture = capture
	fmt.Fprintf(s.w, "[%s] building...\n", name)
}

func (s *statusReporter) StartMaterialize(name string, capture *outputCapture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.targets[name]
	if ts == nil {
		return
	}
	ts.state = StateMaterialize
	ts.startedAt = time.Now()
	ts.capture = capture
	fmt.Fprintf(s.w, "[%s] materializing from remote cache...\n", name)
}

func (s *statusReporter) SetStep(name, step string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts := s.targets[name]; ts != nil {
		ts.step = step
	}
}

func (s *statusReporter) SetPID(name string, pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts := s.targets[name]; ts != nil {
		ts.pid = pid
		if pid == 0 {
			ts.cpuPercent = 0
		}
	}
}

func (s *statusReporter) FinishTarget(name, outputHash string, state TargetState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.targets[name]
	if ts == nil {
		return
	}
	ts.state = state
	if outputHash != "" {
		ts.outputHash = outputHash
	}
	ts.finishedAt = time.Now()
	ts.pid = 0
	ts.cpuPercent = 0
	var dur time.Duration
	if !ts.startedAt.IsZero() {
		dur = ts.finishedAt.Sub(ts.startedAt).Round(100 * time.Millisecond)
	}
	switch state {
	case StateDone:
		fmt.Fprintf(s.w, "[%s] done (%v)\n", name, dur)
	case StateRemoteHit:
		fmt.Fprintf(s.w, "[%s] cached (remote, %v)\n", name, dur)
	case StateLocalHit:
		if s.verbose {
			fmt.Fprintf(s.w, "[%s] cached (local)\n", name)
		}
	}
}

func (s *statusReporter) FailTarget(name string, err error, capture *outputCapture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.targets[name]
	if ts != nil {
		ts.state = StateFailed
		ts.finishedAt = time.Now()
		ts.pid = 0
		ts.errMsg = err.Error()
	}
	fmt.Fprintf(s.w, "\n[%s] FAILED: %v\n", name, err)
	if capture != nil {
		fmt.Fprintf(s.w, "--- [%s] output ---\n", name)
		capture.Dump(s.w)
		fmt.Fprintf(s.w, "--- end [%s] output ---\n", name)
	}
}

func (s *statusReporter) FinishBuild(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
	if err != nil {
		s.phase = "failed"
		s.buildErr = err.Error()
	} else {
		s.phase = "done"
	}
}

// RunTicker periodically samples CPU metrics and prints periodic status lines
// when multiple targets are running concurrently.
func (s *statusReporter) RunTicker(ctx context.Context, printLines bool) {
	sampleTicker := time.NewTicker(1 * time.Second)
	defer sampleTicker.Stop()
	logTicker := time.NewTicker(15 * time.Second)
	defer logTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sampleTicker.C:
			s.sampleCPU()
		case <-logTicker.C:
			if printLines {
				s.printPeriodicStatus()
			}
		}
	}
}

func (s *statusReporter) sampleCPU() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, ts := range s.targets {
		if ts.pid <= 0 {
			continue
		}
		cpuSec := processTreeCPUSeconds(ts.pid)
		ts.cpuSeconds = cpuSec
		if !ts.lastCPUTime.IsZero() {
			dt := now.Sub(ts.lastCPUTime).Seconds()
			if dt > 0 {
				dc := cpuSec - ts.lastCPUSample
				if dc >= 0 {
					ts.cpuPercent = (dc / dt) * 100.0
				}
			}
		}
		ts.lastCPUSample = cpuSec
		ts.lastCPUTime = now
	}
}

func (s *statusReporter) printPeriodicStatus() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []string
	now := time.Now()
	for _, name := range s.order {
		ts := s.targets[name]
		if ts.state == StateRunning || ts.state == StateMaterialize {
			d := now.Sub(ts.startedAt).Round(time.Second)
			if ts.cpuPercent >= 1 {
				active = append(active, fmt.Sprintf("%s (%v, %.0f%% CPU)", name, d, ts.cpuPercent))
			} else {
				active = append(active, fmt.Sprintf("%s (%v)", name, d))
			}
		}
	}
	sort.Strings(active)
	if len(active) > 0 {
		fmt.Fprintf(s.w, "buildy: active: %s\n", strings.Join(active, ", "))
	}
}

// Snapshot returns a thread-safe BuildSnapshot for the HTTP status UI.
func (s *statusReporter) Snapshot() BuildSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	snap := BuildSnapshot{
		Phase:      s.phase,
		Channel:    s.channel,
		StartedAt:  s.startedAt,
		ElapsedSec: now.Sub(s.startedAt).Seconds(),
		Finished:   s.finished,
		Error:      s.buildErr,
		Targets:    make([]TargetSnapshot, 0, len(s.order)),
	}
	for _, name := range s.order {
		ts := s.targets[name]
		var elapsed float64
		if !ts.startedAt.IsZero() {
			end := ts.finishedAt
			if end.IsZero() {
				end = now
			}
			elapsed = end.Sub(ts.startedAt).Seconds()
		}
		var tail []string
		if ts.capture != nil {
			tail = ts.capture.TailLines(20)
		}
		snap.Targets = append(snap.Targets, TargetSnapshot{
			Name:       ts.name,
			Desc:       ts.desc,
			Deps:       ts.deps,
			State:      ts.state,
			InputHash:  shortHash(ts.inputHash),
			OutputHash: shortHash(ts.outputHash),
			Step:       ts.step,
			ElapsedSec: elapsed,
			CPUPercent: ts.cpuPercent,
			CPUSeconds: ts.cpuSeconds,
			Error:      ts.errMsg,
			Tail:       tail,
		})
	}
	return snap
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
