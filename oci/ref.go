// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package oci

import (
	"fmt"
	"strings"

	"github.com/tailscale/ostopia/image"
)

// DefaultRepoPrefix is the default GHCR repository prefix for OStopia images.
const DefaultRepoPrefix = "ghcr.io/tailscale/ostopia"

// Ref is a parsed OCI image reference of the form "[registry/]repo[:tag|@digest]".
type Ref struct {
	Registry    string // e.g. "ghcr.io"
	Repo        string // e.g. "tailscale/ostopia/ubuntu"
	TagOrDigest string // e.g. "24.04", "24.04-amd64", or "sha256:..."
}

// IsRef reports whether s looks like an OCI image reference (for example,
// "ghcr.io/tailscale/ostopia/freebsd:15.2-unstable" or "oci://...") rather than
// a local OStopia image ID or short alias.
func IsRef(s string) bool {
	if strings.HasPrefix(s, "oci://") {
		return true
	}
	if strings.Contains(s, "/") {
		// Reject relative/absolute local filesystem paths.
		if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
			return false
		}
		return true
	}
	return false
}

// ParseRef parses "[oci://][registry/]repo[:tag|@digest]".
// When no registry host is present, Registry defaults to "ghcr.io".
// When no tag or digest is present, TagOrDigest defaults to "latest".
func ParseRef(s string) (Ref, error) {
	s = strings.TrimPrefix(s, "oci://")
	var r Ref
	name := s
	if i := strings.Index(s, "@"); i >= 0 {
		name, r.TagOrDigest = s[:i], s[i+1:]
	} else if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		name, r.TagOrDigest = s[:i], s[i+1:]
	} else {
		r.TagOrDigest = "latest"
	}
	first, rest, ok := strings.Cut(name, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Registry, r.Repo = first, rest
	} else {
		r.Registry, r.Repo = "ghcr.io", name
	}
	r.Repo = strings.Trim(r.Repo, "/")
	if r.Repo == "" || r.TagOrDigest == "" {
		return Ref{}, fmt.Errorf("oci: invalid image reference %q", s)
	}
	return r, nil
}

// String formats r as "registry/repo:tag" or "registry/repo@digest".
func (r Ref) String() string {
	sep := ":"
	if strings.HasPrefix(r.TagOrDigest, "sha256:") {
		sep = "@"
	}
	return r.Registry + "/" + r.Repo + sep + r.TagOrDigest
}

// WithTag returns a copy of r pointing at tagOrDigest.
func (r Ref) WithTag(tagOrDigest string) Ref {
	r.TagOrDigest = tagOrDigest
	return r
}

// ImageRefs holds the canonical OCI references published for a single OStopia
// image build.
type ImageRefs struct {
	// Index is the mutable multi-arch OCI Image Index ref, e.g.
	// "ghcr.io/tailscale/ostopia/ubuntu:24.04".
	Index Ref

	// Arch is the mutable per-architecture manifest ref, e.g.
	// "ghcr.io/tailscale/ostopia/ubuntu:24.04-amd64".
	Arch Ref

	// Immutable is the unique per-build, per-architecture manifest ref, e.g.
	// "ghcr.io/tailscale/ostopia/ubuntu:24.04-2026-12-25T202717Z-c0412f0abc-amd64".
	Immutable Ref
}

// RepoNameForSpec returns the short OCI repository leaf name for spec.
// Linux distros omit the redundant "linux-" prefix (for example,
// "linux-ubuntu-24.04-amd64" maps to "ubuntu").
func RepoNameForSpec(spec image.Spec) string {
	switch {
	case spec.OS == "linux" && spec.Distro != "":
		return spec.Distro
	case spec.OS == "hurd":
		return "hurd"
	case spec.Distro != "":
		return spec.OS + "-" + spec.Distro
	default:
		return spec.OS
	}
}

// RefsForSpec computes the multi-arch index, per-arch, and immutable build refs
// for spec under repoPrefix (such as [DefaultRepoPrefix]).
func RefsForSpec(repoPrefix string, spec image.Spec, buildVersion string, channel image.Channel) (ImageRefs, error) {
	if !spec.Valid() {
		return ImageRefs{}, fmt.Errorf("oci: invalid image spec %q", spec.ID())
	}
	if repoPrefix == "" {
		repoPrefix = DefaultRepoPrefix
	}
	repoPrefix = strings.TrimRight(repoPrefix, "/")
	base, err := ParseRef(repoPrefix + "/" + RepoNameForSpec(spec))
	if err != nil {
		return ImageRefs{}, err
	}

	verTag := spec.Version
	if verTag == "" {
		verTag = "latest"
	}

	indexTag := verTag
	if channel == image.ChannelUnstable {
		if verTag == "latest" {
			indexTag = "unstable"
		} else {
			indexTag = verTag + "-unstable"
		}
	}
	archTag := indexTag + "-" + spec.Arch

	var immutableTag string
	if buildVersion != "" {
		if spec.Version != "" {
			immutableTag = spec.Version + "-" + buildVersion + "-" + spec.Arch
		} else {
			immutableTag = buildVersion + "-" + spec.Arch
		}
	}

	return ImageRefs{
		Index:     base.WithTag(indexTag),
		Arch:      base.WithTag(archTag),
		Immutable: base.WithTag(immutableTag),
	}, nil
}
