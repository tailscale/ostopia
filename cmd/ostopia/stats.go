// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"

	"github.com/tailscale/ostopia"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/ostopia/oci"
)

// stats holds the catalog counts reported by the hidden "stats" subcommand.
type stats struct {
	Registered int            `json:"registered"`
	Public     int            `json:"public"`
	Published  int            `json:"published,omitempty"`
	Missing    []string       `json:"missing,omitempty"`
	ByOS       map[string]int `json:"byOS"`
}

// runStats implements the hidden "stats" subcommand. It reports how many guest
// image variants are registered and, with --check-ghcr, how many of the
// public ones already have a build on ghcr.io. With --check-readme it
// verifies that the README.md opening counts stay correct.
func runStats(reg *ostopia.Registry, args []string) error {
	fs := flag.NewFlagSet("ostopia stats", flag.ContinueOnError)
	var (
		jsonOut     = fs.Bool("json", false, "output a JSON blob of stats")
		checkGHCR   = fs.Bool("check-ghcr", false, "probe ghcr.io for published builds (network)")
		checkReadme = fs.String("check-readme", "", "verify the guest-image counts in the given README.md and exit non-zero on mismatch")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	builders := reg.Matching(image.Filter{})
	specs := make([]image.Spec, 0, len(builders))
	for _, b := range builders {
		specs = append(specs, b.Spec())
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].ID() < specs[j].ID() })

	st := stats{
		Registered: len(specs),
		ByOS:       make(map[string]int),
	}
	for _, spec := range specs {
		st.ByOS[spec.OS]++
		if isPublicGHCRImage(spec) {
			st.Public++
		}
	}

	if *checkGHCR {
		ctx := context.Background()
		public := selectPublicGHCRSpecs(reg, image.Filter{})
		missing, present, err := findMissingGHCRBuilds(ctx, public, oci.DefaultRepoPrefix, func(ctx context.Context, refStr string) (bool, error) {
			return (&oci.Client{}).Exists(ctx, refStr)
		})
		if err != nil {
			return err
		}
		st.Published = len(present)
		for _, spec := range missing {
			st.Missing = append(st.Missing, spec.ID())
		}
	}

	if *checkReadme != "" {
		if !*checkGHCR {
			return fmt.Errorf("--check-readme needs --check-ghcr to verify the published count")
		}
		if err := checkReadmeCounts(*checkReadme, st); err != nil {
			return err
		}
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}

	fmt.Printf("registered guest images: %d (%d public on ghcr.io)\n", st.Registered, st.Public)
	for os, n := range st.ByOS {
		fmt.Printf("  %s: %d\n", os, n)
	}
	if *checkGHCR {
		fmt.Printf("published on ghcr.io: %d, missing: %d\n", st.Published, len(st.Missing))
	}
	return nil
}

// readmeCountsRe matches the README's opening count sentence, e.g. "includes
// definitions for 69 guest images, 52 of which are pre-built".
var readmeCountsRe = regexp.MustCompile(`includes definitions for (\d+) guest images, (\d+) of which are`)

// checkReadmeCounts verifies that the README at path carries exactly the
// registered and published counts in st.
func checkReadmeCounts(path string, st stats) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	m := readmeCountsRe.FindSubmatch(b)
	if m == nil {
		return fmt.Errorf("%s: no %q count sentence found", path, readmeCountsRe)
	}
	var gotRegistered, gotPublished int
	if _, err := fmt.Sscanf(string(m[1]), "%d", &gotRegistered); err != nil {
		return fmt.Errorf("%s: parsing registered count %q: %w", path, m[1], err)
	}
	if _, err := fmt.Sscanf(string(m[2]), "%d", &gotPublished); err != nil {
		return fmt.Errorf("%s: parsing published count %q: %w", path, m[2], err)
	}
	if gotRegistered != st.Registered || gotPublished != st.Published {
		return fmt.Errorf("%s: says %d guest images, %d pre-built; actual is %d registered, %d published on ghcr.io (run: go run ./cmd/ostopia stats --json --check-ghcr)",
			path, gotRegistered, gotPublished, st.Registered, st.Published)
	}
	fmt.Printf("%s: README counts correct (%d guest images, %d pre-built)\n", path, st.Registered, st.Published)
	return nil
}
