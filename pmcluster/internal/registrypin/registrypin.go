// Package registrypin resolves a Docker image tag to its registry digest via
// the Docker Registry v2 HTTP API and builds the pinned reference
// repo:tag@sha256:<digest>.
//
// It handles anonymous pulls and Bearer-token auth (with stored registry
// credentials supplied through the Credentials callback), and accepts a
// multi-arch index digest (the digest of the manifest list returned for the
// tag) — which is what `docker pull repo:tag` resolves to on this platform.
package registrypin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DigestResolver resolves an image reference to a content digest
// ("sha256:<hex>"). Implementations must never return an empty digest without
// an error.
type DigestResolver interface {
	ResolveDigest(ctx context.Context, ref string) (digest string, err error)
}

// Credentials returns the registry credential for a host, if one is stored.
// username/password are empty with ok=false when the host has none.
type Credentials func(ctx context.Context, host string) (username, password string, ok bool)

// Ref is a parsed image reference.
type Ref struct {
	// Host is the registry host as written (normalized, e.g. docker.io,
	// ghcr.io, localhost:5000).
	Host string
	// RequestHost is the host to send registry API requests to (Docker Hub is
	// served from registry-1.docker.io).
	RequestHost string
	// Repo is the repository path within the registry.
	Repo string
	// Tag is the explicit tag or "latest" when omitted.
	Tag string
	// Digest is the digest already present in the input, if any.
	Digest string
	// TaggedRef is the tag reference without any digest, keeping the user's
	// spelling (repo:tag, with :latest added when no tag was written).
	TaggedRef string
	// Key is the normalized lockfile key (host/repo:tag).
	Key string
}

// ParseRef parses a Docker image reference. It is intentionally small: enough
// for registry/repo[:tag][@digest] with Docker Hub defaults.
func ParseRef(ref string) (Ref, error) {
	raw := strings.TrimSpace(ref)
	if raw == "" {
		return Ref{}, fmt.Errorf("empty image reference")
	}
	base, digest, _ := strings.Cut(raw, "@")
	if strings.Contains(raw, "@") {
		if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
			return Ref{}, fmt.Errorf("invalid digest in image reference %q", raw)
		}
	}
	if strings.Contains(base, "://") {
		return Ref{}, fmt.Errorf("image reference %q must not include a URL scheme", raw)
	}

	host := "docker.io"
	repoPath := base
	explicitHost := false
	if i := strings.IndexByte(base, '/'); i > 0 {
		first := base[:i]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			host = first
			repoPath = base[i+1:]
			explicitHost = true
		}
	}

	tag := ""
	lastSlash := strings.LastIndexByte(repoPath, '/')
	if i := strings.LastIndexByte(repoPath, ':'); i > lastSlash {
		tag = repoPath[i+1:]
		repoPath = repoPath[:i]
	}
	if repoPath == "" {
		return Ref{}, fmt.Errorf("image reference %q has no repository", raw)
	}
	if tag == "" {
		tag = "latest"
	}
	// TaggedRef keeps the user-facing spelling: the original registry/repo
	// with :latest appended when the tag was omitted.
	tagged := repoPath + ":" + tag
	if explicitHost {
		tagged = host + "/" + repoPath + ":" + tag
	}
	if host == "docker.io" && !strings.Contains(repoPath, "/") {
		repoPath = "library/" + repoPath
	}
	if host == "index.docker.io" {
		host = "docker.io"
	}

	reqHost := host
	if host == "docker.io" {
		reqHost = "registry-1.docker.io"
	}
	return Ref{
		Host:        host,
		RequestHost: reqHost,
		Repo:        repoPath,
		Tag:         tag,
		Digest:      digest,
		TaggedRef:   tagged,
		Key:         host + "/" + repoPath + ":" + tag,
	}, nil
}

// Pinned returns the reference pinned to digest while keeping the tag:
// repo:tag@sha256:<digest>.
func (r Ref) Pinned(digest string) string {
	if !strings.HasPrefix(digest, "sha256:") {
		digest = "sha256:" + digest
	}
	if strings.Contains(r.TaggedRef, "@") {
		return r.TaggedRef
	}
	return r.TaggedRef + "@" + digest
}

// HTTPResolver resolves tags with the Registry v2 API. It never falls back to
// an unpinned tag: every failure returns an error naming the image.
var _ DigestResolver = (*HTTPResolver)(nil)

type HTTPResolver struct {
	// Client performs HTTP requests. Nil uses a 30s-timeout default client.
	Client *http.Client
	// Credentials supplies stored registry credentials per host. Nil resolves
	// anonymously (public images and Docker Hub library images work).
	Credentials Credentials
}

// NewHTTPResolver builds the production resolver.
func NewHTTPResolver(creds Credentials) *HTTPResolver {
	return &HTTPResolver{Client: &http.Client{Timeout: 30 * time.Second}, Credentials: creds}
}

// ResolveDigest returns the digest for ref's tag (or the existing digest when
// the reference is already pinned).
func (h *HTTPResolver) ResolveDigest(ctx context.Context, ref string) (string, error) {
	parsed, err := ParseRef(ref)
	if err != nil {
		return "", err
	}
	if parsed.Digest != "" {
		return parsed.Digest, nil
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	scheme := "https"
	if hostOnly(parsed.RequestHost) == "localhost" || strings.HasPrefix(parsed.RequestHost, "127.0.0.1") {
		scheme = "http"
	}
	u := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", scheme, parsed.RequestHost, parsed.Repo, url.PathEscape(parsed.Tag))
	const accept = "application/vnd.oci.image.index.v1+json, " +
		"application/vnd.docker.distribution.manifest.list.v2+json, " +
		"application/vnd.oci.image.manifest.v1+json, " +
		"application/vnd.docker.distribution.manifest.v2+json"

	var user, pass string
	var haveCreds bool
	if h.Credentials != nil {
		user, pass, haveCreds = h.Credentials(ctx, parsed.Host)
		if !haveCreds && parsed.RequestHost != parsed.Host {
			user, pass, haveCreds = h.Credentials(ctx, parsed.RequestHost)
		}
	}

	do := func(authHeader string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		return client.Do(req)
	}

	authHeader := ""
	if haveCreds {
		// Some registries accept Basic directly; try Bearer challenge first
		// (we send no auth initially so the challenge tells us the scheme).
		_ = user
		_ = pass
	}
	resp, err := do(authHeader)
	if err != nil {
		return "", fmt.Errorf("resolve image %q: request registry %s: %w", ref, parsed.RequestHost, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("Www-Authenticate")
		_ = resp.Body.Close()
		authHeader, err = h.authorize(ctx, client, challenge, parsed, user, pass, haveCreds)
		if err != nil {
			return "", fmt.Errorf("resolve image %q: %w", ref, err)
		}
		resp, err = do(authHeader)
		if err != nil {
			return "", fmt.Errorf("resolve image %q: request registry %s: %w", ref, parsed.RequestHost, err)
		}
		defer func() { _ = resp.Body.Close() }()
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		reason := strings.TrimSpace(string(body))
		if reason == "" {
			reason = resp.Status
		} else {
			reason = fmt.Sprintf("%s: %s", resp.Status, reason)
		}
		return "", fmt.Errorf("resolve image %q: registry returned %s", ref, reason)
	}
	digest := strings.TrimSpace(resp.Header.Get("Docker-Content-Digest"))
	if digest == "" {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", fmt.Errorf("resolve image %q: read manifest: %w", ref, err)
		}
		sum := sha256.Sum256(body)
		digest = "sha256:" + hex.EncodeToString(sum[:])
	}
	if !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("resolve image %q: registry returned unusable digest %q", ref, digest)
	}
	return digest, nil
}

func hostOnly(host string) string {
	if h, _, ok := strings.Cut(host, ":"); ok {
		return h
	}
	return host
}

// authorize turns a 401 WWW-Authenticate challenge into an Authorization header
// value: Bearer via the token endpoint with stored Basic credentials, or Basic
// directly.
func (h *HTTPResolver) authorize(ctx context.Context, client *http.Client, challenge string, ref Ref, user, pass string, haveCreds bool) (string, error) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(challenge), " ")
	switch strings.ToLower(scheme) {
	case "basic":
		if !haveCreds {
			return "", fmt.Errorf("registry requires credentials for %s (configure with `pmcluster registry add %s`)", ref.Host, ref.Host)
		}
		return "Basic " + basicAuth(user, pass), nil
	case "bearer":
		params := parseChallengeParams(rest)
		realm := params["realm"]
		if realm == "" {
			return "", fmt.Errorf("registry auth challenge has no realm")
		}
		q := url.Values{}
		if svc := params["service"]; svc != "" {
			q.Set("service", svc)
		}
		scope := params["scope"]
		if scope == "" {
			scope = "repository:" + ref.Repo + ":pull"
		}
		q.Set("scope", scope)
		tokenURL := realm
		if strings.Contains(realm, "?") {
			tokenURL += "&" + q.Encode()
		} else {
			tokenURL += "?" + q.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
		if err != nil {
			return "", fmt.Errorf("token request: %w", err)
		}
		if haveCreds {
			req.SetBasicAuth(user, pass)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("token request: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			return "", fmt.Errorf("registry token request returned %s %s", resp.Status, strings.TrimSpace(string(body)))
		}
		var tok struct {
			Token       string `json:"token"`
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
			return "", fmt.Errorf("decode registry token: %w", err)
		}
		t := tok.Token
		if t == "" {
			t = tok.AccessToken
		}
		if t == "" {
			return "", fmt.Errorf("registry token response carried no token")
		}
		return "Bearer " + t, nil
	default:
		if haveCreds {
			// Unknown challenge: try Basic, the common fallback.
			return "Basic " + basicAuth(user, pass), nil
		}
		return "", fmt.Errorf("unsupported registry auth scheme %q", scheme)
	}
}

func basicAuth(user, pass string) string {
	req, _ := http.NewRequest(http.MethodGet, "http://localhost/", nil)
	req.SetBasicAuth(user, pass)
	return strings.TrimPrefix(req.Header.Get("Authorization"), "Basic ")
}

var challengeParamRE = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

func parseChallengeParams(s string) map[string]string {
	out := map[string]string{}
	for _, m := range challengeParamRE.FindAllStringSubmatch(s, -1) {
		out[strings.ToLower(m[1])] = m[2]
	}
	return out
}
