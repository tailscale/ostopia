// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package oci publishes, pulls, and lazily streams OStopia VM images from OCI
// registries (such as ghcr.io) using a minimal Distribution v2 HTTP client.
//
// Each published VM image is an OCI v1.1 manifest whose config is OStopia's
// [image.Manifest] JSON and whose layers consist of optional boot files
// (kernel, kernel.efi, initrd, boot-extents.tar.zst), a flat packed SHA-256
// block-hash index (blockhashes.v1), and fixed-size uncompressed chunks of
// disk.qcow2.
//
// Clients verify every byte fetched: either per-chunk SHA-256 on full pull, or
// per-block SHA-256 against the verified blockhashes layer on HTTP Range reads
// during lazy boot through [github.com/bradfitz/qcow2] and
// [github.com/tailscale/ostopia/bootextents].
package oci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bradfitz/qcow2"
	"github.com/tailscale/ostopia/image"
	"golang.org/x/sync/errgroup"
)

// OCI media types and annotations for OStopia VM images.
const (
	ArtifactTypeVM       = "application/vnd.tailscale.ostopia.vm.v1"
	MediaTypeConfig      = "application/vnd.tailscale.ostopia.manifest.v1+json"
	MediaTypeKernel      = "application/vnd.tailscale.ostopia.kernel.v1"
	MediaTypeEFIKernel   = "application/vnd.tailscale.ostopia.efi-kernel.v1"
	MediaTypeInitrd      = "application/vnd.tailscale.ostopia.initrd.v1"
	MediaTypeBootExtents = "application/vnd.tailscale.ostopia.boot-extents.v1+tar+zstd"
	MediaTypeBlockHashes = "application/vnd.tailscale.ostopia.disk.blockhashes.v1"
	MediaTypeDiskChunk   = "application/vnd.tailscale.ostopia.disk.qcow2.chunk.v1"

	AnnotTitle           = "org.opencontainers.image.title"
	AnnotSource          = "org.opencontainers.image.source"
	AnnotRevision        = "org.opencontainers.image.revision"
	AnnotCreated         = "org.opencontainers.image.created"
	AnnotID              = "com.tailscale.ostopia.id"
	AnnotVersion         = "com.tailscale.ostopia.version"
	AnnotChannel         = "com.tailscale.ostopia.channel"
	AnnotDiskFilename    = "com.tailscale.ostopia.disk.filename"
	AnnotDiskTotalSize   = "com.tailscale.ostopia.disk.total-size"
	AnnotDiskVirtualSize = "com.tailscale.ostopia.disk.virtual-size"
	AnnotDiskSHA256      = "com.tailscale.ostopia.disk.sha256"
	AnnotBlockSize       = "com.tailscale.ostopia.block-size"
	AnnotHashAlg         = "com.tailscale.ostopia.hash-alg"
	AnnotChunkIndex      = "com.tailscale.ostopia.chunk.index"
	AnnotChunkOffset     = "com.tailscale.ostopia.chunk.offset"
	AnnotChunkSize       = "com.tailscale.ostopia.chunk.size"
)

const (
	// DefaultChunkSize is the default physical disk.qcow2 OCI layer chunk size
	// (64 MiB). It must be an exact multiple of the chosen block hash size.
	DefaultChunkSize = 64 << 20

	// DefaultSmallBlockSize is the block-hash granularity (256 KiB) used for
	// disk images up to 2 GiB.
	DefaultSmallBlockSize = 256 << 10

	// DefaultLargeBlockSize is the block-hash granularity (512 KiB) used for
	// disk images larger than 2 GiB.
	DefaultLargeBlockSize = 512 << 10

	smallDiskThreshold = 2 << 30
	defaultParallel    = 6
)

// DefaultBlockSize selects the dynamic block-hash granularity for a physical
// disk.qcow2 file of diskFileSize bytes.
func DefaultBlockSize(diskFileSize int64) int64 {
	if diskFileSize <= smallDiskThreshold {
		return DefaultSmallBlockSize
	}
	return DefaultLargeBlockSize
}

// Descriptor is an OCI content descriptor.
type Descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *Platform         `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Platform identifies the target OS and CPU architecture inside an OCI Index.
type Platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

// OCIManifest is an OCI v1.1 Image Manifest.
type OCIManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// OCIIndex is an OCI v1.1 Image Index (multi-arch manifest list).
type OCIIndex struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Manifests     []Descriptor      `json:"manifests"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// Chunk describes one physical disk.qcow2 slice stored as an OCI layer.
type Chunk struct {
	Index  int
	Offset int64
	Size   int64
	Digest string
}

// Image is an OStopia VM image opened from an OCI registry.
type Image struct {
	Ref            Ref
	ManifestDigest string
	RawManifest    []byte
	OCIManifest    OCIManifest
	Manifest       *image.Manifest

	DiskFile        string
	DiskSize        int64 // physical disk.qcow2 size in bytes
	VirtualDiskSize int64 // logical virtual disk size in bytes (0 if unannotated)
	DiskSHA256      string

	BlockHashes *Descriptor
	BlockSize   int64
	Chunks      []Chunk

	Kernel      *Descriptor
	EFIKernel   *Descriptor
	Initrd      *Descriptor
	BootExtents *Descriptor

	rc *repoClient
}

// PushOptions configures [PushDir].
type PushOptions struct {
	// RepoPrefix is the registry/org prefix (defaults to [DefaultRepoPrefix]).
	RepoPrefix string

	// SourceURL sets the org.opencontainers.image.source annotation (defaults
	// to https://github.com/tailscale/ostopia).
	SourceURL string

	// ChunkSize overrides [DefaultChunkSize] when > 0.
	// It must be a multiple of BlockSize.
	ChunkSize int64

	// BlockSize overrides [DefaultBlockSize] when > 0.
	BlockSize int64

	// Parallel bounds concurrent blob uploads (defaults to 6).
	Parallel int

	// SkipIndex, when true, pushes only the immutable and per-arch tags and
	// does not read or update the multi-arch OCI Image Index tag.
	SkipIndex bool

	// Logf receives optional progress messages.
	Logf func(string, ...any)
}

// PushResult reports the published references and digests from [PushDir].
type PushResult struct {
	Refs           ImageRefs
	ManifestDigest string
	IndexDigest    string
	DiskSize       int64
	VirtualSize    int64
	BlockSize      int64
	NumChunks      int
}

// PushDir publishes a built OStopia version directory (containing manifest.json
// and disk.qcow2 plus optional kernel/initrd/boot-extents.tar.zst) to an OCI
// registry as chunked layers with a verified block-hash index.
func (c *Client) PushDir(ctx context.Context, imgDir string, opts PushOptions) (*PushResult, error) {
	img, err := image.LoadDir(imgDir)
	if err != nil {
		return nil, fmt.Errorf("oci: loading %s: %w", imgDir, err)
	}
	spec := img.Manifest.Spec()
	if !spec.Valid() && img.Manifest.ID != "" {
		if parsed, err := image.ParseSpec(img.Manifest.ID); err == nil {
			spec = parsed
		}
	}
	if !spec.Valid() {
		return nil, fmt.Errorf("oci: manifest in %s has invalid spec %q", imgDir, spec.ID())
	}

	refs, err := RefsForSpec(opts.RepoPrefix, spec, img.Manifest.Version, img.Manifest.Channel)
	if err != nil {
		return nil, err
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	diskStat, err := os.Stat(img.Disk)
	if err != nil {
		return nil, fmt.Errorf("oci: stat disk %s: %w", img.Disk, err)
	}
	diskSize := diskStat.Size()
	if diskSize <= 0 {
		return nil, fmt.Errorf("oci: disk %s is empty", img.Disk)
	}

	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = DefaultBlockSize(diskSize)
	}
	if blockSize <= 0 || chunkSize%blockSize != 0 {
		return nil, fmt.Errorf("oci: chunk size %d must be a positive multiple of block size %d", chunkSize, blockSize)
	}
	parallel := opts.Parallel
	if parallel <= 0 {
		parallel = defaultParallel
	}

	// Inspect virtual size via bradfitz/qcow2 when the disk is QCOW2.
	var virtualSize int64
	if f, err := os.Open(img.Disk); err == nil {
		if q, qerr := qcow2.Open(f); qerr == nil {
			virtualSize = q.Size()
		}
		f.Close()
	}

	logf("computing SHA-256 block hashes (block=%d KiB, chunk=%d MiB) for %s...",
		blockSize>>10, chunkSize>>20, filepath.Base(img.Disk))
	blockHashesRaw, diskSHA256, chunkDigests, err := hashDiskBlocksAndChunks(img.Disk, diskSize, blockSize, chunkSize)
	if err != nil {
		return nil, err
	}

	manifestRaw, err := os.ReadFile(filepath.Join(imgDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	configDigest := sha256Digest(manifestRaw)

	rc := newRepoClient(c, refs.Arch)

	// Upload config blob.
	if err := rc.putBlob(ctx, configDigest, int64(len(manifestRaw)), bytesOpener(manifestRaw)); err != nil {
		return nil, fmt.Errorf("oci: uploading config: %w", err)
	}

	// Build small boot-critical layers first so lazy booters see them at the front.
	var layers []Descriptor
	type fileUpload struct {
		path      string
		mediaType string
		title     string
		digest    string
		size      int64
	}
	var smallFiles []fileUpload
	addOptionalFile := func(p, mediaType string) error {
		if p == "" {
			return nil
		}
		dig, sz, err := sha256File(p)
		if err != nil {
			return err
		}
		smallFiles = append(smallFiles, fileUpload{
			path:      p,
			mediaType: mediaType,
			title:     filepath.Base(p),
			digest:    dig,
			size:      sz,
		})
		return nil
	}
	if err := addOptionalFile(img.Kernel, MediaTypeKernel); err != nil {
		return nil, err
	}
	if err := addOptionalFile(img.EFIKernel, MediaTypeEFIKernel); err != nil {
		return nil, err
	}
	if err := addOptionalFile(img.Initrd, MediaTypeInitrd); err != nil {
		return nil, err
	}
	if err := addOptionalFile(img.BootExtents, MediaTypeBootExtents); err != nil {
		return nil, err
	}

	for _, sf := range smallFiles {
		logf("uploading %s (%d bytes)...", sf.title, sf.size)
		if err := rc.putBlob(ctx, sf.digest, sf.size, fileOpener(sf.path)); err != nil {
			return nil, fmt.Errorf("oci: uploading %s: %w", sf.title, err)
		}
		layers = append(layers, Descriptor{
			MediaType: sf.mediaType,
			Digest:    sf.digest,
			Size:      sf.size,
			Annotations: map[string]string{
				AnnotTitle: sf.title,
			},
		})
	}

	// Upload blockhashes layer.
	bhDigest := sha256Digest(blockHashesRaw)
	logf("uploading blockhashes (%d bytes, %d blocks)...", len(blockHashesRaw), len(blockHashesRaw)/sha256.Size)
	if err := rc.putBlob(ctx, bhDigest, int64(len(blockHashesRaw)), bytesOpener(blockHashesRaw)); err != nil {
		return nil, fmt.Errorf("oci: uploading blockhashes: %w", err)
	}
	layers = append(layers, Descriptor{
		MediaType: MediaTypeBlockHashes,
		Digest:    bhDigest,
		Size:      int64(len(blockHashesRaw)),
		Annotations: map[string]string{
			AnnotTitle:     "disk.qcow2.blockhashes",
			AnnotBlockSize: strconv.FormatInt(blockSize, 10),
			AnnotHashAlg:   "sha256",
		},
	})

	// Upload physical disk.qcow2 chunks in parallel.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for i, ch := range chunkDigests {
		layers = append(layers, Descriptor{
			MediaType: MediaTypeDiskChunk,
			Digest:    ch.Digest,
			Size:      ch.Size,
			Annotations: map[string]string{
				AnnotChunkIndex:  strconv.Itoa(i),
				AnnotChunkOffset: strconv.FormatInt(ch.Offset, 10),
				AnnotChunkSize:   strconv.FormatInt(ch.Size, 10),
			},
		})
		g.Go(func() error {
			logf("uploading chunk %d/%d (%d MiB)...", ch.Index+1, len(chunkDigests), (ch.Size+(1<<20)-1)>>20)
			return rc.putBlob(gctx, ch.Digest, ch.Size, sectionFileOpener(img.Disk, ch.Offset, ch.Size))
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("oci: uploading disk chunks: %w", err)
	}

	sourceURL := opts.SourceURL
	if sourceURL == "" {
		sourceURL = "https://github.com/tailscale/ostopia"
	}
	created := img.Manifest.BuildTime
	if created == "" {
		created = time.Now().UTC().Format(time.RFC3339)
	}
	annots := map[string]string{
		AnnotSource:        sourceURL,
		AnnotRevision:      img.Manifest.GitHash,
		AnnotCreated:       created,
		AnnotID:            spec.ID(),
		AnnotVersion:       img.Manifest.Version,
		AnnotChannel:       string(img.Manifest.Channel),
		AnnotDiskFilename:  img.Manifest.DiskFile,
		AnnotDiskTotalSize: strconv.FormatInt(diskSize, 10),
		AnnotDiskSHA256:    diskSHA256,
	}
	if virtualSize > 0 {
		annots[AnnotDiskVirtualSize] = strconv.FormatInt(virtualSize, 10)
	}

	ociManifest := OCIManifest{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		ArtifactType:  ArtifactTypeVM,
		Config: Descriptor{
			MediaType: MediaTypeConfig,
			Digest:    configDigest,
			Size:      int64(len(manifestRaw)),
		},
		Layers:      layers,
		Annotations: annots,
	}
	ociManifestRaw, err := json.MarshalIndent(ociManifest, "", "  ")
	if err != nil {
		return nil, err
	}
	ociManifestRaw = append(ociManifestRaw, '\n')
	ociManifestDigest := sha256Digest(ociManifestRaw)

	// Push immutable tag first, then mutable per-arch tag.
	if refs.Immutable.TagOrDigest != "" {
		logf("pushing manifest %s", refs.Immutable)
		if err := rc.putManifestRaw(ctx, refs.Immutable.TagOrDigest, mediaTypeOCIManifest, ociManifestRaw); err != nil {
			return nil, err
		}
	}
	logf("pushing manifest %s", refs.Arch)
	if err := rc.putManifestRaw(ctx, refs.Arch.TagOrDigest, mediaTypeOCIManifest, ociManifestRaw); err != nil {
		return nil, err
	}

	var indexDigest string
	if !opts.SkipIndex {
		indexDigest, err = updateMultiArchIndex(ctx, rc, refs.Index, Descriptor{
			MediaType: mediaTypeOCIManifest,
			Digest:    ociManifestDigest,
			Size:      int64(len(ociManifestRaw)),
			Platform: &Platform{
				OS:           spec.OS,
				Architecture: spec.Arch,
			},
			Annotations: map[string]string{
				AnnotID:      spec.ID(),
				AnnotVersion: img.Manifest.Version,
			},
		}, sourceURL, logf)
		if err != nil {
			return nil, err
		}
	}

	return &PushResult{
		Refs:           refs,
		ManifestDigest: ociManifestDigest,
		IndexDigest:    indexDigest,
		DiskSize:       diskSize,
		VirtualSize:    virtualSize,
		BlockSize:      blockSize,
		NumChunks:      len(chunkDigests),
	}, nil
}

// PromoteOptions configures [Client.Promote].
type PromoteOptions struct {
	// RepoPrefix is the registry/org prefix (defaults to [DefaultRepoPrefix]).
	RepoPrefix string

	// SourceURL sets org.opencontainers.image.source on the updated multi-arch
	// index (defaults to https://github.com/tailscale/ostopia).
	SourceURL string

	// SkipIndex, when true, pushes only the immutable and per-arch stable tags
	// without updating the multi-arch OCI Image Index tag.
	SkipIndex bool

	// Logf receives optional progress messages.
	Logf func(string, ...any)
}

// PromoteResult reports the promoted stable references and digests from
// [Client.Promote].
type PromoteResult struct {
	ImageID        string
	SourceRef      Ref
	Refs           ImageRefs
	ManifestDigest string
	IndexDigest    string
	Version        string
}

// Promote promotes the current unstable OCI image for spec to the stable
// channel without re-uploading any disk chunks, kernels, or boot extents.
//
// It fetches the unstable per-arch manifest, rewrites only the small config
// (manifest.json) and OCI manifest annotations to mark channel "stable" and
// drop the "-unstable" version suffix, uploads the new config blob and
// manifest to the stable immutable and per-arch tags, and updates the stable
// multi-arch OCI Image Index.
func (c *Client) Promote(ctx context.Context, spec image.Spec, opts PromoteOptions) (*PromoteResult, error) {
	unstableRefs, err := RefsForSpec(opts.RepoPrefix, spec, "", image.ChannelUnstable)
	if err != nil {
		return nil, err
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	logf("opening unstable image %s", unstableRefs.Arch)
	src, err := c.Open(ctx, unstableRefs.Arch.String(), OpenOptions{Arch: spec.Arch})
	if err != nil {
		return nil, fmt.Errorf("oci: opening unstable %s: %w", unstableRefs.Arch, err)
	}

	stableVersion := strings.TrimSuffix(src.Manifest.Version, image.UnstableVersionSuffix)
	stableRefs, err := RefsForSpec(opts.RepoPrefix, spec, stableVersion, image.ChannelStable)
	if err != nil {
		return nil, err
	}

	// Rewrite only the small manifest.json config blob to reflect the stable
	// channel and version; every layer digest (disk chunks, blockhashes,
	// kernel, boot-extents) stays identical with zero re-uploads.
	m := *src.Manifest
	m.Channel = image.ChannelStable
	m.Version = stableVersion
	cfgRaw, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		return nil, err
	}
	cfgRaw = append(cfgRaw, '\n')
	cfgDigest := sha256Digest(cfgRaw)

	rc := newRepoClient(c, stableRefs.Arch)
	if err := rc.putBlob(ctx, cfgDigest, int64(len(cfgRaw)), bytesOpener(cfgRaw)); err != nil {
		return nil, fmt.Errorf("oci: uploading promoted config: %w", err)
	}

	om := src.OCIManifest
	om.Config = Descriptor{
		MediaType: MediaTypeConfig,
		Digest:    cfgDigest,
		Size:      int64(len(cfgRaw)),
	}
	annots := make(map[string]string, len(src.OCIManifest.Annotations)+2)
	for k, v := range src.OCIManifest.Annotations {
		annots[k] = v
	}
	annots[AnnotChannel] = string(image.ChannelStable)
	annots[AnnotVersion] = stableVersion
	if opts.SourceURL != "" {
		annots[AnnotSource] = opts.SourceURL
	}
	om.Annotations = annots

	omRaw, err := json.MarshalIndent(om, "", "  ")
	if err != nil {
		return nil, err
	}
	omRaw = append(omRaw, '\n')
	omDigest := sha256Digest(omRaw)

	if stableRefs.Immutable.TagOrDigest != "" {
		logf("pushing stable immutable manifest %s", stableRefs.Immutable)
		if err := rc.putManifestRaw(ctx, stableRefs.Immutable.TagOrDigest, mediaTypeOCIManifest, omRaw); err != nil {
			return nil, err
		}
	}
	logf("pushing stable arch manifest %s", stableRefs.Arch)
	if err := rc.putManifestRaw(ctx, stableRefs.Arch.TagOrDigest, mediaTypeOCIManifest, omRaw); err != nil {
		return nil, err
	}

	sourceURL := opts.SourceURL
	if sourceURL == "" {
		sourceURL = annots[AnnotSource]
	}
	if sourceURL == "" {
		sourceURL = "https://github.com/tailscale/ostopia"
	}

	var indexDigest string
	if !opts.SkipIndex {
		indexDigest, err = updateMultiArchIndex(ctx, rc, stableRefs.Index, Descriptor{
			MediaType: mediaTypeOCIManifest,
			Digest:    omDigest,
			Size:      int64(len(omRaw)),
			Platform: &Platform{
				OS:           spec.OS,
				Architecture: spec.Arch,
			},
			Annotations: map[string]string{
				AnnotID:      spec.ID(),
				AnnotVersion: stableVersion,
			},
		}, sourceURL, logf)
		if err != nil {
			return nil, err
		}
	}

	return &PromoteResult{
		ImageID:        spec.ID(),
		SourceRef:      unstableRefs.Arch,
		Refs:           stableRefs,
		ManifestDigest: omDigest,
		IndexDigest:    indexDigest,
		Version:        stableVersion,
	}, nil
}

func updateMultiArchIndex(ctx context.Context, rc *repoClient, indexRef Ref, entry Descriptor, sourceURL string, logf func(string, ...any)) (string, error) {
	var idx OCIIndex
	raw, mt, err := rc.getManifestRaw(ctx, indexRef.TagOrDigest)
	switch {
	case err == nil && (mt == mediaTypeOCIIndex || strings.Contains(string(raw), `"manifests"`)):
		if uerr := json.Unmarshal(raw, &idx); uerr != nil {
			return "", fmt.Errorf("oci: parsing existing index %s: %w", indexRef, uerr)
		}
	case err == nil, errors.Is(err, ErrNotFound):
		// No prior multi-arch index (or it was a single manifest); start fresh.
	default:
		return "", fmt.Errorf("oci: fetching existing index %s: %w", indexRef, err)
	}

	idx.SchemaVersion = 2
	idx.MediaType = mediaTypeOCIIndex
	if idx.Annotations == nil {
		idx.Annotations = make(map[string]string)
	}
	idx.Annotations[AnnotSource] = sourceURL

	replaced := false
	for i, existing := range idx.Manifests {
		if existing.Platform != nil && entry.Platform != nil &&
			existing.Platform.OS == entry.Platform.OS &&
			existing.Platform.Architecture == entry.Platform.Architecture {
			idx.Manifests[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		idx.Manifests = append(idx.Manifests, entry)
	}
	slices.SortFunc(idx.Manifests, func(a, b Descriptor) int {
		ka := platformSortKey(a.Platform)
		kb := platformSortKey(b.Platform)
		return strings.Compare(ka, kb)
	})

	idxRaw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return "", err
	}
	idxRaw = append(idxRaw, '\n')
	logf("updating multi-arch index %s (%d platforms)", indexRef, len(idx.Manifests))
	if err := rc.putManifestRaw(ctx, indexRef.TagOrDigest, mediaTypeOCIIndex, idxRaw); err != nil {
		return "", err
	}
	return sha256Digest(idxRaw), nil
}

func platformSortKey(p *Platform) string {
	if p == nil {
		return ""
	}
	return p.OS + "/" + p.Architecture
}

// OpenOptions configures [Client.Open].
type OpenOptions struct {
	// Arch selects the target architecture when resolving a multi-arch OCI
	// Image Index. When empty, defaults to runtime.GOARCH if present, or the
	// sole entry when the index has only one architecture.
	Arch string
}

// Exists reports whether the OCI manifest or index at refStr exists in the
// registry. Registries such as GHCR return 403 Forbidden (DENIED) on anonymous
// token requests for repositories that have never been published; Exists treats
// both 404 Not Found and 403 Forbidden as absent (false, nil).
func (c *Client) Exists(ctx context.Context, refStr string) (bool, error) {
	ref, err := ParseRef(refStr)
	if err != nil {
		return false, err
	}
	rc := newRepoClient(c, ref)
	return rc.headManifest(ctx, ref.TagOrDigest)
}

// Open fetches and validates an OStopia VM image manifest from refStr.
// If refStr resolves to a multi-arch OCI Image Index, Open selects the
// architecture matching opts.Arch (or host arch / sole entry).
func (c *Client) Open(ctx context.Context, refStr string, opts OpenOptions) (*Image, error) {
	ref, err := ParseRef(refStr)
	if err != nil {
		return nil, err
	}
	rc := newRepoClient(c, ref)

	raw, mt, err := rc.getManifestRaw(ctx, ref.TagOrDigest)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(ref.TagOrDigest, "sha256:") {
		if got := sha256Digest(raw); got != ref.TagOrDigest {
			return nil, fmt.Errorf("oci: manifest digest mismatch: got %s, want %s", got, ref.TagOrDigest)
		}
	}

	// If the ref is an OCI Image Index, select the platform manifest and fetch it.
	if mt == mediaTypeOCIIndex || isIndexJSON(raw) {
		var idx OCIIndex
		if err := json.Unmarshal(raw, &idx); err != nil {
			return nil, fmt.Errorf("oci: parsing index %s: %w", ref, err)
		}
		chosen, err := selectIndexEntry(idx.Manifests, opts.Arch)
		if err != nil {
			return nil, fmt.Errorf("oci: resolving index %s: %w", ref, err)
		}
		raw, mt, err = rc.getManifestRaw(ctx, chosen.Digest)
		if err != nil {
			return nil, err
		}
		if got := sha256Digest(raw); got != chosen.Digest {
			return nil, fmt.Errorf("oci: resolved manifest digest mismatch: got %s, want %s", got, chosen.Digest)
		}
		ref = ref.WithTag(chosen.Digest)
	}
	_ = mt

	var om OCIManifest
	if err := json.Unmarshal(raw, &om); err != nil {
		return nil, fmt.Errorf("oci: parsing manifest %s: %w", ref, err)
	}
	if om.Config.MediaType != MediaTypeConfig {
		return nil, fmt.Errorf("oci: unexpected config mediaType %q (want %q)", om.Config.MediaType, MediaTypeConfig)
	}

	// Fetch and verify config (image.Manifest).
	cfgRaw, err := fetchVerifiedBlob(ctx, rc, om.Config.Digest, om.Config.Size)
	if err != nil {
		return nil, fmt.Errorf("oci: fetching config %s: %w", om.Config.Digest, err)
	}
	var m image.Manifest
	if err := json.Unmarshal(cfgRaw, &m); err != nil {
		return nil, fmt.Errorf("oci: parsing image manifest config: %w", err)
	}

	img := &Image{
		Ref:            ref,
		ManifestDigest: sha256Digest(raw),
		RawManifest:    raw,
		OCIManifest:    om,
		Manifest:       &m,
		DiskFile:       m.DiskFile,
		DiskSHA256:     om.Annotations[AnnotDiskSHA256],
		rc:             rc,
	}
	if img.DiskFile == "" {
		img.DiskFile = "disk.qcow2"
	}
	if vs := om.Annotations[AnnotDiskVirtualSize]; vs != "" {
		if n, err := strconv.ParseInt(vs, 10, 64); err == nil && n > 0 {
			img.VirtualDiskSize = n
		}
	}

	for i := range om.Layers {
		desc := om.Layers[i]
		dcopy := desc
		switch desc.MediaType {
		case MediaTypeKernel:
			img.Kernel = &dcopy
		case MediaTypeEFIKernel:
			img.EFIKernel = &dcopy
		case MediaTypeInitrd:
			img.Initrd = &dcopy
		case MediaTypeBootExtents:
			img.BootExtents = &dcopy
		case MediaTypeBlockHashes:
			bs, err := strconv.ParseInt(desc.Annotations[AnnotBlockSize], 10, 64)
			if err != nil || bs <= 0 {
				return nil, fmt.Errorf("oci: blockhashes layer missing valid %s annotation", AnnotBlockSize)
			}
			if alg := desc.Annotations[AnnotHashAlg]; alg != "" && alg != "sha256" {
				return nil, fmt.Errorf("oci: unsupported block hash algorithm %q", alg)
			}
			img.BlockHashes = &dcopy
			img.BlockSize = bs
		case MediaTypeDiskChunk:
			idxNum, err := strconv.Atoi(desc.Annotations[AnnotChunkIndex])
			if err != nil || idxNum < 0 {
				return nil, fmt.Errorf("oci: disk chunk layer missing valid %s", AnnotChunkIndex)
			}
			off, err := strconv.ParseInt(desc.Annotations[AnnotChunkOffset], 10, 64)
			if err != nil || off < 0 {
				return nil, fmt.Errorf("oci: disk chunk %d missing valid %s", idxNum, AnnotChunkOffset)
			}
			sz := desc.Size
			if s := desc.Annotations[AnnotChunkSize]; s != "" {
				parsed, err := strconv.ParseInt(s, 10, 64)
				if err != nil || parsed != desc.Size {
					return nil, fmt.Errorf("oci: disk chunk %d size annotation %q != descriptor size %d", idxNum, s, desc.Size)
				}
				sz = parsed
			}
			img.Chunks = append(img.Chunks, Chunk{
				Index:  idxNum,
				Offset: off,
				Size:   sz,
				Digest: desc.Digest,
			})
		}
	}

	if len(img.Chunks) == 0 {
		return nil, errors.New("oci: manifest has no disk chunk layers")
	}
	slices.SortFunc(img.Chunks, func(a, b Chunk) int {
		return a.Index - b.Index
	})
	var expectedOff int64
	for i, ch := range img.Chunks {
		if ch.Index != i || ch.Offset != expectedOff || ch.Size <= 0 {
			return nil, fmt.Errorf("oci: non-contiguous disk chunk %d (offset=%d, want=%d, size=%d)", ch.Index, ch.Offset, expectedOff, ch.Size)
		}
		if img.BlockSize > 0 && i < len(img.Chunks)-1 && ch.Size%img.BlockSize != 0 {
			return nil, fmt.Errorf("oci: chunk %d size %d is not a multiple of block size %d", ch.Index, ch.Size, img.BlockSize)
		}
		expectedOff += ch.Size
	}
	img.DiskSize = expectedOff

	if ts := om.Annotations[AnnotDiskTotalSize]; ts != "" {
		if want, err := strconv.ParseInt(ts, 10, 64); err != nil || want != img.DiskSize {
			return nil, fmt.Errorf("oci: disk chunk sum %d != annotated total size %q", img.DiskSize, ts)
		}
	}
	if img.BlockHashes != nil {
		wantBlocks := (img.DiskSize + img.BlockSize - 1) / img.BlockSize
		if img.BlockHashes.Size != wantBlocks*sha256.Size {
			return nil, fmt.Errorf("oci: blockhashes size %d != want %d (%d blocks)", img.BlockHashes.Size, wantBlocks*sha256.Size, wantBlocks)
		}
	}

	return img, nil
}

func isIndexJSON(raw []byte) bool {
	var probe struct {
		MediaType string       `json:"mediaType"`
		Manifests []Descriptor `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	return probe.MediaType == mediaTypeOCIIndex || len(probe.Manifests) > 0
}

func selectIndexEntry(entries []Descriptor, wantArch string) (Descriptor, error) {
	if len(entries) == 0 {
		return Descriptor{}, errors.New("index contains no manifests")
	}
	if wantArch == "" {
		if len(entries) == 1 {
			return entries[0], nil
		}
		wantArch = runtime.GOARCH
	}
	for _, e := range entries {
		if e.Platform != nil && e.Platform.Architecture == wantArch {
			return e, nil
		}
	}
	var avail []string
	for _, e := range entries {
		if e.Platform != nil {
			avail = append(avail, e.Platform.OS+"/"+e.Platform.Architecture)
		}
	}
	return Descriptor{}, fmt.Errorf("no manifest for arch %q (available: %s)", wantArch, strings.Join(avail, ", "))
}

// PullOptions configures [Image.PullToDir].
type PullOptions struct {
	// Parallel bounds concurrent chunk downloads (defaults to 6).
	Parallel int

	// Logf receives optional progress messages.
	Logf func(string, ...any)
}

// PullToDir downloads and verifies every artifact of img into dstDir, writing
// manifest.json last so partial pulls are never mistaken for complete images.
func (img *Image) PullToDir(ctx context.Context, dstDir string, opts PullOptions) (*image.Image, error) {
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return nil, err
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	parallel := opts.Parallel
	if parallel <= 0 {
		parallel = defaultParallel
	}

	// Download small boot files first.
	pullSmall := func(desc *Descriptor, fallbackName string) error {
		if desc == nil {
			return nil
		}
		name := desc.Annotations[AnnotTitle]
		if name == "" {
			name = fallbackName
		}
		logf("pulling %s (%d bytes)...", name, desc.Size)
		dst := filepath.Join(dstDir, filepath.Base(name))
		return fetchVerifiedBlobToFile(ctx, img.rc, desc.Digest, desc.Size, dst)
	}
	if err := pullSmall(img.Kernel, img.Manifest.KernelFile); err != nil {
		return nil, err
	}
	if err := pullSmall(img.EFIKernel, img.Manifest.EFIKernelFile); err != nil {
		return nil, err
	}
	if err := pullSmall(img.Initrd, img.Manifest.InitrdFile); err != nil {
		return nil, err
	}
	if err := pullSmall(img.BootExtents, img.Manifest.BootExtentsFile); err != nil {
		return nil, err
	}

	// Allocate target disk file and download chunks in parallel, verifying each
	// chunk's SHA-256 before writing.
	diskPath := filepath.Join(dstDir, filepath.Base(img.DiskFile))
	tmpDisk := diskPath + ".pull.tmp"
	f, err := os.OpenFile(tmpDisk, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(img.DiskSize); err != nil {
		f.Close()
		os.Remove(tmpDisk)
		return nil, err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallel)
	for _, ch := range img.Chunks {
		g.Go(func() error {
			logf("pulling chunk %d/%d (%d MiB)...", ch.Index+1, len(img.Chunks), (ch.Size+(1<<20)-1)>>20)
			if err := fetchVerifiedChunkAt(gctx, img.rc, ch, f); err != nil {
				return err
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		f.Close()
		os.Remove(tmpDisk)
		return nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmpDisk)
		return nil, err
	}

	if img.DiskSHA256 != "" {
		got, _, err := sha256File(tmpDisk)
		if err != nil {
			os.Remove(tmpDisk)
			return nil, err
		}
		if got != img.DiskSHA256 {
			os.Remove(tmpDisk)
			return nil, fmt.Errorf("oci: assembled %s digest mismatch: got %s, want %s", img.DiskFile, got, img.DiskSHA256)
		}
	}
	if err := os.Rename(tmpDisk, diskPath); err != nil {
		os.Remove(tmpDisk)
		return nil, err
	}

	// Write manifest.json last as the completion marker.
	if err := img.Manifest.WriteFile(filepath.Join(dstDir, "manifest.json")); err != nil {
		return nil, err
	}
	return image.LoadDir(dstDir)
}

func hashDiskBlocksAndChunks(diskPath string, diskSize, blockSize, chunkSize int64) (blockHashes []byte, diskDigest string, chunks []Chunk, err error) {
	f, err := os.Open(diskPath)
	if err != nil {
		return nil, "", nil, err
	}
	defer f.Close()

	numBlocks := (diskSize + blockSize - 1) / blockSize
	blockHashes = make([]byte, 0, numBlocks*sha256.Size)
	wholeHash := sha256.New()
	chunkHash := sha256.New()
	buf := make([]byte, blockSize)

	var (
		off        int64
		chunkStart int64
		chunkIdx   int
	)
	for off < diskSize {
		n := min(blockSize, diskSize-off)
		block := buf[:n]
		if _, err := io.ReadFull(f, block); err != nil {
			return nil, "", nil, fmt.Errorf("oci: reading disk at %d: %w", off, err)
		}
		sum := sha256.Sum256(block)
		blockHashes = append(blockHashes, sum[:]...)
		wholeHash.Write(block)
		chunkHash.Write(block)
		off += n

		if off-chunkStart == chunkSize || off == diskSize {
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
	return blockHashes, "sha256:" + hex.EncodeToString(wholeHash.Sum(nil)), chunks, nil
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sha256File(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}

func bytesOpener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
}

func fileOpener(p string) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		return os.Open(p)
	}
}

func sectionFileOpener(p string, off, size int64) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		return &sectionReadCloser{
			SectionReader: io.NewSectionReader(f, off, size),
			Closer:        f,
		}, nil
	}
}

type sectionReadCloser struct {
	*io.SectionReader
	io.Closer
}

func fetchVerifiedBlob(ctx context.Context, rc *repoClient, digest string, wantSize int64) ([]byte, error) {
	body, err := rc.getBlob(ctx, digest)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, wantSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != wantSize {
		return nil, fmt.Errorf("blob %s size %d != want %d", digest, len(data), wantSize)
	}
	if got := sha256Digest(data); got != digest {
		return nil, fmt.Errorf("blob digest mismatch: got %s, want %s", got, digest)
	}
	return data, nil
}

func fetchVerifiedBlobToFile(ctx context.Context, rc *repoClient, digest string, wantSize int64, dst string) error {
	return fetchVerifiedBlobToFileProgress(ctx, rc, digest, wantSize, dst, nil)
}

func fetchVerifiedBlobToFileProgress(ctx context.Context, rc *repoClient, digest string, wantSize int64, dst string, onBytes func(done int64)) error {
	body, err := rc.getBlob(ctx, digest)
	if err != nil {
		return err
	}
	defer body.Close()
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	var w io.Writer = io.MultiWriter(f, h)
	if onBytes != nil {
		w = &progressWriter{w: w, onBytes: onBytes}
	}
	n, err := io.Copy(w, io.LimitReader(body, wantSize+1))
	closeErr := f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if closeErr != nil {
		os.Remove(tmp)
		return closeErr
	}
	if n != wantSize {
		os.Remove(tmp)
		return fmt.Errorf("oci: blob %s size %d != want %d", digest, n, wantSize)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		os.Remove(tmp)
		return fmt.Errorf("oci: blob digest mismatch: got %s, want %s", got, digest)
	}
	return os.Rename(tmp, dst)
}

type progressWriter struct {
	w       io.Writer
	n       int64
	onBytes func(done int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if n > 0 {
		p.n += int64(n)
		p.onBytes(p.n)
	}
	return n, err
}

func fetchVerifiedChunkAt(ctx context.Context, rc *repoClient, ch Chunk, dst *os.File) error {
	body, err := rc.getBlob(ctx, ch.Digest)
	if err != nil {
		return err
	}
	defer body.Close()

	h := sha256.New()
	buf := make([]byte, 1<<20)
	var written int64
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if written+int64(n) > ch.Size {
				return fmt.Errorf("oci: chunk %d exceeded expected size %d", ch.Index, ch.Size)
			}
			h.Write(buf[:n])
			if _, werr := dst.WriteAt(buf[:n], ch.Offset+written); werr != nil {
				return werr
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if written != ch.Size {
		return fmt.Errorf("oci: chunk %d short read: got %d, want %d", ch.Index, written, ch.Size)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != ch.Digest {
		return fmt.Errorf("oci: chunk %d digest mismatch: got %s, want %s", ch.Index, got, ch.Digest)
	}
	return nil
}
