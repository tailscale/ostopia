// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package vmboot

import (
	"testing"

	"github.com/tailscale/ostopia/guests/all"
)

func TestEveryRegisteredGuestHasProfile(t *testing.T) {
	reg := all.NewRegistry(nil)
	for _, id := range reg.IDs() {
		b := reg.Lookup(id)
		prof, ok := ProfileFor(b.Spec())
		if !ok {
			t.Errorf("missing vmboot.Profile for registered image %q", id)
			continue
		}
		if !prof.NoSSH && prof.SSHUser == "" {
			t.Errorf("profile for %q has empty SSHUser", id)
		}
		if len(prof.Backends) == 0 {
			t.Errorf("profile for %q has no supported backends", id)
		}
		if !prof.NoSSH && len(prof.SmokeCmds) == 0 {
			t.Errorf("profile for %q has no smoke commands", id)
		}
		if prof.NitroSandbox && prof.NitroSandboxError != "" {
			t.Errorf("profile for %q sets both NitroSandbox=true and NitroSandboxError=%q", id, prof.NitroSandboxError)
		}
		if !prof.NitroSandbox && prof.NitroSandboxError == "" {
			t.Errorf("profile for %q has NitroSandbox=false without an explicit NitroSandboxError", id)
		}
	}
}

func TestParseBackend(t *testing.T) {
	for _, b := range AllBackends {
		got, err := ParseBackend(string(b))
		if err != nil || got != b {
			t.Fatalf("ParseBackend(%q) = (%q, %v)", b, got, err)
		}
	}
	if _, err := ParseBackend("bogus"); err == nil {
		t.Fatal("expected error for unknown backend")
	}
}
