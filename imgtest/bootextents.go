// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package imgtest

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/ostopia/bootextents"
	"github.com/tailscale/ostopia/image"
	"github.com/tailscale/tb/guestbd"
)

// bootExtentRecorder wraps a guestbd.BaseImageSource so every ReadAt issued by
// the booting guest is recorded in first-read order.
type bootExtentRecorder struct {
	diskPath string
	rec      *bootextents.Recorder
}

func newBootExtentRecorder(diskPath string) *bootExtentRecorder {
	return &bootExtentRecorder{
		diskPath: diskPath,
		rec:      bootextents.NewRecorder(),
	}
}

func (r *bootExtentRecorder) Source() guestbd.BaseImageSource {
	baseSrc := guestbd.FileSource(r.diskPath)
	return func() (guestbd.BaseImage, error) {
		base, err := baseSrc()
		if err != nil {
			return nil, err
		}
		return &recordingBaseImage{BaseImage: base, rec: r.rec}, nil
	}
}

// WriteArchive writes boot-extents.tar.zst inside imgDir and updates
// manifest.json's boot_extents_file field atomically.
func (r *bootExtentRecorder) WriteArchive(imgDir string, img *image.Image, bootDur time.Duration, logf func(string, ...any)) (string, error) {
	extents := r.rec.Extents()
	if len(extents) == 0 {
		return "", fmt.Errorf("bootextents: no disk reads were recorded for %s", img.Disk)
	}
	base, err := guestbd.FileSource(r.diskPath)()
	if err != nil {
		return "", fmt.Errorf("bootextents: opening %s: %w", r.diskPath, err)
	}
	defer base.Close()

	dst := filepath.Join(imgDir, bootextents.FileName)
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	meta := bootextents.Meta{
		OS:         img.Manifest.OS,
		Image:      img.Manifest.Version,
		Disk:       img.Manifest.DiskFile,
		DiskSize:   base.Size(),
		BootMillis: bootDur.Milliseconds(),
	}
	if err := bootextents.Write(f, meta, extents, base); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", fmt.Errorf("bootextents: writing %s: %w", dst, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", err
	}

	m := *img.Manifest
	m.BootExtentsFile = bootextents.FileName
	if err := m.WriteFile(filepath.Join(imgDir, "manifest.json")); err != nil {
		return "", err
	}
	if logf != nil {
		if st, err := os.Stat(dst); err == nil {
			logf("recorded %s (%d extents, %d KiB compressed)", bootextents.FileName, len(extents), st.Size()>>10)
		}
	}
	return dst, nil
}

type recordingBaseImage struct {
	guestbd.BaseImage
	rec *bootextents.Recorder
}

func (r *recordingBaseImage) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.BaseImage.ReadAt(p, off)
	if n > 0 {
		r.rec.Read(off, int64(n))
	}
	return n, err
}

// BaseImageKey returns nil so guestbd always reads through this recording
// wrapper instead of reusing an unrecorded cached state.
func (r *recordingBaseImage) BaseImageKey() any { return nil }

func startGuestBDUnix(sockPath string, src guestbd.BaseImageSource) (cleanup func(), err error) {
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listening NBD unix socket: %w", err)
	}
	srv := guestbd.NewServer(src)
	go func() { _ = srv.Serve(ln) }()
	return func() {
		srv.Close()
		ln.Close()
	}, nil
}
