// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Use the embedded fallback roots, not the image's 2018 /sys/lib/tls/ca.pem.
//go:debug x509usefallbackroots=1

// Command cisshd is the SSH server of the Plan 9 CI guest image.
//
// The image builder in the parent directory installs it as /386/bin/cisshd
// and starts it from cpurc. It's github.com/go4org/plan9netshell/sshd plus
// a "fetch" subcommand that writes the body of an HTTP or HTTPS URL to
// stdout, because the image's hget can't negotiate modern TLS:
//
//	cisshd fetch https://example.com/file >file
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"

	"github.com/go4org/plan9netshell/sshd"
	_ "golang.org/x/crypto/x509roots/fallback"
)

var (
	listenAddr = flag.String("listen", ":22", "TCP address to listen on")
	sshUser    = flag.String("user", "glenda", "username clients must authenticate as")
	sshPass    = flag.String("password", "", "password clients must authenticate with (required)")
	homeDir    = flag.String("home", "/usr/glenda", "directory to run sessions in")
)

func main() {
	if sshd.BeChild() {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "fetch" {
		if err := fetch(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "cisshd fetch: %v\n", err)
			os.Exit(1)
		}
		return
	}

	flag.Parse()
	log.SetPrefix("cisshd: ")
	if *sshPass == "" {
		log.Fatal("--password is required")
	}
	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s", ln.Addr())
	srv := &sshd.Server{User: *sshUser, Password: *sshPass, Dir: *homeDir}
	log.Fatal(srv.Serve(ln))
}

// fetch implements the "fetch URL" subcommand.
func fetch(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: cisshd fetch URL")
	}
	res, err := http.Get(args[0])
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", args[0], res.Status)
	}
	_, err = io.Copy(os.Stdout, res.Body)
	return err
}
