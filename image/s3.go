// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package image

import (
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"tailscale.com/util/set"
)

// S3Client is the subset of *s3.Client used by [ResolveVersionS3].
type S3Client interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

const maxManifestBytes = 1 << 20

// ResolveVersionS3 resolves the image for spec and version from S3 under
// "<spec.ID()>/".
func ResolveVersionS3(ctx context.Context, client S3Client, bucket string, spec Spec, version Version) (*Image, error) {
	return ResolveVersionS3At(ctx, client, bucket, spec.ID(), version)
}

// ResolveVersionS3At resolves the newest valid image matching version under
// s3://bucket/<prefix>/. Returned Image paths hold S3 object keys.
func ResolveVersionS3At(ctx context.Context, client S3Client, bucket, prefix string, version Version) (*Image, error) {
	if _, ok := ParseVersion(string(version)); !ok {
		return nil, fmt.Errorf("invalid image version %q", version)
	}
	wantChannel, wantDir := version.channel(), version.dirName()

	parent := strings.Trim(prefix, "/") + "/"
	var dirs []string
	if wantDir != "" {
		dirs = []string{wantDir}
	} else {
		var token *string
		for {
			out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
				Bucket:            &bucket,
				Prefix:            &parent,
				Delimiter:         aws.String("/"),
				ContinuationToken: token,
			})
			if err != nil {
				return nil, fmt.Errorf("listing s3://%s/%s: %w", bucket, parent, err)
			}
			for _, cp := range out.CommonPrefixes {
				name := strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), parent), "/")
				if name == "" || channelOfName(name) != wantChannel {
					continue
				}
				dirs = append(dirs, name)
			}
			if !aws.ToBool(out.IsTruncated) {
				break
			}
			token = out.NextContinuationToken
		}
		slices.SortFunc(dirs, func(a, b string) int {
			return strings.Compare(b, a)
		})
	}

	for _, dir := range dirs {
		img, err := loadS3Dir(ctx, client, bucket, parent+dir, dir)
		if err != nil || channelOf(dir, img.Manifest) != wantChannel {
			continue
		}
		return img, nil
	}

	return nil, fmt.Errorf("%w: no valid image in s3://%s/%s for version %q", ErrImageNotFound, bucket, parent, version)
}

func loadS3Dir(ctx context.Context, client S3Client, bucket, dirKey, name string) (*Image, error) {
	prefix := dirKey + "/"
	files := make(set.Set[string])
	var token *string
	for {
		out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            &bucket,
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
				files.Add(rel)
			}
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	if !files.Contains("manifest.json") {
		return nil, fmt.Errorf("%s: manifest.json missing", dirKey)
	}
	res, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &bucket,
		Key:    aws.String(prefix + "manifest.json"),
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	manifestBytes, err := io.ReadAll(io.LimitReader(res.Body, maxManifestBytes))
	if err != nil {
		return nil, err
	}
	return loadImage(dirKey, name, manifestBytes, files.Contains, path.Join)
}
