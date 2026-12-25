// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package images3 resolves OStopia VM images directly from an S3 bucket.
// It is separate from [github.com/tailscale/ostopia/image] so callers that only
// need the image metadata types or local resolution do not pull in the AWS SDK.
package images3

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/tailscale/ostopia/image"
)

// S3Client is the subset of *s3.Client used by [ResolveVersion] and
// [ResolveVersionAt].
type S3Client interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

const maxManifestBytes = 1 << 20

// ResolveVersion resolves the image for spec and version from S3 under
// "<spec.ID()>/". Returned Image paths hold S3 object keys.
func ResolveVersion(ctx context.Context, client S3Client, bucket string, spec image.Spec, version image.Version) (*image.Image, error) {
	return ResolveVersionAt(ctx, client, bucket, spec.ID(), version)
}

// ResolveVersionAt resolves the newest valid image matching version under
// s3://bucket/<prefix>/. Returned Image paths hold S3 object keys.
func ResolveVersionAt(ctx context.Context, client S3Client, bucket, prefix string, version image.Version) (*image.Image, error) {
	return image.ResolveVersionFromAt(ctx, &s3Store{client: client, bucket: bucket}, prefix, version)
}

type s3Store struct {
	client S3Client
	bucket string
}

func (s *s3Store) ListDirs(ctx context.Context, parent string) ([]string, error) {
	prefix := strings.Trim(parent, "/") + "/"
	var dirs []string
	var token *string
	for {
		out, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            &s.bucket,
			Prefix:            &prefix,
			Delimiter:         aws.String("/"),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("listing s3://%s/%s: %w", s.bucket, prefix, err)
		}
		for _, cp := range out.CommonPrefixes {
			name := strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), prefix), "/")
			if name != "" {
				dirs = append(dirs, name)
			}
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	return dirs, nil
}

func (s *s3Store) ListFiles(ctx context.Context, dir string) ([]string, error) {
	prefix := strings.Trim(dir, "/") + "/"
	var files []string
	var token *string
	for {
		out, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            &s.bucket,
			Prefix:            &prefix,
			Delimiter:         aws.String("/"),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, err
		}
		for _, obj := range out.Contents {
			rel := strings.TrimPrefix(aws.ToString(obj.Key), prefix)
			if rel != "" && !strings.Contains(rel, "/") {
				files = append(files, rel)
			}
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	return files, nil
}

func (s *s3Store) ReadFile(ctx context.Context, key string) ([]byte, error) {
	res, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.bucket,
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(io.LimitReader(res.Body, maxManifestBytes))
}
