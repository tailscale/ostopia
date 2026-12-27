// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package fuchsia

import (
	"crypto/ed25519"
	"crypto/sha256"
	"strings"

	"golang.org/x/crypto/ssh"
)

// CISSHKeyPair returns the deterministic ed25519 signer and OpenSSH
// authorized_keys line baked into OStopia's ephemeral Fuchsia test images.
//
// Like the hardcoded "admin" password used by other OStopia guest images,
// this key is intentionally non-secret and is only used to authenticate to
// local or CI ephemeral Fuchsia VMs (whose sshd-host requires public-key
// authentication).
func CISSHKeyPair() (ssh.Signer, string) {
	seed := sha256.Sum256([]byte("ostopia-ci-ephemeral-fuchsia-ssh-key-v1"))
	priv := ed25519.NewKeyFromSeed(seed[:])
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		panic("fuchsia: creating ed25519 SSH signer: " + err.Error())
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " ostopia-ci\n"
	return signer, pub
}
