// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin

// Command xnu-agent runs inside hosted Darwin (GOOS=darwin GOARCH=arm64).
// It owns /dev/xnuchan1 and executes commands sent by the Linux host over it,
// one at a time, streaming stdout and stderr back and reporting exit status.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/tailscale/ostopia/guests/xnulinux/agent/proto"
)

const version = "xnu-agent/1"

type conn struct {
	mu sync.Mutex
	f  *os.File
}

func (c *conn) send(t byte, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return proto.Write(c.f, t, p)
}

func (c *conn) sendJSON(t byte, v any) error {
	b, _ := json.Marshal(v)
	return c.send(t, b)
}

func hello() proto.Hello {
	ost, _ := syscall.Sysctl("kern.ostype")
	osr, _ := syscall.Sysctl("kern.osrelease")
	return proto.Hello{Version: version + " " + runtime.Version(), Uname: ost + " " + osr, UID: os.Getuid()}
}

type frameWriter struct {
	c *conn
	t byte
}

func (w frameWriter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += 16 << 10 {
		end := min(off+16<<10, len(p))
		if err := w.c.send(w.t, p[off:end]); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

func main() {
	dev := "/dev/xnuchan1"
	if len(os.Args) > 1 {
		dev = os.Args[1]
	}
	for {
		f, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			log.Printf("open %s: %v", dev, err)
			time.Sleep(time.Second)
			continue
		}
		serve(&conn{f: f})
		f.Close()
	}
}

// serve handles one host session until the byte channel stream closes.
func serve(c *conn) {
	var (
		smu   sync.Mutex // guards cur and stdin
		cur   *exec.Cmd
		stdin io.WriteCloser
	)
	defer func() {
		smu.Lock()
		if cur != nil {
			_ = syscall.Kill(-cur.Process.Pid, syscall.SIGKILL)
		}
		smu.Unlock()
	}()
	for {
		t, p, err := proto.Read(c.f)
		if err != nil {
			return
		}
		switch t {
		case 'Q':
			if c.sendJSON('H', hello()) != nil {
				return
			}
		case 'P':
			mode, path, data, err := proto.ParsePut(p)
			ack := proto.Ack{Path: path}
			if err == nil {
				err = os.MkdirAll(filepath.Dir(path), 0o755)
			}
			if err == nil {
				err = os.WriteFile(path+".part", data, os.FileMode(mode&0o7777))
			}
			if err == nil {
				err = os.Chmod(path+".part", os.FileMode(mode&0o7777))
			}
			if err == nil {
				err = os.Rename(path+".part", path)
			}
			if err != nil {
				ack.Error = err.Error()
			}
			_ = c.sendJSON('A', ack)
		case 'R':
			var req proto.RunReq
			smu.Lock()
			busy := cur != nil
			smu.Unlock()
			if err := json.Unmarshal(p, &req); err != nil || len(req.Argv) == 0 || busy {
				_ = c.sendJSON('X', proto.Exit{Code: -1, Error: fmt.Sprintf("bad run request (busy=%v): %v", busy, err)})
				continue
			}
			cmd := exec.Command(req.Argv[0], req.Argv[1:]...)
			cmd.Env = req.Env
			cmd.Dir = req.Dir
			cmd.Stdout = frameWriter{c, 'O'}
			cmd.Stderr = frameWriter{c, 'E'}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			in, _ := cmd.StdinPipe()
			start := time.Now()
			if err := cmd.Start(); err != nil {
				_ = c.sendJSON('X', proto.Exit{Code: -1, Error: err.Error()})
				continue
			}
			smu.Lock()
			cur, stdin = cmd, in
			smu.Unlock()
			go func(cmd *exec.Cmd, timeout int) {
				var timer *time.Timer
				timedOut := false
				var tmu sync.Mutex
				if timeout > 0 {
					timer = time.AfterFunc(time.Duration(timeout)*time.Second, func() {
						tmu.Lock()
						timedOut = true
						tmu.Unlock()
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					})
				}
				err := cmd.Wait()
				if timer != nil {
					timer.Stop()
				}
				ex := proto.Exit{Millis: time.Since(start).Milliseconds()}
				tmu.Lock()
				ex.TimedOut = timedOut
				tmu.Unlock()
				if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					ex.Signal = int(ws.Signal())
					ex.Code = 128 + ex.Signal
				} else if cmd.ProcessState != nil {
					ex.Code = cmd.ProcessState.ExitCode()
				} else if err != nil {
					ex.Code, ex.Error = -1, err.Error()
				}
				smu.Lock()
				cur, stdin = nil, nil
				smu.Unlock()
				_ = c.sendJSON('X', ex)
			}(cmd, req.Timeout)
		case 'I', 'i', 'K':
			smu.Lock()
			in, cmd := stdin, cur
			smu.Unlock()
			switch {
			case t == 'I' && in != nil:
				_, _ = in.Write(p)
			case t == 'i' && in != nil:
				_ = in.Close()
			case t == 'K' && cmd != nil && len(p) == 1:
				_ = syscall.Kill(-cmd.Process.Pid, syscall.Signal(p[0]))
			}
		}
	}
}
