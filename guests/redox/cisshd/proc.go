// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"io"
	"os"
	"os/exec"
)

type childProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
}

// startChild launches the shell for one SSH session. With command set it runs
// `shell -c command`; otherwise it starts an interactive shell (-i), since the
// shell's stdin is a pipe rather than a tty and bash would otherwise run
// non-interactively with no prompt.
func startChild(shell, command string) (*childProc, error) {
	// Redox's init starts services with a minimal environment, and bash needs
	// PATH to find anything, so always provide one.
	env := os.Environ()
	env = append(env, "PATH=/usr/bin:/bin", "HOME=/root", "TERM=xterm-256color")

	var cmd *exec.Cmd
	if command != "" {
		cmd = exec.Command(shell, "-c", command)
	} else {
		cmd = exec.Command(shell, "-i")
	}
	cmd.Env = env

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
