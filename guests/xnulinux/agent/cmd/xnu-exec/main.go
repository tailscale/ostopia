// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Command xnu-exec runs on the Linux guest side and executes one command in
// the hosted Darwin environment via xnu-agent over /dev/xnu-chan1.
//
// Exit status mirrors the hosted command's status (128+N for signal N, 124 on
// timeout, and 125 for transport or spawn errors).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tailscale/ostopia/guests/xnulinux/agent/proto"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

func die(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "xnu-exec: "+f+"\n", a...)
	os.Exit(125)
}

func main() {
	dev := flag.String("dev", "/dev/xnu-chan1", "host end of the channel")
	dir := flag.String("dir", "/", "working directory in the hosted system")
	timeout := flag.Int("timeout", 0, "kill after S seconds (0: none)")
	waitHello := flag.Int("wait-hello", 30, "seconds to wait for the agent")
	verbose := flag.Bool("v", false, "log transfer timings to stderr")
	var puts, envs multi
	flag.Var(&puts, "put", "local=remote: copy a file or directory tree (recursively) before running")
	flag.Var(&envs, "env", "K=V for the command (default: a minimal PATH/HOME/TMPDIR)")
	flag.Parse()
	argv := flag.Args()

	// The agent answers once it opens /dev/xnuchan1 and reopens between
	// sessions, so retry pings on EPIPE or ENOENT until waitHello expires.
	deadline := time.Now().Add(time.Duration(*waitHello) * time.Second)
	var f *os.File
	for {
		var err error
		f, err = os.OpenFile(*dev, os.O_RDWR, 0)
		if err != nil {
			if (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT)) && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			die("open %s: %v", *dev, err)
		}
		err = proto.Write(f, 'Q', nil)
		if err == nil {
			break
		}
		f.Close()
		if !errors.Is(err, syscall.EPIPE) || time.Now().After(deadline) {
			die("no agent on %s: %v", *dev, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	type frame struct {
		t   byte
		p   []byte
		err error
	}
	frames := make(chan frame, 64)
	go func() {
		for {
			t, p, err := proto.Read(f)
			frames <- frame{t, p, err}
			if err != nil {
				return
			}
		}
	}()
	next := func(d time.Duration) frame {
		select {
		case fr := <-frames:
			if fr.err != nil {
				die("read channel: %v", fr.err)
			}
			return fr
		case <-time.After(d):
			die("timed out after %v waiting for the agent", d)
		}
		panic("unreachable")
	}

	for {
		fr := next(time.Until(deadline))
		if fr.t == 'H' {
			if *verbose {
				fmt.Fprintf(os.Stderr, "xnu-exec: agent %s\n", fr.p)
			}
			break
		}
	}
	drain := func() {
		for {
			select {
			case fr := <-frames:
				if fr.err != nil {
					die("read channel: %v", fr.err)
				}
				if fr.t != 'H' {
					die("unexpected frame %q before command", fr.t)
				}
			case <-time.After(50 * time.Millisecond):
				return
			}
		}
	}
	drain()

	if len(argv) == 0 && len(puts) == 0 {
		return
	}

	putFile := func(local, remote string, mode fs.FileMode) {
		data, err := os.ReadFile(local)
		if err != nil {
			die("read %s: %v", local, err)
		}
		t0 := time.Now()
		if err := proto.Write(f, 'P', proto.PutPayload(uint32(mode.Perm()), remote, data)); err != nil {
			die("write channel: %v", err)
		}
		fr := next(5 * time.Minute)
		if fr.t != 'A' {
			die("expected put ack, got %q", fr.t)
		}
		var ack proto.Ack
		_ = json.Unmarshal(fr.p, &ack)
		if ack.Error != "" {
			die("put %s: %s", remote, ack.Error)
		}
		if *verbose {
			d := time.Since(t0)
			fmt.Fprintf(os.Stderr, "xnu-exec: put %s (%d bytes) in %v (%.1f MB/s)\n", remote, len(data), d.Round(time.Millisecond), float64(len(data))/d.Seconds()/1e6)
		}
	}
	for _, p := range puts {
		local, remote, ok := strings.Cut(p, "=")
		if !ok {
			die("-put wants local=remote, got %q", p)
		}
		st, err := os.Stat(local)
		if err != nil {
			die("%v", err)
		}
		if !st.IsDir() {
			putFile(local, remote, st.Mode())
			continue
		}
		err = filepath.WalkDir(local, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return err
			}
			rel, _ := filepath.Rel(local, path)
			info, _ := d.Info()
			putFile(path, filepath.Join(remote, rel), info.Mode())
			return nil
		})
		if err != nil {
			die("walk %s: %v", local, err)
		}
	}
	if len(argv) == 0 {
		return
	}

	env := []string(envs)
	if len(env) == 0 {
		env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=/var/root", "TMPDIR=/tmp"}
	}
	req, _ := json.Marshal(proto.RunReq{Argv: argv, Env: env, Dir: *dir, Timeout: *timeout})
	if err := proto.Write(f, 'R', req); err != nil {
		die("write channel: %v", err)
	}
	_ = proto.Write(f, 'i', nil)
	for {
		fr := next(24 * time.Hour)
		switch fr.t {
		case 'O':
			_, _ = os.Stdout.Write(fr.p)
		case 'E':
			_, _ = os.Stderr.Write(fr.p)
		case 'X':
			var ex proto.Exit
			_ = json.Unmarshal(fr.p, &ex)
			if *verbose {
				fmt.Fprintf(os.Stderr, "xnu-exec: exit %+v\n", ex)
			}
			switch {
			case ex.Error != "":
				fmt.Fprintf(os.Stderr, "xnu-exec: %s\n", ex.Error)
				os.Exit(125)
			case ex.TimedOut:
				os.Exit(124)
			default:
				os.Exit(ex.Code)
			}
		}
	}
}
