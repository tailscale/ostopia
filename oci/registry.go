// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package oci

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	mediaTypeOCIManifest = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeOCIIndex    = "application/vnd.oci.image.index.v1+json"

	maxManifestBytes = 16 << 20
	cdnURLCacheTTL   = 4 * time.Minute
)

// ErrNotFound reports that a manifest or blob does not exist in the registry.
var ErrNotFound = errors.New("oci: not found")

// Auth holds optional Basic credentials (such as GITHUB_ACTOR and GITHUB_TOKEN)
// used when exchanging credentials for a registry bearer token.
type Auth struct {
	Username string
	Password string
}

// Client configures HTTP and authentication settings for OCI registry access.
type Client struct {
	// HTTPClient overrides http.DefaultClient when non-nil.
	HTTPClient *http.Client

	// Auth provides optional credentials for push or private repository access.
	// When empty, anonymous bearer authentication is used for public reads.
	Auth Auth

	// InsecureHTTP uses "http" instead of "https" (intended for local tests).
	InsecureHTTP bool
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *Client) scheme() string {
	if c != nil && c.InsecureHTTP {
		return "http"
	}
	return "https"
}

type cachedCDNURL struct {
	url     string
	expires time.Time
}

type repoClient struct {
	hc       *http.Client
	noRedir  *http.Client
	auth     Auth
	base     string // "https://ghcr.io/v2/<repo>"
	baseHost string // "ghcr.io"

	mu     sync.Mutex
	token  string
	cdnURL map[string]cachedCDNURL // digest -> resolved redirect URL
}

func newRepoClient(cli *Client, r Ref) *repoClient {
	hc := cli.httpClient()
	noRedir := *hc
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	var auth Auth
	if cli != nil {
		auth = cli.Auth
	}
	return &repoClient{
		hc:       hc,
		noRedir:  &noRedir,
		auth:     auth,
		base:     cli.scheme() + "://" + r.Registry + "/v2/" + r.Repo,
		baseHost: r.Registry,
		cdnURL:   make(map[string]cachedCDNURL),
	}
}

func (c *repoClient) getToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

func (c *repoClient) setToken(tok string) {
	c.mu.Lock()
	c.token = tok
	c.mu.Unlock()
}

// do executes an HTTP request against the registry, retrying once on HTTP 401
// after completing a Bearer WWW-Authenticate challenge (or upgrading a
// pull-only bearer token when a write returns HTTP 403).
func (c *repoClient) do(ctx context.Context, client *http.Client, makeReq func() (*http.Request, error)) (*http.Response, error) {
	for attempt := range 3 {
		req, err := makeReq()
		if err != nil {
			return nil, err
		}
		tok := c.getToken()
		if tok != "" && req.URL.Host == c.baseHost {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusUnauthorized && attempt < 2 {
			challenge := res.Header.Get("WWW-Authenticate")
			res.Body.Close()
			if err := c.authenticate(ctx, challenge); err != nil {
				return nil, err
			}
			continue
		}
		if res.StatusCode == http.StatusForbidden && attempt == 0 && tok != "" && (req.Method == "POST" || req.Method == "PUT") {
			challenge := res.Header.Get("WWW-Authenticate")
			res.Body.Close()
			if challenge != "" {
				if err := c.authenticate(ctx, challenge); err != nil {
					return nil, err
				}
			} else {
				// Clear a possibly pull-only cached token so the next attempt
				// receives a fresh 401 challenge with the write scope.
				c.setToken("")
			}
			continue
		}
		return res, nil
	}
	return nil, errors.New("oci: authentication failed after retry")
}

// authenticate parses a `Bearer realm="...",service="...",scope="..."`
// challenge and fetches a bearer token (with Basic auth when configured).
func (c *repoClient) authenticate(ctx context.Context, challenge string) error {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("oci: unsupported auth challenge %q", challenge)
	}
	p := parseAuthParams(params)
	if p["realm"] == "" {
		return fmt.Errorf("oci: auth challenge %q has no realm", challenge)
	}
	u, err := url.Parse(p["realm"])
	if err != nil {
		return fmt.Errorf("oci: parsing auth realm: %w", err)
	}
	q := u.Query()
	for _, k := range []string{"service", "scope"} {
		v := p[k]
		// HEAD /blobs/<digest> returns a read-only ":pull" scope challenge;
		// upgrade to ":pull,push" when Basic credentials are configured so the
		// subsequent POST /blobs/uploads/ does not hit 403 with a pull-only JWT.
		if k == "scope" && (c.auth.Username != "" || c.auth.Password != "") && strings.HasSuffix(v, ":pull") {
			v += ",push"
		}
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return err
	}
	if c.auth.Username != "" || c.auth.Password != "" {
		req.SetBasicAuth(c.auth.Username, c.auth.Password)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		if res.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w: token request %s: %s", errDenied, res.Status, strings.TrimSpace(string(b)))
		}
		return fmt.Errorf("oci: token request %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&t); err != nil {
		return fmt.Errorf("oci: decoding token response: %w", err)
	}
	tok := cmp.Or(t.Token, t.AccessToken)
	if tok == "" {
		return errors.New("oci: token response contained no token")
	}
	c.setToken(tok)
	return nil
}

func parseAuthParams(s string) map[string]string {
	out := make(map[string]string)
	for len(s) > 0 {
		s = strings.TrimLeft(s, " ,\t")
		if s == "" {
			break
		}
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		k = strings.TrimSpace(k)
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			v, after, found := strings.Cut(rest, `"`)
			out[k] = v
			if !found {
				break
			}
			s = after
		} else {
			v, after, _ := strings.Cut(rest, ",")
			out[k] = strings.TrimSpace(v)
			s = after
		}
	}
	return out
}

func (c *repoClient) getManifestRaw(ctx context.Context, tagOrDigest string) (raw []byte, mediaType string, err error) {
	accept := mediaTypeOCIIndex + ", " + mediaTypeOCIManifest
	res, err := c.do(ctx, c.hc, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/manifests/"+tagOrDigest, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		return req, nil
	})
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, "", fmt.Errorf("%w: manifest %s", ErrNotFound, tagOrDigest)
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		return nil, "", fmt.Errorf("oci: GET manifest %s: %s: %s", tagOrDigest, res.Status, strings.TrimSpace(string(b)))
	}
	raw, err = io.ReadAll(io.LimitReader(res.Body, maxManifestBytes))
	if err != nil {
		return nil, "", err
	}
	ct := res.Header.Get("Content-Type")
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return raw, ct, nil
}

func (c *repoClient) putManifestRaw(ctx context.Context, tagOrDigest, mediaType string, raw []byte) error {
	res, err := c.do(ctx, c.hc, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "PUT", c.base+"/manifests/"+tagOrDigest, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", mediaType)
		req.ContentLength = int64(len(raw))
		return req, nil
	})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		return fmt.Errorf("oci: PUT manifest %s: %s: %s", tagOrDigest, res.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

var errDenied = errors.New("oci: access denied")

func (c *repoClient) headManifest(ctx context.Context, tagOrDigest string) (bool, error) {
	accept := mediaTypeOCIIndex + ", " + mediaTypeOCIManifest
	res, err := c.do(ctx, c.hc, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "HEAD", c.base+"/manifests/"+tagOrDigest, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		return req, nil
	})
	if err != nil {
		if errors.Is(err, errDenied) {
			return false, nil
		}
		return false, err
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound, http.StatusForbidden:
		return false, nil
	default:
		return false, fmt.Errorf("oci: HEAD manifest %s: %s", tagOrDigest, res.Status)
	}
}

func (c *repoClient) headBlob(ctx context.Context, digest string) (bool, error) {
	res, err := c.do(ctx, c.hc, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, "HEAD", c.base+"/blobs/"+digest, nil)
	})
	if err != nil {
		return false, err
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("oci: HEAD blob %s: %s", digest, res.Status)
	}
}

// putBlob uploads a blob using the standard OCI two-step POST + PUT upload
// protocol. openBody is called per upload attempt so auth retries can rewind.
func (c *repoClient) putBlob(ctx context.Context, digest string, size int64, openBody func() (io.ReadCloser, error)) error {
	exists, err := c.headBlob(ctx, digest)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	// Step 1: initiate upload session.
	initRes, err := c.do(ctx, c.noRedir, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, "POST", c.base+"/blobs/uploads/", nil)
	})
	if err != nil {
		return err
	}
	loc := initRes.Header.Get("Location")
	initBody, _ := io.ReadAll(io.LimitReader(initRes.Body, 1<<10))
	initRes.Body.Close()
	if initRes.StatusCode != http.StatusAccepted {
		return fmt.Errorf("oci: POST blob upload %s: %s: %s", digest, initRes.Status, strings.TrimSpace(string(initBody)))
	}
	if loc == "" {
		return fmt.Errorf("oci: POST blob upload %s returned empty Location", digest)
	}

	baseURL, err := url.Parse(c.base + "/blobs/uploads/")
	if err != nil {
		return err
	}
	locURL, err := url.Parse(loc)
	if err != nil {
		return fmt.Errorf("oci: invalid upload Location %q: %w", loc, err)
	}
	putURL := baseURL.ResolveReference(locURL)
	q := putURL.Query()
	q.Set("digest", digest)
	putURL.RawQuery = q.Encode()

	// Step 2: PUT blob content to the upload location.
	putRes, err := c.do(ctx, c.hc, func() (*http.Request, error) {
		rc, err := openBody()
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "PUT", putURL.String(), rc)
		if err != nil {
			rc.Close()
			return nil, err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = size
		return req, nil
	})
	if err != nil {
		return err
	}
	defer putRes.Body.Close()
	if putRes.StatusCode != http.StatusCreated && putRes.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(putRes.Body, 1<<10))
		return fmt.Errorf("oci: PUT blob %s: %s: %s", digest, putRes.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

func (c *repoClient) getBlob(ctx context.Context, digest string) (io.ReadCloser, error) {
	res, err := c.do(ctx, c.hc, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, "GET", c.base+"/blobs/"+digest, nil)
	})
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusNotFound {
		res.Body.Close()
		return nil, fmt.Errorf("%w: blob %s", ErrNotFound, digest)
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		res.Body.Close()
		return nil, fmt.Errorf("oci: GET blob %s: %s: %s", digest, res.Status, strings.TrimSpace(string(b)))
	}
	return res.Body, nil
}

// getBlobRange fetches exact bytes [off, off+length) from digest using HTTP
// Range. For registries that redirect blobs to a CDN (such as GHCR), it caches
// the resolved CDN URL briefly and re-resolves automatically on 401/403.
func (c *repoClient) getBlobRange(ctx context.Context, digest string, off, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	rangeHdr := fmt.Sprintf("bytes=%d-%d", off, off+length-1)

	// Fast path: try cached CDN URL directly.
	if cdnURL := c.cachedCDN(digest); cdnURL != "" {
		buf, ok, err := c.fetchRangeURL(ctx, cdnURL, rangeHdr, off, length)
		if err != nil {
			return nil, err
		}
		if ok {
			return buf, nil
		}
		c.clearCDN(digest)
	}

	// Slow path: hit the registry blob endpoint without auto-following redirects
	// so we can capture and cache a 307/302 CDN URL cleanly.
	res, err := c.do(ctx, c.noRedir, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/blobs/"+digest, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", rangeHdr)
		return req, nil
	})
	if err != nil {
		return nil, err
	}

	if res.StatusCode == http.StatusTemporaryRedirect || res.StatusCode == http.StatusFound || res.StatusCode == http.StatusMovedPermanently || res.StatusCode == http.StatusSeeOther {
		loc := res.Header.Get("Location")
		res.Body.Close()
		if loc == "" {
			return nil, fmt.Errorf("oci: redirect for blob %s had empty Location", digest)
		}
		baseURL, _ := url.Parse(c.base + "/blobs/" + digest)
		locURL, err := url.Parse(loc)
		if err != nil {
			return nil, err
		}
		resolved := baseURL.ResolveReference(locURL).String()
		c.setCDN(digest, resolved)

		buf, ok, err := c.fetchRangeURL(ctx, resolved, rangeHdr, off, length)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("oci: redirected CDN range read for %s was rejected", digest)
		}
		return buf, nil
	}

	defer res.Body.Close()
	return readRangeResponse(res, digest, off, length)
}

func (c *repoClient) fetchRangeURL(ctx context.Context, rawURL, rangeHdr string, off, length int64) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Range", rangeHdr)
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, false, nil
	}
	buf, err := readRangeResponse(res, rawURL, off, length)
	return buf, err == nil, err
}

func readRangeResponse(res *http.Response, label string, off, length int64) ([]byte, error) {
	switch res.StatusCode {
	case http.StatusPartialContent:
		buf := make([]byte, length)
		if _, err := io.ReadFull(res.Body, buf); err != nil {
			return nil, fmt.Errorf("oci: reading range from %s: %w", label, err)
		}
		return buf, nil
	case http.StatusOK:
		// Some registries ignore Range for small blobs; handle gracefully.
		if off > 0 {
			if _, err := io.CopyN(io.Discard, res.Body, off); err != nil {
				return nil, fmt.Errorf("oci: skipping %d bytes from %s: %w", off, label, err)
			}
		}
		buf := make([]byte, length)
		if _, err := io.ReadFull(res.Body, buf); err != nil {
			return nil, fmt.Errorf("oci: reading full response from %s: %w", label, err)
		}
		return buf, nil
	default:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		return nil, fmt.Errorf("oci: range GET %s: %s: %s", label, res.Status, strings.TrimSpace(string(b)))
	}
}

func (c *repoClient) cachedCDN(digest string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.cdnURL[digest]
	if !ok || time.Now().After(ent.expires) {
		return ""
	}
	return ent.url
}

func (c *repoClient) setCDN(digest, rawURL string) {
	c.mu.Lock()
	c.cdnURL[digest] = cachedCDNURL{url: rawURL, expires: time.Now().Add(cdnURLCacheTTL)}
	c.mu.Unlock()
}

func (c *repoClient) clearCDN(digest string) {
	c.mu.Lock()
	delete(c.cdnURL, digest)
	c.mu.Unlock()
}
