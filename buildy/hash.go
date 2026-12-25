// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tailscale/tb/sparse"
)

// computeInputHash computes a deterministic hex SHA-256 input hash for t.
// It hashes all declared Files, Embed inputs, DockerContext sources, HashFunc
// output, and sorted dependency output hashes.
func computeInputHash(ctx context.Context, t *Target, depOutputHashes map[string]string) (string, error) {
	h := sha256.New()

	if t.Inputs.HashFunc != nil {
		h.Write([]byte("hashfunc\x00"))
		if err := t.Inputs.HashFunc(ctx, h); err != nil {
			return "", fmt.Errorf("target %s: HashFunc: %w", t.name, err)
		}
		h.Write([]byte{0})
	}

	if len(t.Inputs.Files) > 0 {
		h.Write([]byte("files\x00"))
		if err := hashHostFiles(h, t.Inputs.Files); err != nil {
			return "", fmt.Errorf("target %s: hash files: %w", t.name, err)
		}
	}

	if len(t.Inputs.Embed) > 0 {
		h.Write([]byte("embed\x00"))
		for _, em := range t.Inputs.Embed {
			if err := hashEmbedInput(h, em); err != nil {
				return "", fmt.Errorf("target %s: hash embed: %w", t.name, err)
			}
		}
	}

	if len(t.Inputs.DockerContext) > 0 {
		h.Write([]byte("dockerctx\x00"))
		keys := make([]string, 0, len(t.Inputs.DockerContext))
		for k := range t.Inputs.DockerContext {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			src := t.Inputs.DockerContext[k]
			h.Write([]byte(k))
			h.Write([]byte{0})
			if err := hashContextSource(h, src); err != nil {
				return "", fmt.Errorf("target %s: docker context %q: %w", t.name, k, err)
			}
		}
	}

	if len(depOutputHashes) > 0 {
		h.Write([]byte("deps\x00"))
		deps := make([]string, 0, len(depOutputHashes))
		for name := range depOutputHashes {
			deps = append(deps, name)
		}
		sort.Strings(deps)
		for _, dep := range deps {
			h.Write([]byte(dep))
			h.Write([]byte{'='})
			h.Write([]byte(depOutputHashes[dep]))
			h.Write([]byte{0})
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashHostFiles(w io.Writer, patterns []string) error {
	var paths []string
	for _, pat := range patterns {
		matches, err := filepath.Glob(pat)
		if err != nil {
			return fmt.Errorf("glob %q: %w", pat, err)
		}
		if len(matches) == 0 {
			if !strings.ContainsAny(pat, "*?[") {
				if _, err := os.Stat(pat); err != nil {
					return fmt.Errorf("input file %q: %w", pat, err)
				}
				paths = append(paths, pat)
			}
			continue
		}
		paths = append(paths, matches...)
	}
	sort.Strings(paths)
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			continue
		}
		io.WriteString(w, p)
		w.Write([]byte{0})
		if err := hashFileContents(w, p); err != nil {
			return err
		}
		w.Write([]byte{0})
	}
	return nil
}

func hashEmbedInput(w io.Writer, em EmbedInput) error {
	if em.FS == nil {
		return nil
	}
	var paths []string
	if len(em.Paths) > 0 {
		paths = append(paths, em.Paths...)
	} else {
		err := fs.WalkDir(em.FS, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				paths = append(paths, p)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		io.WriteString(w, p)
		w.Write([]byte{0})
		f, err := em.FS.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, f)
		f.Close()
		if copyErr != nil {
			return copyErr
		}
		w.Write([]byte{0})
	}
	return nil
}

func hashContextSource(w io.Writer, src ContextSource) error {
	switch {
	case src.HostPath != "":
		return hashFileContents(w, src.HostPath)
	case src.FS != nil:
		f, err := src.FS.Open(src.FSPath)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	default:
		_, err := w.Write(src.Data)
		return err
	}
}

func hashFileContents(w io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// materializeDockerContext writes all entries in ctxFiles to a new temporary
// directory and returns its path. The caller is responsible for removing it.
func materializeDockerContext(ctxFiles map[string]ContextSource) (string, error) {
	dir, err := os.MkdirTemp("", "buildy-dockerctx-*")
	if err != nil {
		return "", err
	}
	for dst, src := range ctxFiles {
		clean := filepath.Clean(dst)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			os.RemoveAll(dir)
			return "", fmt.Errorf("invalid docker context path %q", dst)
		}
		full := filepath.Join(dir, clean)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
		mode := src.Mode
		if mode == 0 {
			mode = 0644
		}
		var data []byte
		switch {
		case src.HostPath != "":
			info, err := os.Stat(src.HostPath)
			if err != nil {
				os.RemoveAll(dir)
				return "", err
			}
			if src.Mode == 0 {
				mode = info.Mode().Perm()
			}
			data, err = os.ReadFile(src.HostPath)
			if err != nil {
				os.RemoveAll(dir)
				return "", err
			}
		case src.FS != nil:
			data, err = fs.ReadFile(src.FS, src.FSPath)
			if err != nil {
				os.RemoveAll(dir)
				return "", err
			}
		default:
			data = src.Data
		}
		if err := os.WriteFile(full, data, mode); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

// HashSparseFile computes a deterministic SHA-256 hash of a file while skipping
// sparse holes using tb/sparse. The hash incorporates the file's logical size
// plus every data extent's offset, length, and contents, so sparse files with
// identical logical data and hole layouts hash identically without reading holes.
func HashSparseFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", err
	}

	h := sha256.New()
	var hdr [16]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(fi.Size()))
	h.Write(hdr[:8])

	for res := range sparse.Extents(f) {
		ext, err := res.Value()
		if err != nil {
			return "", err
		}
		binary.LittleEndian.PutUint64(hdr[0:8], uint64(ext.Offset))
		binary.LittleEndian.PutUint64(hdr[8:16], uint64(ext.Length))
		h.Write(hdr[:])
		if _, err := io.CopyN(h, f, ext.Length); err != nil {
			return "", err
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// computeOutputHash computes the output hash of t's local artifact.
func computeOutputHash(ctx context.Context, t *Target) (string, error) {
	switch {
	case t.Output.File != "":
		return HashSparseFile(t.Output.File)
	case t.Output.DockerImage != "":
		return dockerImageID(ctx, t.Output.DockerImage)
	default:
		return "", nil
	}
}

func dockerImageExists(ctx context.Context, image string) bool {
	return exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() == nil
}

func dockerImageID(ctx context.Context, image string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format={{.Id}}", image).Output()
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	id = strings.TrimPrefix(id, "sha256:")
	return id, nil
}

func readHashFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeHashFile(path, hash string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(hash+"\n"), 0644)
}
