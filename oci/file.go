// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// Media types and annotations for mirrored raw files stored as chunked OCI
// artifacts (for example, upstream ISOs or OTA zips exceeding GitHub Releases'
// 2 GiB asset limit).
const (
	ArtifactTypeFile     = "application/vnd.tailscale.ostopia.file.v1"
	MediaTypeEmptyConfig = "application/vnd.oci.empty.v1+json"
	MediaTypeFileChunk   = "application/vnd.tailscale.ostopia.file.chunk.v1"

	AnnotFileSize   = "com.tailscale.ostopia.file.size"
	AnnotFileSHA256 = "com.tailscale.ostopia.file.sha256"
)

// PushFileOptions configures [Client.PushFile].
type PushFileOptions struct {
	// SourceURL sets org.opencontainers.image.source so GHCR links the package
	// to the repository (defaults to https://github.com/tailscale/ostopia).
	SourceURL string

	// ChunkSize overrides [DefaultChunkSize] (64 MiB) when > 0.
	ChunkSize int64

	// Parallel bounds concurrent chunk uploads (defaults to 6).
	Parallel int

	// Logf receives optional progress messages.
	Logf func(string, ...any)
}

// PushFileResult reports the published reference, digest, and file metadata
// from [Client.PushFile].
type PushFileResult struct {
	Ref            Ref
	ManifestDigest string
	FileName       string
	FileSize       int64
	FileSHA256     string
	NumChunks      int
}

// PushFile uploads a single arbitrary file (such as an upstream ISO or OTA zip)
// to refStr as fixed-size SHA-256-verified OCI chunk layers.
func (c *Client) PushFile(ctx context.Context, filePath, refStr string, opts PushFileOptions) (*PushFileResult, error) {
	ref, err := ParseRef(refStr)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("oci: stat %s: %w", filePath, err)
	}
	fileSize := st.Size()
	if fileSize <= 0 {
		return nil, fmt.Errorf("oci: file %s is empty", filePath)
	}

	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	parallel := opts.Parallel
	if parallel <= 0 {
		parallel = defaultParallel
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	logf("hashing %s (%d bytes, %d MiB chunks)...", filepath.Base(filePath), fileSize, chunkSize>>20)
	fileDigest, chunks, err := hashFileChunks(filePath, fileSize, chunkSize)
	if err != nil {
		return nil, err
	}

	rc := newRepoClient(c, ref)

	emptyCfg := []byte("{}")
	emptyCfgDigest := sha256Digest(emptyCfg)
	if err := rc.putBlob(ctx, emptyCfgDigest, int64(len(emptyCfg)), bytesOpener(emptyCfg)); err != nil {
		return nil, fmt.Errorf("oci: uploading empty config: %w", err)
	}

	layers := make([]Descriptor, len(chunks))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for i, ch := range chunks {
		layers[i] = Descriptor{
			MediaType: MediaTypeFileChunk,
			Digest:    ch.Digest,
			Size:      ch.Size,
			Annotations: map[string]string{
				AnnotChunkIndex:  strconv.Itoa(ch.Index),
				AnnotChunkOffset: strconv.FormatInt(ch.Offset, 10),
				AnnotChunkSize:   strconv.FormatInt(ch.Size, 10),
			},
		}
		g.Go(func() error {
			logf("uploading chunk %d/%d (%d MiB)...", ch.Index+1, len(chunks), (ch.Size+(1<<20)-1)>>20)
			return rc.putBlob(gctx, ch.Digest, ch.Size, sectionFileOpener(filePath, ch.Offset, ch.Size))
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("oci: uploading file chunks: %w", err)
	}

	sourceURL := opts.SourceURL
	if sourceURL == "" {
		sourceURL = "https://github.com/tailscale/ostopia"
	}
	m := OCIManifest{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		ArtifactType:  ArtifactTypeFile,
		Config: Descriptor{
			MediaType: MediaTypeEmptyConfig,
			Digest:    emptyCfgDigest,
			Size:      int64(len(emptyCfg)),
		},
		Layers: layers,
		Annotations: map[string]string{
			AnnotSource:     sourceURL,
			AnnotCreated:    time.Now().UTC().Format(time.RFC3339),
			AnnotTitle:      filepath.Base(filePath),
			AnnotFileSize:   strconv.FormatInt(fileSize, 10),
			AnnotFileSHA256: fileDigest,
		},
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')

	logf("pushing manifest %s", ref)
	if err := rc.putManifestRaw(ctx, ref.TagOrDigest, mediaTypeOCIManifest, raw); err != nil {
		return nil, err
	}

	return &PushFileResult{
		Ref:            ref,
		ManifestDigest: sha256Digest(raw),
		FileName:       filepath.Base(filePath),
		FileSize:       fileSize,
		FileSHA256:     fileDigest,
		NumChunks:      len(chunks),
	}, nil
}

// PullFileOptions configures [Client.PullFile].
type PullFileOptions struct {
	// Parallel bounds concurrent chunk downloads (defaults to 6).
	Parallel int

	// WantSHA256, when non-empty, requires the assembled file's SHA-256 hex
	// digest (with or without a "sha256:" prefix) to match.
	WantSHA256 string

	// Logf receives optional progress messages.
	Logf func(string, ...any)
}

// PullFile downloads a chunked file artifact published by [Client.PushFile]
// into dstPath atomically, verifying every chunk's SHA-256 and the whole-file
// SHA-256.
func (c *Client) PullFile(ctx context.Context, refStr, dstPath string, opts PullFileOptions) error {
	ref, err := ParseRef(refStr)
	if err != nil {
		return err
	}
	rc := newRepoClient(c, ref)

	raw, _, err := rc.getManifestRaw(ctx, ref.TagOrDigest)
	if err != nil {
		return err
	}
	if strings.HasPrefix(ref.TagOrDigest, "sha256:") {
		if got := sha256Digest(raw); got != ref.TagOrDigest {
			return fmt.Errorf("oci: manifest digest mismatch: got %s, want %s", got, ref.TagOrDigest)
		}
	}

	var m OCIManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("oci: parsing file manifest %s: %w", ref, err)
	}

	var chunks []Chunk
	for _, desc := range m.Layers {
		if desc.MediaType != MediaTypeFileChunk {
			continue
		}
		idxNum, err := strconv.Atoi(desc.Annotations[AnnotChunkIndex])
		if err != nil || idxNum < 0 {
			return fmt.Errorf("oci: file chunk missing valid %s", AnnotChunkIndex)
		}
		off, err := strconv.ParseInt(desc.Annotations[AnnotChunkOffset], 10, 64)
		if err != nil || off < 0 {
			return fmt.Errorf("oci: file chunk %d missing valid %s", idxNum, AnnotChunkOffset)
		}
		chunks = append(chunks, Chunk{
			Index:  idxNum,
			Offset: off,
			Size:   desc.Size,
			Digest: desc.Digest,
		})
	}
	if len(chunks) == 0 {
		return fmt.Errorf("oci: manifest %s has no %s layers", ref, MediaTypeFileChunk)
	}
	slices.SortFunc(chunks, func(a, b Chunk) int { return a.Index - b.Index })

	var totalSize int64
	for i, ch := range chunks {
		if ch.Index != i || ch.Offset != totalSize || ch.Size <= 0 {
			return fmt.Errorf("oci: non-contiguous file chunk %d (offset=%d, want=%d, size=%d)", ch.Index, ch.Offset, totalSize, ch.Size)
		}
		totalSize += ch.Size
	}
	if annSize := m.Annotations[AnnotFileSize]; annSize != "" {
		if want, err := strconv.ParseInt(annSize, 10, 64); err != nil || want != totalSize {
			return fmt.Errorf("oci: file chunk sum %d != annotated size %q", totalSize, annSize)
		}
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return err
	}
	tmpPath := dstPath + ".oci.tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if err := f.Truncate(totalSize); err != nil {
		f.Close()
		os.Remove(tmpPath)
		return err
	}

	parallel := opts.Parallel
	if parallel <= 0 {
		parallel = defaultParallel
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for _, ch := range chunks {
		g.Go(func() error {
			logf("pulling chunk %d/%d (%d MiB)...", ch.Index+1, len(chunks), (ch.Size+(1<<20)-1)>>20)
			return fetchVerifiedChunkAt(gctx, rc, ch, f)
		})
	}
	if err := g.Wait(); err != nil {
		f.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}

	gotDigest, _, err := sha256File(tmpPath)
	if err != nil {
		os.Remove(tmpPath)
		return err
	}
	if annDig := m.Annotations[AnnotFileSHA256]; annDig != "" && !strings.EqualFold(gotDigest, annDig) {
		os.Remove(tmpPath)
		return fmt.Errorf("oci: assembled file digest mismatch: got %s, want %s", gotDigest, annDig)
	}
	if opts.WantSHA256 != "" {
		want := opts.WantSHA256
		if !strings.HasPrefix(want, "sha256:") {
			want = "sha256:" + want
		}
		if !strings.EqualFold(gotDigest, want) {
			os.Remove(tmpPath)
			return fmt.Errorf("oci: file sha256 mismatch: got %s, want %s", gotDigest, want)
		}
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func hashFileChunks(filePath string, fileSize, chunkSize int64) (fileDigest string, chunks []Chunk, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()

	wholeHash := sha256.New()
	chunkHash := sha256.New()
	buf := make([]byte, 1<<20)

	var (
		off        int64
		chunkStart int64
		chunkIdx   int
	)
	for off < fileSize {
		remChunk := chunkSize - (off - chunkStart)
		n := min(int64(len(buf)), min(remChunk, fileSize-off))
		if _, err := io.ReadFull(f, buf[:n]); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return "", nil, fmt.Errorf("oci: reading %s at %d: %w", filePath, off, err)
		}
		wholeHash.Write(buf[:n])
		chunkHash.Write(buf[:n])
		off += n

		if off-chunkStart == chunkSize || off == fileSize {
			chunks = append(chunks, Chunk{
				Index:  chunkIdx,
				Offset: chunkStart,
				Size:   off - chunkStart,
				Digest: "sha256:" + hex.EncodeToString(chunkHash.Sum(nil)),
			})
			chunkHash.Reset()
			chunkStart = off
			chunkIdx++
		}
	}
	return "sha256:" + hex.EncodeToString(wholeHash.Sum(nil)), chunks, nil
}
