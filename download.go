// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package ostopia

import (
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-compressions/lzip"
	"github.com/tailscale/ostopia/oci"
)

// Compression identifies a decompression step applied after downloading and
// verifying a file.
type Compression string

const (
	CompressNone  Compression = ""
	CompressGzip  Compression = "gzip"
	CompressBzip2 Compression = "bzip2"
	CompressXZ    Compression = "xz"
	CompressLzip  Compression = "lzip"
)

// DownloadSpec describes a cached upstream base image or ISO.
type DownloadSpec struct {
	Dest                  string
	URL                   string
	OCIRef                string // optional chunked OCI file artifact ref (see oci.Client.PushFile)
	S3MirrorName          string
	S3Only                bool
	ManualInstructions    string
	SHA256                string
	SHA512                string
	SHA1                  string
	Decompress            Compression
	S3AlreadyDecompressed bool
}

// Download ensures spec.Dest exists in the local cache, fetching, verifying,
// and decompressing it atomically if needed.
func Download(ctx context.Context, cfg Config, spec DownloadSpec, logf func(string, ...any)) error {
	if _, err := os.Stat(spec.Dest); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(spec.Dest), 0755); err != nil {
		return err
	}

	inBuildkite := os.Getenv("BUILDKITE") == "true"
	useS3 := spec.S3MirrorName != "" && cfg.S3Bucket != "" && (inBuildkite || spec.S3Only)

	if !useS3 && spec.URL == "" && spec.OCIRef == "" {
		if spec.ManualInstructions != "" {
			return fmt.Errorf("%s not found:\n%s", spec.Dest, spec.ManualInstructions)
		}
		return fmt.Errorf("%s not found and no download URL, OCI ref, or S3 mirror configured", spec.Dest)
	}

	tmpRaw := spec.Dest + ".dl.tmp"
	defer os.Remove(tmpRaw)

	decompress := spec.Decompress
	verifyHash := true
	switch {
	case useS3:
		key := path.Join(strings.Trim(cfg.ISOMirrorS3Prefix, "/"), spec.S3MirrorName)
		logf("fetching s3://%s/%s", cfg.S3Bucket, key)
		cli, err := NewS3Client(ctx, cfg.S3Region)
		if err != nil {
			return err
		}
		if err := downloadFromS3(ctx, cli, cfg.S3Bucket, key, tmpRaw); err != nil {
			return err
		}
		if spec.S3AlreadyDecompressed {
			decompress = CompressNone
			verifyHash = false
		}
	case spec.URL != "":
		logf("downloading %s", spec.URL)
		if err := downloadHTTPWithRetries(ctx, spec.URL, tmpRaw, 5); err != nil {
			return err
		}
	case spec.OCIRef != "":
		logf("pulling OCI file mirror %s", spec.OCIRef)
		cli := &oci.Client{}
		if err := cli.PullFile(ctx, spec.OCIRef, tmpRaw, oci.PullFileOptions{
			WantSHA256: spec.SHA256,
			Logf:       logf,
		}); err != nil {
			return err
		}
		verifyHash = false // PullFile already verified WantSHA256 and per-chunk digests
	}

	if verifyHash {
		if spec.SHA256 != "" {
			if err := verifyFileHash(tmpRaw, sha256.New(), spec.SHA256, "sha256"); err != nil {
				return err
			}
		}
		if spec.SHA512 != "" {
			if err := verifyFileHash(tmpRaw, sha512.New(), spec.SHA512, "sha512"); err != nil {
				return err
			}
		}
		if spec.SHA1 != "" {
			if err := verifyFileHash(tmpRaw, sha1.New(), spec.SHA1, "sha1"); err != nil {
				return err
			}
		}
	}

	if decompress == CompressNone {
		return os.Rename(tmpRaw, spec.Dest)
	}

	tmpOut := spec.Dest + ".out.tmp"
	defer os.Remove(tmpOut)
	logf("decompressing (%s) -> %s", decompress, spec.Dest)
	if err := decompressFile(ctx, tmpRaw, tmpOut, decompress); err != nil {
		return err
	}
	return os.Rename(tmpOut, spec.Dest)
}

func downloadFromS3(ctx context.Context, cli *s3.Client, bucket, key, dst string) error {
	res, err := cli.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("getting s3://%s/%s: %w", bucket, key, err)
	}
	defer res.Body.Close()

	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, res.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func downloadHTTPWithRetries(ctx context.Context, url, dst string, attempts int) error {
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		if err := downloadHTTPOnce(ctx, url, dst); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return fmt.Errorf("downloading %s after %d attempts: %w", url, attempts, lastErr)
}

func downloadHTTPOnce(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func verifyFileHash(path string, h hash.Hash, want, algo string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("%s mismatch for %s: got %s, want %s", algo, path, got, want)
	}
	return nil
}

func decompressFile(ctx context.Context, src, dst string, mode Compression) error {
	switch mode {
	case CompressGzip:
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		zr, err := gzip.NewReader(in)
		if err != nil {
			return err
		}
		defer zr.Close()
		return writeStreamToFile(dst, zr)
	case CompressBzip2:
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		return writeStreamToFile(dst, bzip2.NewReader(in))
	case CompressXZ:
		out, err := os.Create(dst)
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "xz", "-dc", src)
		cmd.Stdout = out
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err = cmd.Run()
		closeErr := out.Close()
		if err != nil {
			return fmt.Errorf("xz -dc %s: %w (%s)", src, err, strings.TrimSpace(stderr.String()))
		}
		return closeErr
	case CompressLzip:
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		lr, err := lzip.NewReader(in)
		if err != nil {
			return err
		}
		return writeStreamToFile(dst, lr)
	default:
		return errors.New("unsupported compression: " + string(mode))
	}
}

func writeStreamToFile(dst string, r io.Reader) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
