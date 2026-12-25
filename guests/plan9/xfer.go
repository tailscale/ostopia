// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package plan9

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/ostopia/qemubuild"
)

// overlayDirs lists the top-level directories of rsc/plan9 copied over the
// installed system. The rest (/adm, /cfg, /usr, and so on) holds the
// installer's configuration, and the other architectures' binaries are not
// needed.
var overlayDirs = map[string]bool{
	"386":  true,
	"acme": true,
	"lib":  true,
	"rc":   true,
	"sys":  true,
}

// writeOverlayTar writes the transfer disk at diskPath: a tar archive for the
// guest to extract at the root of its new file system, containing overlayDirs
// from the rsc/plan9 archive at archivePath with patch applied, plus
// cicheckBin as /386/bin/cicheck.
//
// The guest reads the archive straight from the disk with tar, and in phase 3
// the disk carries the kernel back out (see readExport).
func writeOverlayTar(ctx context.Context, diskPath, archivePath string, patch []byte, cicheckBin string, logf func(string, ...any)) error {
	patched, err := patchedFiles(patch)
	if err != nil {
		return err
	}

	cicheckData, err := os.ReadFile(cicheckBin)
	if err != nil {
		return err
	}

	af, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer af.Close()
	gz, err := gzip.NewReader(bufio.NewReader(af))
	if err != nil {
		return fmt.Errorf("%s: %w", archivePath, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	df, err := os.Create(diskPath)
	if err != nil {
		return err
	}
	defer df.Close()

	bw := bufio.NewWriter(df)
	tw := tar.NewWriter(bw)
	add := func(name string, mode int64, data []byte, dir bool) error {
		// The GNU format, unlike USTAR, accepts the tree's UTF-8 names (such
		// as sys/doc/8½). Plan 9's tar reads it as long as names fit in the
		// 100-byte name field, without GNU's long name records.
		if len(name)+1 > 100 {
			return fmt.Errorf("%s: name too long for Plan 9's tar", name)
		}
		hdr := &tar.Header{
			Name:    name,
			Mode:    mode,
			Size:    int64(len(data)),
			ModTime: time.Unix(0, 0),
			Uname:   sshUser,
			Gname:   sshUser,
			Format:  tar.FormatGNU,
		}
		if dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
		} else {
			hdr.Typeflag = tar.TypeReg
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}

	// Files changed by the patch are held back and written, patched, at the
	// end, after their parent directories exist.
	held := map[string][]byte{}
	var nfiles int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%s: %w", archivePath, err)
		}
		// Strip the archive's top-level directory.
		_, name, ok := strings.Cut(strings.TrimSuffix(hdr.Name, "/"), "/")
		if !ok || name == "" {
			continue
		}
		top, _, _ := strings.Cut(name, "/")
		if !overlayDirs[top] {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := add(name, 0o775, nil, true); err != nil {
				return err
			}
		case tar.TypeReg:
			data, err := io.ReadAll(tr)
			if err != nil {
				return fmt.Errorf("%s: %w", hdr.Name, err)
			}
			if patched[name] {
				held[name] = data
				continue
			}
			if err := add(name, hdr.Mode&0o777, data, false); err != nil {
				return err
			}
			nfiles++
		default:
			return fmt.Errorf("%s: unexpected type %q in rsc/plan9 archive", hdr.Name, hdr.Typeflag)
		}
	}

	patchedData, err := applyPatch(ctx, patch, patched, held)
	if err != nil {
		return err
	}
	for name, data := range patchedData {
		if err := add(name, 0o664, data, false); err != nil {
			return err
		}
		nfiles++
	}
	if err := add("386/bin/cicheck", 0o775, cicheckData, false); err != nil {
		return err
	}
	nfiles++
	if err := tw.Close(); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	// Leave room for the kernel coming back out, and round up to a MiB boundary.
	fi, err := df.Stat()
	if err != nil {
		return err
	}
	size := (fi.Size() + 16<<20 + 1<<20 - 1) &^ (1<<20 - 1)
	if err := df.Truncate(size); err != nil {
		return err
	}
	if err := df.Close(); err != nil {
		return err
	}
	if logf != nil {
		logf("wrote rsc/plan9 overlay (%d files, %d patched) to %s (%s)", nfiles, len(held), diskPath, qemubuild.FormatSize(size))
	}
	return nil
}

// patchedFiles returns the set of file names changed by the unified diff patch,
// relative to the root of the Plan 9 tree.
func patchedFiles(patch []byte) (map[string]bool, error) {
	m := map[string]bool{}
	for line := range strings.Lines(string(patch)) {
		if rest, ok := strings.CutPrefix(line, "+++ b/"); ok {
			name := strings.TrimSpace(rest)
			name, _, _ = strings.Cut(name, "\t")
			m[strings.TrimPrefix(path.Clean(name), "/")] = true
		}
	}
	if len(m) == 0 {
		return nil, errors.New("patch changes no files")
	}
	return m, nil
}

// applyPatch applies the unified diff patch to files, which maps names
// relative to the root of the Plan 9 tree to their contents, using the host's
// patch command, and returns the patched contents.
func applyPatch(ctx context.Context, patch []byte, want map[string]bool, files map[string][]byte) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "plan9-patch.*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for name, data := range files {
		p := filepath.Join(dir, "root", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return nil, err
		}
	}
	// The patch's paths are a/sys/... and b/sys/..., so pass -p1.
	cmd := exec.CommandContext(ctx, "patch", "-p1", "--forward", "--batch", "-d", filepath.Join(dir, "root"))
	cmd.Stdin = bytes.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("applying patch: %w\n%s", err, out)
	}
	out := map[string][]byte{}
	for name := range files {
		b, err := os.ReadFile(filepath.Join(dir, "root", filepath.FromSlash(name)))
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	if len(out) != len(want) {
		return nil, fmt.Errorf("patch changes %d files, but the archive had %d of them", len(want), len(out))
	}
	return out, nil
}

// readExport extracts the files the guest wrote to the transfer disk at
// diskPath in phase 3 into dir, and fails unless they are exactly names.
func readExport(diskPath, dir string, logf func(string, ...any), names ...string) error {
	f, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer f.Close()
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	tr := tar.NewReader(f)
	for len(want) > 0 {
		hdr, err := tr.Next()
		if err != nil {
			return fmt.Errorf("reading exported files from %s: %w (still want %v)", diskPath, err, want)
		}
		name := path.Clean(hdr.Name)
		if !want[name] {
			return fmt.Errorf("unexpected file %q exported from the guest", hdr.Name)
		}
		delete(want, name)
		data, err := io.ReadAll(tr)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
		if logf != nil {
			logf("exported %s (%s) from the guest", name, qemubuild.FormatSize(int64(len(data))))
		}
	}
	return nil
}

// WaitForAny reads from the serial console until one of markers appears and
// returns its index. It returns an error if none appears within timeout.
func (s *serialConsole) WaitForAny(timeout time.Duration, markers ...string) (int, error) {
	deadline := time.Now().Add(timeout)
	_ = s.conn.SetReadDeadline(deadline)
	buf := make([]byte, 4096)
	for {
		best, bestIdx := -1, -1
		for i, m := range markers {
			if j := strings.Index(s.buf, m); j >= 0 && (bestIdx < 0 || j < bestIdx) {
				best, bestIdx = i, j
			}
		}
		if best >= 0 {
			s.buf = s.buf[bestIdx+len(markers[best]):]
			return best, nil
		}
		n, err := s.conn.Read(buf)
		if n > 0 {
			s.buf += string(buf[:n])
		}
		if err != nil {
			return -1, fmt.Errorf("waiting for any of %q: %w (got: ...%s)", markers, err, last200(s.buf))
		}
	}
}

// RunChecked sends cmd, which must end by printing okMarker on success or
// failMarker on failure, and returns an error if it does not succeed within
// timeout. The markers should be written in cmd with rc's ^ operator, as in
// "echo DONE^OK", so that the console's echo of cmd itself does not match.
func (s *serialConsole) RunChecked(cmd, okMarker, failMarker string, timeout time.Duration) error {
	if err := s.Send(cmd); err != nil {
		return err
	}
	idx, err := s.WaitForAny(timeout, okMarker, failMarker)
	if err != nil {
		return err
	}
	if idx != 0 {
		// Collect what follows the failure, such as a log tail.
		time.Sleep(2 * time.Second)
		_ = s.conn.SetReadDeadline(time.Now().Add(time.Second))
		rest := make([]byte, 8192)
		n, _ := s.conn.Read(rest)
		return fmt.Errorf("%q failed:\n%s%s", cmd, last200(s.buf), rest[:n])
	}
	return nil
}
