// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Command nixtar produces a squashfs image of a nix store closure, ready to be
// mounted into a Linux VM rootfs. It bind-mounts store paths into a staging
// directory to avoid copying gigabytes of data, then runs mksquashfs.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

var (
	flagOutput        = flag.String("output", "", "path to write output .sqfs")
	flagNixDB         = flag.String("nix-db", "/nix/var/nix/db", "path to nix DB directory")
	flagProfileTarget = flag.String("profile-target", "", "resolved nix profile target (store path)")
	flagGCRoots       = flag.String("gcroots", "", "path to .nix-gcroots directory (optional)")
	flagUID           = flag.Int("uid", 1234, "uid for home directory files")
	flagGID           = flag.Int("gid", 1234, "gid for home directory files")
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("nixtar: ")
	flag.Parse()

	if *flagOutput == "" {
		log.Fatal("--output is required")
	}
	if *flagProfileTarget == "" {
		log.Fatal("--profile-target is required")
	}
	if flag.NArg() == 0 {
		log.Fatal("no store paths specified")
	}

	storePaths := flag.Args()
	log.Printf("packing %d store paths into %s", len(storePaths), *flagOutput)

	t0 := time.Now()

	staging, err := os.MkdirTemp("", "nixtar-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		cleanupMounts(staging, storePaths)
		os.RemoveAll(staging)
	}()

	uid, gid := *flagUID, *flagGID

	storeDir := filepath.Join(staging, "nix/store")
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.Chown(filepath.Join(staging, "nix"), uid, gid); err != nil {
		log.Fatalf("chown nix: %v", err)
	}
	if err := os.Chown(storeDir, uid, gid); err != nil {
		log.Fatalf("chown store: %v", err)
	}
	for i, sp := range storePaths {
		dest := filepath.Join(storeDir, filepath.Base(sp))
		info, err := os.Lstat(sp)
		if err != nil {
			log.Fatalf("stat %s: %v", sp, err)
		}
		if info.IsDir() {
			if err := os.MkdirAll(dest, 0755); err != nil {
				log.Fatal(err)
			}
		} else {
			f, err := os.Create(dest)
			if err != nil {
				log.Fatal(err)
			}
			f.Close()
		}

		cmd := exec.Command("mount", "--bind", sp, dest)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			log.Fatalf("bind mount %s: %v", sp, err)
		}
		if (i+1)%100 == 0 || i == len(storePaths)-1 {
			log.Printf("  mounted %d/%d store paths", i+1, len(storePaths))
		}
	}

	dbParent := filepath.Join(staging, "nix/var/nix")
	if err := os.MkdirAll(dbParent, 0755); err != nil {
		log.Fatal(err)
	}
	for _, d := range []string{filepath.Join(staging, "nix/var"), dbParent} {
		if err := os.Chown(d, uid, gid); err != nil {
			log.Fatalf("chown %s: %v", d, err)
		}
	}
	cpCmd := exec.Command("cp", "-a", *flagNixDB, filepath.Join(dbParent, "db"))
	cpCmd.Stderr = os.Stderr
	if err := cpCmd.Run(); err != nil {
		log.Fatalf("copying nix db: %v", err)
	}

	profileDir := filepath.Join(staging, "home/ubuntu/.local/state/nix/profiles")
	if err := os.MkdirAll(profileDir, 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.Symlink(*flagProfileTarget, filepath.Join(profileDir, "profile")); err != nil {
		log.Fatal(err)
	}
	if err := os.Symlink("/home/ubuntu/.local/state/nix/profiles/profile", filepath.Join(staging, "home/ubuntu/.nix-profile")); err != nil {
		log.Fatal(err)
	}

	if *flagGCRoots != "" {
		gcDest := filepath.Join(staging, "home/ubuntu/.nix-gcroots")
		cmd := exec.Command("cp", "-a", *flagGCRoots, gcDest)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			log.Fatalf("copying gcroots: %v", err)
		}
	}

	chownCmd := exec.Command("chown", "-Rh", fmt.Sprintf("%d:%d", uid, gid), filepath.Join(staging, "home"))
	chownCmd.Stderr = os.Stderr
	if err := chownCmd.Run(); err != nil {
		log.Fatalf("chown home: %v", err)
	}

	tmpPath := *flagOutput + ".tmp"
	sqfsCmd := exec.Command("mksquashfs", staging, tmpPath, "-noappend", "-no-progress")
	sqfsCmd.Stdout = os.Stdout
	sqfsCmd.Stderr = os.Stderr
	if err := sqfsCmd.Run(); err != nil {
		os.Remove(tmpPath)
		log.Fatalf("mksquashfs: %v", err)
	}

	if err := os.Rename(tmpPath, *flagOutput); err != nil {
		log.Fatal(err)
	}

	fi, _ := os.Stat(*flagOutput)
	dur := time.Since(t0).Round(100 * time.Millisecond)
	log.Printf("wrote %s (%dMB) in %v", *flagOutput, fi.Size()>>20, dur)
}

func cleanupMounts(staging string, storePaths []string) {
	storeDir := filepath.Join(staging, "nix/store")
	for _, sp := range storePaths {
		dest := filepath.Join(storeDir, filepath.Base(sp))
		_ = exec.Command("umount", dest).Run()
	}
}
