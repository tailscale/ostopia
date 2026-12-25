// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package image defines OStopia's structured guest image labels ([Spec]),
// manifest metadata ([Manifest]), and image resolution.
//
// This package depends only on the Go standard library. For S3 resolution, see
// [github.com/tailscale/ostopia/image/images3].
//
// By default, built images are laid out under:
//
//	<root>/<spec.ID()>/<timestamp>-<githash>[-unstable]/
//	    disk.qcow2
//	    kernel                 # optional direct-boot kernel
//	    kernel.efi             # optional EFI-stub kernel
//	    initrd.img / plan9.ini # optional initrd or boot config
//	    vm-state.bin           # optional migration snapshot
//	    boot-extents.tar.zst   # optional boot prefetch extents
//	    manifest.json          # build and runtime metadata
package image

import (
	"context"
	jsonv1 "encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Image holds the resolved on-host paths (or remote keys) for a VM image.
type Image struct {
	Disk        string
	Kernel      string
	Initrd      string
	EFIKernel   string
	Snapshot    string
	BootExtents string
	Manifest    *Manifest
}

// ErrImageNotFound reports that no valid image matches the requested version.
var ErrImageNotFound = errors.New("image not found")

// Version selects which image to resolve: VersionStable, VersionUnstable, or a
// specific version directory name.
type Version string

const (
	VersionStable   Version = "stable"
	VersionUnstable Version = "unstable"
)

func (v Version) channel() Channel {
	if v == VersionUnstable {
		return ChannelUnstable
	}
	return channelOfName(string(v))
}

func (v Version) dirName() string {
	switch v {
	case VersionStable, VersionUnstable:
		return ""
	}
	return string(v)
}

var versionRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{6})Z-[0-9a-f]{10}` +
	`(?:` + regexp.QuoteMeta(UnstableVersionSuffix) + `)?$`)

// VersionTimeLayout is the UTC timestamp format used in version directory names.
const VersionTimeLayout = "2006-01-02T150405Z"

const versionTimeLayoutNoZ = "2006-01-02T150405"

// ParseVersion validates s as VersionStable, VersionUnstable, or a canonical
// <timestamp>-<githash>[-unstable] version directory name.
func ParseVersion(s string) (Version, bool) {
	switch v := Version(s); v {
	case VersionStable, VersionUnstable:
		return v, true
	}
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	if _, err := time.Parse(versionTimeLayoutNoZ, m[1]); err != nil {
		return "", false
	}
	return Version(s), true
}

func channelOfName(name string) Channel {
	if strings.HasSuffix(name, UnstableVersionSuffix) {
		return ChannelUnstable
	}
	return ChannelStable
}

func channelOf(name string, m *Manifest) Channel {
	byName := channelOfName(name)
	if byName != m.Channel {
		return Channel("mismatch")
	}
	return byName
}

// Store is a read-only image storage backend (such as S3 or an HTTP mirror)
// used by [ResolveVersionFrom] and [ResolveVersionFromAt].
type Store interface {
	// ListDirs returns the immediate subdirectory names under parent.
	ListDirs(ctx context.Context, parent string) ([]string, error)
	// ListFiles returns the immediate file names inside dir.
	ListFiles(ctx context.Context, dir string) ([]string, error)
	// ReadFile reads the contents of the file at key.
	ReadFile(ctx context.Context, key string) ([]byte, error)
}

// ResolveVersion resolves the image for spec and version under root/<spec.ID()>.
func ResolveVersion(root string, spec Spec, version Version) (*Image, error) {
	return ResolveVersionAt(filepath.Join(root, spec.ID()), version)
}

// ResolveVersionAt resolves the newest valid image matching version directly
// under parentDir (for example, "<root>/<spec.ID()>" or a legacy "<root>/<os>/<vmm>").
func ResolveVersionAt(parentDir string, version Version) (*Image, error) {
	if _, ok := ParseVersion(string(version)); !ok {
		return nil, fmt.Errorf("invalid image version %q", version)
	}
	wantChannel, wantDir := version.channel(), version.dirName()

	ents, err := os.ReadDir(parentDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrImageNotFound, parentDir, err)
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", parentDir, err)
	}
	slices.SortFunc(ents, func(a, b os.DirEntry) int {
		return strings.Compare(b.Name(), a.Name())
	})

	for _, ent := range ents {
		if !ent.IsDir() {
			continue
		}
		if wantDir != "" && ent.Name() != wantDir {
			continue
		}
		img, err := LoadDir(filepath.Join(parentDir, ent.Name()))
		if err != nil || channelOf(ent.Name(), img.Manifest) != wantChannel {
			continue
		}
		return img, nil
	}

	return nil, fmt.Errorf("%w: no valid image in %s for version %q", ErrImageNotFound, parentDir, version)
}

// ResolveVersionFrom resolves the image for spec and version from store under
// "<spec.ID()>/". Returned Image paths hold slash-separated keys.
func ResolveVersionFrom(ctx context.Context, store Store, spec Spec, version Version) (*Image, error) {
	return ResolveVersionFromAt(ctx, store, spec.ID(), version)
}

// ResolveVersionFromAt resolves the newest valid image matching version from
// store under prefix. Returned Image paths hold slash-separated keys.
func ResolveVersionFromAt(ctx context.Context, store Store, prefix string, version Version) (*Image, error) {
	if _, ok := ParseVersion(string(version)); !ok {
		return nil, fmt.Errorf("invalid image version %q", version)
	}
	wantChannel, wantDir := version.channel(), version.dirName()

	parent := strings.Trim(prefix, "/")
	var dirs []string
	if wantDir != "" {
		dirs = []string{wantDir}
	} else {
		all, err := store.ListDirs(ctx, parent)
		if err != nil {
			return nil, err
		}
		for _, name := range all {
			if name == "" || channelOfName(name) != wantChannel {
				continue
			}
			dirs = append(dirs, name)
		}
		slices.SortFunc(dirs, func(a, b string) int {
			return strings.Compare(b, a)
		})
	}

	for _, dir := range dirs {
		dirKey := path.Join(parent, dir)
		files, err := store.ListFiles(ctx, dirKey)
		if err != nil || !slices.Contains(files, "manifest.json") {
			continue
		}
		manifestBytes, err := store.ReadFile(ctx, path.Join(dirKey, "manifest.json"))
		if err != nil {
			continue
		}
		img, err := loadImage(dirKey, dir, manifestBytes, func(file string) bool {
			return slices.Contains(files, file)
		}, path.Join)
		if err != nil || channelOf(dir, img.Manifest) != wantChannel {
			continue
		}
		return img, nil
	}

	return nil, fmt.Errorf("%w: no valid image under %s for version %q", ErrImageNotFound, parent, version)
}

// LoadDir loads and validates the image in a version directory containing
// manifest.json and its referenced artifact files.
func LoadDir(dir string) (*Image, error) {
	name := filepath.Base(dir)
	manifestBytes, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	return loadImage(dir, name, manifestBytes, func(file string) bool {
		_, err := os.Stat(filepath.Join(dir, file))
		return err == nil
	}, filepath.Join)
}

func loadImage(dir, name string, manifestBytes []byte, exists func(file string) bool, join func(elem ...string) string) (*Image, error) {
	var m Manifest
	if err := jsonv1.Unmarshal(manifestBytes, &m); err != nil {
		return nil, fmt.Errorf("parsing %s manifest: %w", dir, err)
	}
	if m.DiskFile == "" {
		return nil, fmt.Errorf("%s manifest names no disk file", dir)
	}
	if m.Version != "" && m.Version != name {
		return nil, fmt.Errorf("%s manifest is for version %q", dir, m.Version)
	}
	m.Version = name

	img := &Image{
		Disk:     join(dir, m.DiskFile),
		Manifest: &m,
	}
	if !exists(m.DiskFile) {
		return nil, fmt.Errorf("%s: disk %s missing", dir, m.DiskFile)
	}
	if m.KernelFile != "" {
		img.Kernel = join(dir, m.KernelFile)
		if !exists(m.KernelFile) {
			return nil, fmt.Errorf("%s: kernel %s missing", dir, m.KernelFile)
		}
	}
	if m.InitrdFile != "" {
		if img.Kernel == "" {
			return nil, fmt.Errorf("%s manifest names an initrd but no kernel", dir)
		}
		img.Initrd = join(dir, m.InitrdFile)
		if !exists(m.InitrdFile) {
			return nil, fmt.Errorf("%s: initrd %s missing", dir, m.InitrdFile)
		}
	}
	if m.EFIKernelFile != "" && exists(m.EFIKernelFile) {
		img.EFIKernel = join(dir, m.EFIKernelFile)
	}
	if m.BootExtentsFile != "" && exists(m.BootExtentsFile) {
		img.BootExtents = join(dir, m.BootExtentsFile)
	}
	if m.SnapshotFile != "" {
		img.Snapshot = join(dir, m.SnapshotFile)
	}
	return img, nil
}
