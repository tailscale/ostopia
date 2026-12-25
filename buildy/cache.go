// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package buildy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Cache is the interface for remote artifact storage backends.
//
// ResolveHash checks only metadata (such as S3 HeadObject) without downloading
// the artifact, allowing Phase 1 to resolve the entire DAG cheaply.
// Materialize downloads the cached artifact lazily only when a downstream
// target needs to build.
type Cache interface {
	// ResolveHash returns the cached output hash for inputHash without
	// downloading the artifact. It returns ("", nil) on a cache miss.
	ResolveHash(ctx context.Context, inputHash, channel string) (outputHash string, err error)

	// Materialize downloads or pulls the cached artifact locally.
	Materialize(ctx context.Context, inputHash, channel string, out io.Writer) error

	// Store uploads the local artifact along with its output hash metadata.
	Store(ctx context.Context, inputHash, outputHash, channel string, out io.Writer) error

	// InjectVars populates cache-specific parameters (such as CACHE_FROM and
	// CACHE_TO for docker buildx) into vars.
	InjectVars(vars map[string]string, useCache, pushCache bool, channel string)

	// Describe returns metadata describing this cache for graph inspection.
	Describe() map[string]string
}

// S3API is the subset of *s3.Client used by buildy's S3 and ECR caches.
type S3API interface {
	HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

var (
	defaultS3Mu      sync.Mutex
	defaultS3Clients = map[string]*s3.Client{}
)

func getS3Client(ctx context.Context, region string) (*s3.Client, error) {
	if region == "" {
		region = "us-east-1"
	}
	defaultS3Mu.Lock()
	defer defaultS3Mu.Unlock()
	if c, ok := defaultS3Clients[region]; ok {
		return c, nil
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}
	c := s3.NewFromConfig(cfg)
	defaultS3Clients[region] = c
	return c, nil
}

// NoCache returns a no-op Cache backend.
func NoCache() Cache { return noCache{} }

type noCache struct{}

func (noCache) ResolveHash(context.Context, string, string) (string, error) { return "", nil }
func (noCache) Materialize(context.Context, string, string, io.Writer) error {
	return nil
}
func (noCache) Store(context.Context, string, string, string, io.Writer) error {
	return nil
}
func (noCache) InjectVars(map[string]string, bool, bool, string) {}
func (noCache) Describe() map[string]string                      { return map[string]string{"type": "none"} }

// S3CacheConfig configures an S3-backed file cache.
type S3CacheConfig struct {
	Bucket    string // S3 bucket name
	Region    string // AWS region (defaults to us-east-1)
	KeyPrefix string // key prefix, e.g. "cache/component-nix"
	KeySuffix string // optional suffix, e.g. ".sqfs"
	LocalFile string // local file path to store and materialize
	KMSKeyID  string // optional KMS key ARN for SSE-KMS
	Client    S3API  // optional injected S3 client (for tests)
}

type s3Cache struct {
	cfg S3CacheConfig
}

// NewS3Cache returns a Cache that stores a single file in S3 with its output
// hash in x-amz-meta-output-hash.
func NewS3Cache(cfg S3CacheConfig) Cache {
	return &s3Cache{cfg: cfg}
}

func (c *s3Cache) s3Key(inputHash, channel string) string {
	prefix := c.cfg.KeyPrefix
	if channel == "unstable" {
		prefix = "unstable-" + prefix
	}
	return fmt.Sprintf("%s-%s%s", prefix, inputHash, c.cfg.KeySuffix)
}

func (c *s3Cache) client(ctx context.Context) (S3API, error) {
	if c.cfg.Client != nil {
		return c.cfg.Client, nil
	}
	return getS3Client(ctx, c.cfg.Region)
}

func (c *s3Cache) readChannels(channel string) []string {
	if channel == "unstable" {
		return []string{"unstable", "stable"}
	}
	return []string{channel}
}

func (c *s3Cache) ResolveHash(ctx context.Context, inputHash, channel string) (string, error) {
	if c.cfg.Bucket == "" {
		return "", nil
	}
	cli, err := c.client(ctx)
	if err != nil {
		return "", err
	}
	for _, ch := range c.readChannels(channel) {
		out, err := cli.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(c.cfg.Bucket),
			Key:    aws.String(c.s3Key(inputHash, ch)),
		})
		if err == nil {
			if h := strings.TrimSpace(out.Metadata["output-hash"]); h != "" {
				return h, nil
			}
		}
	}
	return "", nil
}

func (c *s3Cache) Materialize(ctx context.Context, inputHash, channel string, out io.Writer) error {
	cli, err := c.client(ctx)
	if err != nil {
		return err
	}
	var res *s3.GetObjectOutput
	var hitKey string
	var lastErr error
	for _, ch := range c.readChannels(channel) {
		key := c.s3Key(inputHash, ch)
		res, err = cli.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(c.cfg.Bucket),
			Key:    aws.String(key),
		})
		if err == nil {
			hitKey = key
			break
		}
		lastErr = fmt.Errorf("getting s3://%s/%s: %w", c.cfg.Bucket, key, err)
	}
	if res == nil {
		return lastErr
	}
	defer res.Body.Close()
	fmt.Fprintf(out, "s3cache: downloading s3://%s/%s -> %s\n", c.cfg.Bucket, hitKey, c.cfg.LocalFile)

	if err := os.MkdirAll(filepath.Dir(c.cfg.LocalFile), 0755); err != nil {
		return err
	}
	tmp := c.cfg.LocalFile + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, res.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, c.cfg.LocalFile)
}

func (c *s3Cache) Store(ctx context.Context, inputHash, outputHash, channel string, out io.Writer) error {
	if c.cfg.Bucket == "" {
		return nil
	}
	cli, err := c.client(ctx)
	if err != nil {
		return err
	}
	f, err := os.Open(c.cfg.LocalFile)
	if err != nil {
		return err
	}
	defer f.Close()

	key := c.s3Key(inputHash, channel)
	fmt.Fprintf(out, "s3cache: uploading %s -> s3://%s/%s\n", c.cfg.LocalFile, c.cfg.Bucket, key)
	in := &s3.PutObjectInput{
		Bucket:   aws.String(c.cfg.Bucket),
		Key:      aws.String(key),
		Body:     f,
		Metadata: map[string]string{"output-hash": outputHash},
	}
	if c.cfg.KMSKeyID != "" {
		in.ServerSideEncryption = s3types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(c.cfg.KMSKeyID)
	}
	_, err = cli.PutObject(ctx, in)
	return err
}

func (c *s3Cache) InjectVars(map[string]string, bool, bool, string) {}

func (c *s3Cache) Describe() map[string]string {
	return map[string]string{
		"type":       "s3",
		"s3_bucket":  c.cfg.Bucket,
		"key_prefix": c.cfg.KeyPrefix,
		"local_file": c.cfg.LocalFile,
	}
}

// ECRCacheConfig configures an ECR Docker image cache backed by an S3 metadata
// index so Phase 1 can resolve output hashes without pulling images.
type ECRCacheConfig struct {
	ECRRepo    string // e.g. "060236661206.dkr.ecr.us-east-1.amazonaws.com/ubuntu-firecracker"
	AWSRegion  string // defaults to us-east-1
	LocalImage string // local Docker image tag, e.g. "component-ghrunner:latest"
	TagPrefix  string // ECR tag prefix, e.g. "component-ghrunner"
	S3Bucket   string // optional S3 bucket for metadata index; if empty, checks ECR directly
	S3KMSKeyID string // optional KMS key ARN for S3 index writes
	S3Client   S3API  // optional injected S3 client (for tests)
}

type ecrCache struct {
	cfg ECRCacheConfig
}

// NewECRCache returns a Cache that stores Docker images in ECR.
func NewECRCache(cfg ECRCacheConfig) Cache {
	return &ecrCache{cfg: cfg}
}

func (c *ecrCache) ecrTag(inputHash, channel string) string {
	prefix := c.cfg.TagPrefix
	if channel == "unstable" {
		prefix = "unstable-" + prefix
	}
	return fmt.Sprintf("%s:%s-%s", c.cfg.ECRRepo, prefix, inputHash)
}

func (c *ecrCache) s3IndexKey(inputHash, channel string) string {
	prefix := c.cfg.TagPrefix
	if channel == "unstable" {
		prefix = "unstable-" + prefix
	}
	return fmt.Sprintf("cache-index/%s-%s.json", prefix, inputHash)
}

func (c *ecrCache) s3Client(ctx context.Context) (S3API, error) {
	if c.cfg.S3Client != nil {
		return c.cfg.S3Client, nil
	}
	return getS3Client(ctx, c.cfg.AWSRegion)
}

func (c *ecrCache) readChannels(channel string) []string {
	if channel == "unstable" {
		return []string{"unstable", "stable"}
	}
	return []string{channel}
}

func (c *ecrCache) ResolveHash(ctx context.Context, inputHash, channel string) (string, error) {
	if c.cfg.ECRRepo == "" {
		return "", nil
	}
	channels := c.readChannels(channel)
	if c.cfg.S3Bucket != "" {
		cli, err := c.s3Client(ctx)
		if err != nil {
			return "", err
		}
		for _, ch := range channels {
			out, err := cli.HeadObject(ctx, &s3.HeadObjectInput{
				Bucket: aws.String(c.cfg.S3Bucket),
				Key:    aws.String(c.s3IndexKey(inputHash, ch)),
			})
			if err == nil {
				if h := strings.TrimSpace(out.Metadata["output-hash"]); h != "" {
					return h, nil
				}
			}
		}
	}
	// Fall back to checking the ECR manifest digest directly (still metadata-only)
	// so existing ECR tags pushed before an S3 index existed still hit cache.
	if err := ensureECRLogin(ctx, c.cfg.ECRRepo, c.cfg.AWSRegion); err != nil {
		return "", nil
	}
	for _, ch := range channels {
		tag := c.ecrTag(inputHash, ch)
		out, err := exec.CommandContext(ctx, "docker", "manifest", "inspect", tag).Output()
		if err != nil || len(out) == 0 {
			continue
		}
		var m struct {
			Config struct {
				Digest string `json:"digest"`
			} `json:"config"`
		}
		if err := json.Unmarshal(out, &m); err == nil && m.Config.Digest != "" {
			return strings.TrimPrefix(m.Config.Digest, "sha256:"), nil
		}
	}
	return "", nil
}

func (c *ecrCache) Materialize(ctx context.Context, inputHash, channel string, out io.Writer) error {
	if err := ensureECRLogin(ctx, c.cfg.ECRRepo, c.cfg.AWSRegion); err != nil {
		return err
	}
	var pulledTag string
	var lastErr error
	for _, ch := range c.readChannels(channel) {
		tag := c.ecrTag(inputHash, ch)
		pull := exec.CommandContext(ctx, "docker", "pull", tag)
		pull.Stdout = out
		pull.Stderr = out
		if err := pull.Run(); err == nil {
			pulledTag = tag
			break
		} else {
			lastErr = fmt.Errorf("docker pull %s: %w", tag, err)
		}
	}
	if pulledTag == "" {
		return lastErr
	}
	tagCmd := exec.CommandContext(ctx, "docker", "tag", pulledTag, c.cfg.LocalImage)
	tagCmd.Stdout = out
	tagCmd.Stderr = out
	return tagCmd.Run()
}

func (c *ecrCache) Store(ctx context.Context, inputHash, outputHash, channel string, out io.Writer) error {
	if c.cfg.ECRRepo == "" {
		return nil
	}
	if err := ensureECRLogin(ctx, c.cfg.ECRRepo, c.cfg.AWSRegion); err != nil {
		return err
	}
	tag := c.ecrTag(inputHash, channel)
	tagCmd := exec.CommandContext(ctx, "docker", "tag", c.cfg.LocalImage, tag)
	tagCmd.Stdout = out
	tagCmd.Stderr = out
	if err := tagCmd.Run(); err != nil {
		return fmt.Errorf("docker tag: %w", err)
	}
	pushCmd := exec.CommandContext(ctx, "docker", "push", tag)
	pushCmd.Stdout = out
	pushCmd.Stderr = out
	if err := pushCmd.Run(); err != nil {
		return fmt.Errorf("docker push %s: %w", tag, err)
	}
	if c.cfg.S3Bucket != "" {
		cli, err := c.s3Client(ctx)
		if err != nil {
			return err
		}
		meta, _ := json.Marshal(map[string]string{
			"ecr_tag":     tag,
			"output_hash": outputHash,
		})
		in := &s3.PutObjectInput{
			Bucket:      aws.String(c.cfg.S3Bucket),
			Key:         aws.String(c.s3IndexKey(inputHash, channel)),
			Body:        bytes.NewReader(meta),
			ContentType: aws.String("application/json"),
			Metadata:    map[string]string{"output-hash": outputHash},
		}
		if c.cfg.S3KMSKeyID != "" {
			in.ServerSideEncryption = s3types.ServerSideEncryptionAwsKms
			in.SSEKMSKeyId = aws.String(c.cfg.S3KMSKeyID)
		}
		if _, err := cli.PutObject(ctx, in); err != nil {
			return fmt.Errorf("writing S3 cache index: %w", err)
		}
	}
	return nil
}

func (c *ecrCache) InjectVars(map[string]string, bool, bool, string) {}

func (c *ecrCache) Describe() map[string]string {
	return map[string]string{
		"type":        "ecr",
		"ecr_repo":    c.cfg.ECRRepo,
		"tag_prefix":  c.cfg.TagPrefix,
		"local_image": c.cfg.LocalImage,
		"s3_bucket":   c.cfg.S3Bucket,
	}
}

// DockerBuildxCacheConfig configures registry layer caching for docker buildx.
type DockerBuildxCacheConfig struct {
	ECRRepo   string
	AWSRegion string
	CacheTag  string // defaults to "buildcache" (prefixed with "unstable-" on unstable channel)
}

type buildxCache struct {
	cfg DockerBuildxCacheConfig
}

// NewDockerBuildxCache returns a Cache that injects CACHE_FROM and CACHE_TO
// arguments for docker buildx builds.
func NewDockerBuildxCache(cfg DockerBuildxCacheConfig) Cache {
	return &buildxCache{cfg: cfg}
}

func (c *buildxCache) ResolveHash(context.Context, string, string) (string, error) { return "", nil }
func (c *buildxCache) Materialize(context.Context, string, string, io.Writer) error {
	return nil
}
func (c *buildxCache) Store(context.Context, string, string, string, io.Writer) error {
	return nil
}

func (c *buildxCache) InjectVars(vars map[string]string, useCache, pushCache bool, channel string) {
	if c.cfg.ECRRepo == "" || !useCache {
		return
	}
	stableTag := c.cfg.CacheTag
	if stableTag == "" {
		stableTag = "buildcache"
	}
	stableRef := c.cfg.ECRRepo + ":" + stableTag
	if channel == "unstable" {
		unstableRef := c.cfg.ECRRepo + ":unstable-" + stableTag
		// Unstable builds read from unstable first and fall back to stable,
		// while writing only to unstable so branches never poison main's cache.
		vars["CACHE_FROM"] = "--cache-from=type=registry,ref=" + unstableRef + "\n--cache-from=type=registry,ref=" + stableRef
		if pushCache {
			vars["CACHE_TO"] = "--cache-to=type=registry,ref=" + unstableRef + ",mode=max"
		}
		return
	}
	vars["CACHE_FROM"] = "--cache-from=type=registry,ref=" + stableRef
	if pushCache {
		vars["CACHE_TO"] = "--cache-to=type=registry,ref=" + stableRef + ",mode=max"
	}
}

// CacheFromArgs splits the newline-delimited CACHE_FROM entries from CacheVars
// into individual CLI arguments for docker buildx build.
func CacheFromArgs(vars map[string]string) []string {
	v := strings.TrimSpace(vars["CACHE_FROM"])
	if v == "" {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(v, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (c *buildxCache) Describe() map[string]string {
	return map[string]string{
		"type":     "docker-buildx",
		"ecr_repo": c.cfg.ECRRepo,
	}
}

var (
	ecrLoginMu  sync.Mutex
	ecrLoggedIn = map[string]bool{}
)

// EnsureECRLogin authenticates Docker against the ECR registry host once per
// process.
func EnsureECRLogin(ctx context.Context, ecrRepo, region string) error {
	return ensureECRLogin(ctx, ecrRepo, region)
}

func ensureECRLogin(ctx context.Context, ecrRepo, region string) error {
	if ecrRepo == "" {
		return nil
	}
	registry := strings.SplitN(ecrRepo, "/", 2)[0]
	if region == "" {
		region = "us-east-1"
	}
	ecrLoginMu.Lock()
	defer ecrLoginMu.Unlock()
	if ecrLoggedIn[registry] {
		return nil
	}
	pwCmd := exec.CommandContext(ctx, "aws", "ecr", "get-login-password", "--region", region)
	pw, err := pwCmd.Output()
	if err != nil {
		return fmt.Errorf("aws ecr get-login-password: %w", err)
	}
	loginCmd := exec.CommandContext(ctx, "docker", "login", "--username", "AWS", "--password-stdin", registry)
	loginCmd.Stdin = bytes.NewReader(pw)
	if out, err := loginCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker login %s: %w\n%s", registry, err, out)
	}
	ecrLoggedIn[registry] = true
	return nil
}
