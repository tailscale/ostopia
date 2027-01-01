// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package tailcatimg serves and opens OStopia VM image directories over
// tailcat (WireGuard + DERP / direct P2P) so remote hosts can boot large local
// VM images on demand without copying multi-GiB disk files across the network.
//
// The server opens the image's logical disk via [guestbd.FileSource] (handling
// raw, QCOW2, and backing-file chains locally), serves boot-extents.tar.zst for
// background RAM prefetch, and serves on-demand logical disk blocks with
// all-zero elision and zstd compression over HTTP on port 80 of an ephemeral
// [tailcat.Server]. The client prefetches boot-extents.tar.zst via
// [bootextents.StartPrefetch], faults in uncached 256 KiB blocks via
// singleflight HTTP requests over [tailcat.Client], and exposes the result as
// a [guestbd.BaseImageSource] for the host's local CoW NBD server.
package tailcatimg

import (
	"fmt"
	"strings"

	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tailcat"
)

const (
	// DefaultBlockSize is the default logical block fetch granularity (256 KiB).
	DefaultBlockSize = 256 << 10

	// maxBlockReadBytes caps a single /disk HTTP request size on the server.
	maxBlockReadBytes = 4 << 20

	// serverHTTPPort is the virtual TCP port inside the tailcat tunnel.
	serverHTTPPort = 80
)

// Info describes a served VM image directory returned by GET /info.
type Info struct {
	Manifest        image.Manifest `json:"manifest"`
	LogicalSize     int64          `json:"logical_size"`
	DiskFileSize    int64          `json:"disk_file_size"`
	BlockSize       int64          `json:"block_size"`
	HasBootExtents  bool           `json:"has_boot_extents"`
	BootExtentsSize int64          `json:"boot_extents_size,omitempty"`
	BootFiles       []string       `json:"boot_files,omitempty"`
}

// IsRef reports whether s looks like a tailcat image reference, either prefixed
// with "tailcat://" or "tailcat:" or as a bare tailcat address ("tc...").
func IsRef(s string) bool {
	if strings.HasPrefix(s, "tailcat://") || strings.HasPrefix(s, "tailcat:") {
		return true
	}
	if !strings.HasPrefix(s, "tc") || len(s) < 32 {
		return false
	}
	_, err := tailcat.ParseAddr(tailcat.Addr(s))
	return err == nil
}

// ParseRef extracts and validates the tailcat.Addr from a tailcat image
// reference ("tailcat://<addr>", "tailcat:<addr>", or bare "<addr>").
func ParseRef(s string) (tailcat.Addr, error) {
	raw := strings.TrimSpace(s)
	raw = strings.TrimPrefix(raw, "tailcat://")
	raw = strings.TrimPrefix(raw, "tailcat:")
	raw = strings.TrimRight(raw, "/")
	addr := tailcat.Addr(raw)
	if _, err := tailcat.ParseAddr(addr); err != nil {
		return "", fmt.Errorf("tailcatimg: invalid tailcat address %q: %w", s, err)
	}
	return addr, nil
}
