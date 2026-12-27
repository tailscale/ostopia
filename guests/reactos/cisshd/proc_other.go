// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !windows

package main

import (
	"io"
	"os/exec"
)

type childProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func startChild(command string) (*childProc, error) {
	var cmd *exec.Cmd
	if command != "" {
		cmd = exec.Command("/bin/sh", "-c", command)
	} else {
		cmd = exec.Command("/bin/sh")
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	errp, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &childProc{cmd: cmd, stdin: in, stdout: out, stderr: errp}, nil
}

func (c *childProc) Stdin() io.WriteCloser { return c.stdin }
func (c *childProc) Stdout() io.ReadCloser { return c.stdout }
func (c *childProc) Stderr() io.ReadCloser { return c.stderr }

func (c *childProc) Wait() uint32 {
	if err := c.cmd.Wait(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return uint32(ee.ExitCode())
		}
		return 1
	}
	return 0
}
