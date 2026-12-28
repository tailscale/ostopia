// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Command cisshd is a minimal pure-Go SSH server for Redox OS CI and
// interactive web playground guests.
//
// Redox 0.9/nightly images ship no SSH server, so OStopia cross-compiles this
// binary and injects it into the image. It is started by
// /usr/lib/init.d/20_sshd, which Redox's init runs in sorted order after the
// network stack (10_net) and before the consoles (30_console).
//
// Redox's init waits for every init.d line to exit, so cisshd re-execs itself
// with --worker (stdio detached to the log file) and the initial process exits
// immediately. Use --foreground to skip that, e.g. when testing on Linux.
//
// The binary is published prebuilt to
// ghcr.io/tailscale/ostopia/upstream-mirrors:redox-cisshd-v3 so image builds
// do not need to compile a Go tree. It needs the GOOS=redox Go port at
// https://github.com/bradfitz/go/tree/bradfitz/redox (commit 8bccdba6d6) and
// builds as a standalone module (this package plus poweroff's main.go):
//
//	git clone -b bradfitz/redox https://github.com/bradfitz/go redox-go
//	cd redox-go/src && ./make.bash
//	export GOROOT=$PWD/../redox-go GOTOOLCHAIN=local
//	cd <module-dir> && GOOS=redox GOARCH=amd64 $GOROOT/bin/go mod tidy
//	GOOS=redox GOARCH=amd64 $GOROOT/bin/go build -trimpath -o cisshd ./cisshd
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/ssh"
)

func main() {
	var (
		listenAddr = flag.String("listen", ":22", "TCP address to listen on")
		user       = flag.String("user", "root", "allowed SSH username")
		password   = flag.String("password", "admin", "allowed SSH password")
		shell      = flag.String("shell", "/bin/sh", "shell binary for exec and shell requests")
		hostKey    = flag.String("host-key", "/tmp/cisshd_host_ed25519", "path to persisted Ed25519 host key")
		logFile    = flag.String("log", "", "log file path (default stderr, or /tmp/cisshd.log when daemonizing)")
		foreground = flag.Bool("foreground", false, "serve in the foreground instead of daemonizing")
		worker     = flag.Bool("worker", false, "internal: the daemonized worker process")
	)
	flag.Parse()

	if *worker || *foreground {
		if *logFile != "" {
			if f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				log.SetOutput(f)
			}
		}
	} else {
		// Daemonize: re-exec with --worker, stdio pointed at the log file so
		// init's wait on this process (and its pipes) returns promptly.
		logPath := *logFile
		if logPath == "" {
			logPath = "/tmp/cisshd.log"
		}
		if err := daemonize(logPath); err != nil {
			log.Fatalf("cisshd: daemonize: %v", err)
		}
		return
	}

	signer, err := loadOrCreateHostKey(*hostKey)
	if err != nil {
		log.Fatalf("cisshd: host key: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() != *user {
				return nil, fmt.Errorf("unknown user %q", c.User())
			}
			if subtle.ConstantTimeCompare(pass, []byte(*password)) != 1 {
				return nil, fmt.Errorf("invalid password")
			}
			return &ssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatalf("cisshd: listen %s: %v", *listenAddr, err)
	}
	log.Printf("cisshd: listening on %s (user=%s)", ln.Addr(), *user)

	for {
		nc, err := ln.Accept()
		if err != nil {
			log.Printf("cisshd: accept: %v", err)
			continue
		}
		go handleConn(nc, cfg, *shell)
	}
}

// daemonize spawns a copy of this process with --worker appended to the same
// arguments, with stdin from /dev/null and stdout/stderr appended to logPath,
// then returns so main can exit zero.
func daemonize(logPath string) error {
	args := append(os.Args[1:], "--worker")
	cmd := exec.Command(os.Args[0], args...)
	cmd.Args[0] = os.Args[0]
	cmd.Stdin = nil
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		// Fall back to the parent's stdio rather than failing to start.
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else {
		defer f.Close()
		cmd.Stdout = f
		cmd.Stderr = f
	}
	return cmd.Start()
}

func loadOrCreateHostKey(path string) (ssh.Signer, error) {
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if signer, err := ssh.ParsePrivateKey(raw); err == nil {
				return signer, nil
			}
		}
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if path != "" {
		if blk, err := ssh.MarshalPrivateKey(priv, "ostopia-redox"); err == nil {
			_ = os.MkdirAll(filepath.Dir(path), 0o755)
			_ = os.WriteFile(path, pem.EncodeToMemory(blk), 0o600)
		}
	}
	return ssh.NewSignerFromKey(priv)
}

func handleConn(nc net.Conn, cfg *ssh.ServerConfig, shell string) {
	defer nc.Close()
	sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		log.Printf("cisshd: connection from %s: %v", nc.RemoteAddr(), err)
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		ch, requests, err := newCh.Accept()
		if err != nil {
			continue
		}
		go handleSession(ch, requests, shell)
	}
}

func handleSession(ch ssh.Channel, requests <-chan *ssh.Request, shell string) {
	defer ch.Close()

	hasPTY := false
	for req := range requests {
		switch req.Type {
		case "pty-req":
			// There is no real pty behind this (Redox's ptyd is not wired up
			// to Go yet), but cisshd emulates the line discipline itself, so
			// accepting the request keeps terminal clients happy.
			hasPTY = true
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "window-change", "env":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			code := runCmd(ch, shell, payload.Command, hasPTY)
			sendExitStatus(ch, code)
			return
		case "shell":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			code := runCmd(ch, shell, "", true)
			sendExitStatus(ch, code)
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func runCmd(ch ssh.Channel, shell, command string, interactive bool) uint32 {
	proc, err := startChild(shell, command)
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "cisshd: start %s: %v\r\n", shell, err)
		return 1
	}
	stdin := proc.Stdin()
	stdout := proc.Stdout()
	stderr := proc.Stderr()

	// One lock serializes every write to the client, whether it comes from
	// the pumps or the line discipline's echo. Interactive sessions expect
	// CRLF line endings (ONLCR) because there is no tty between the shell and
	// the SSH client, while non-PTY exec sessions pass bytes through raw.
	var outMu sync.Mutex
	writeCh := func(p []byte) error {
		outMu.Lock()
		defer outMu.Unlock()
		_, err := ch.Write(p)
		return err
	}
	writeErr := func(p []byte) error {
		outMu.Lock()
		defer outMu.Unlock()
		_, err := ch.Stderr().Write(p)
		return err
	}
	var stdoutW, stderrW io.Writer
	if interactive {
		stdoutW = &crlfWriter{w: writeCh}
		stderrW = &crlfWriter{w: writeErr}
	} else {
		stdoutW = rawWriter{w: writeCh}
		stderrW = rawWriter{w: writeErr}
	}

	var wg sync.WaitGroup
	pumpOut := func(src io.Reader, dst io.Writer) {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}
	wg.Add(2)
	go pumpOut(stdout, stdoutW)
	if command == "" || interactive {
		// Interactive sessions merge stderr into the main stream so prompts
		// and errors render in order on the terminal.
		go pumpOut(stderr, stdoutW)
	} else {
		go pumpOut(stderr, stderrW)
	}

	go func() {
		defer stdin.Close()
		if command != "" {
			if interactive {
				_, _ = io.Copy(stdin, &crStripper{rd: ch})
			} else {
				_, _ = io.Copy(stdin, ch)
			}
			return
		}
		// Shell sessions: Redox has no pty(7) the shell can use, so emulate
		// the line discipline in front of the shell's stdin: echo typed
		// characters (piped shells do not echo), turn Enter into a bare LF
		// for the shell while echoing CRLF, and handle backspace and Ctrl-C.
		var line []byte
		var lastCR bool
		buf := make([]byte, 256)
		for {
			n, err := ch.Read(buf)
			for _, b := range buf[:n] {
				if b == '\n' && lastCR {
					// A LF right after the CR of the same Enter keypress.
					lastCR = false
					continue
				}
				lastCR = b == '\r'
				switch b {
				case '\r', '\n':
					_ = writeCh([]byte("\r\n"))
					line = append(line, '\n')
					if _, werr := stdin.Write(line); werr != nil {
						return
					}
					line = line[:0]
				case 0x7f, '\b':
					if len(line) > 0 {
						line = line[:len(line)-1]
						_ = writeCh([]byte("\b \b"))
					}
				case 0x03: // Ctrl-C
					line = line[:0]
					_ = writeCh([]byte("^C\r\n"))
				case 0x04: // Ctrl-D
					return
				default:
					if b >= 0x20 || b == '\t' {
						line = append(line, b)
						_ = writeCh([]byte{b})
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	wg.Wait()
	return proc.Wait()
}

// rawWriter adapts an error-returning write callback to io.Writer.
type rawWriter struct {
	w func([]byte) error
}

func (r rawWriter) Write(p []byte) (int, error) {
	if err := r.w(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// crStripper drops carriage returns so \r\n line endings from SSH terminals
// reach the program as \n.
type crStripper struct {
	rd io.Reader
}

func (s *crStripper) Read(p []byte) (int, error) {
	n, err := s.rd.Read(p)
	out := p[:0]
	for _, b := range p[:n] {
		if b != '\r' {
			out = append(out, b)
		}
	}
	return len(out), err
}

// crlfWriter translates LF to CRLF like a terminal's ONLCR, since there is no
// tty between the program and the SSH client.
type crlfWriter struct {
	w      func([]byte) error
	lastCR bool
}

func (w *crlfWriter) Write(p []byte) (int, error) {
	out := make([]byte, 0, len(p)+16)
	for _, b := range p {
		if b == '\n' && !w.lastCR {
			out = append(out, '\r', '\n')
		} else {
			out = append(out, b)
		}
		w.lastCR = b == '\r'
	}
	if err := w.w(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

func sendExitStatus(ch ssh.Channel, code uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], code)
	_, _ = ch.SendRequest("exit-status", false, b[:])
}
