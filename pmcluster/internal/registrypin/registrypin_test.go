package registrypin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseRef(t *testing.T) {
	tests := []struct {
		ref      string
		wantHost string
		wantRepo string
		wantTag  string
		wantKey  string
		wantTagd string
		wantDgst string
	}{
		{"ghcr.io/acme/app:1.0", "ghcr.io", "acme/app", "1.0", "ghcr.io/acme/app:1.0", "ghcr.io/acme/app:1.0@sha256:aa", ""},
		{"nginx", "docker.io", "library/nginx", "latest", "docker.io/library/nginx:latest", "nginx:latest@sha256:aa", ""},
		{"postgres:16-3.4", "docker.io", "library/postgres", "16-3.4", "docker.io/library/postgres:16-3.4", "postgres:16-3.4@sha256:aa", ""},
		{"localhost:5000/foo/bar:v2", "localhost:5000", "foo/bar", "v2", "localhost:5000/foo/bar:v2", "localhost:5000/foo/bar:v2@sha256:aa", ""},
		{"ghcr.io/acme/app@sha256:" + strings.Repeat("b", 64), "ghcr.io", "acme/app", "latest", "ghcr.io/acme/app:latest", "ghcr.io/acme/app:latest@sha256:aa", "sha256:" + strings.Repeat("b", 64)},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			got, err := ParseRef(tt.ref)
			if err != nil {
				t.Fatalf("ParseRef(%q): %v", tt.ref, err)
			}
			if got.Host != tt.wantHost || got.Repo != tt.wantRepo || got.Tag != tt.wantTag || got.Key != tt.wantKey {
				t.Errorf("ParseRef(%q) = %+v, want host=%s repo=%s tag=%s key=%s", tt.ref, got, tt.wantHost, tt.wantRepo, tt.wantTag, tt.wantKey)
			}
			if got.TaggedRef != strings.TrimSuffix(tt.wantTagd, "@sha256:aa") {
				t.Errorf("TaggedRef = %q, want %q", got.TaggedRef, strings.TrimSuffix(tt.wantTagd, "@sha256:aa"))
			}
			if got.Digest != tt.wantDgst {
				t.Errorf("Digest = %q, want %q", got.Digest, tt.wantDgst)
			}
			if got.Digest == "" {
				if pinned := got.Pinned("sha256:aa"); pinned != tt.wantTagd {
					t.Errorf("Pinned = %q, want %q", pinned, tt.wantTagd)
				}
			}
		})
	}
	if _, err := ParseRef(""); err == nil {
		t.Error("ParseRef(empty) should fail")
	}
	if _, err := ParseRef("ghcr.io/acme/app@sha256:short"); err == nil {
		t.Error("ParseRef(bad digest) should fail")
	}
}

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestHTTPResolver_Anonymous(t *testing.T) {
	var sawAccept bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/acme/app/manifests/1.0" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "application/vnd.docker.distribution.manifest.v2+json") {
			sawAccept = true
		}
		w.Header().Set("Docker-Content-Digest", testDigest)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	r := NewHTTPResolver(nil)
	got, err := r.ResolveDigest(context.Background(), host+"/acme/app:1.0")
	if err != nil {
		t.Fatalf("ResolveDigest: %v", err)
	}
	if got != testDigest {
		t.Errorf("digest = %q, want %q", got, testDigest)
	}
	if !sawAccept {
		t.Error("manifest request did not advertise the registry manifest media types")
	}
}

func TestHTTPResolver_BearerAuthWithCredentials(t *testing.T) {
	var manifestCalls, tokenCalls int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			atomic.AddInt32(&tokenCalls, 1)
			u, p, ok := r.BasicAuth()
			if !ok || u != "bot" || p != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"token":"tok123"}`)
		case "/v2/acme/app/manifests/1.0":
			atomic.AddInt32(&manifestCalls, 1)
			if r.Header.Get("Authorization") != "Bearer tok123" {
				w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg",scope="repository:acme/app:pull"`, srv.URL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Docker-Content-Digest", testDigest)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	r := NewHTTPResolver(func(_ context.Context, h string) (string, string, bool) {
		if h != host {
			return "", "", false
		}
		return "bot", "secret", true
	})
	got, err := r.ResolveDigest(context.Background(), host+"/acme/app:1.0")
	if err != nil {
		t.Fatalf("ResolveDigest: %v", err)
	}
	if got != testDigest {
		t.Errorf("digest = %q, want %q", got, testDigest)
	}
	if atomic.LoadInt32(&manifestCalls) != 2 {
		t.Errorf("manifest calls = %d, want 2 (unauthorized then authorized)", manifestCalls)
	}
	if atomic.LoadInt32(&tokenCalls) != 1 {
		t.Errorf("token calls = %d, want 1", tokenCalls)
	}
}

func TestHTTPResolver_ErrorNamesImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "manifest unknown", http.StatusNotFound)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ref := host + "/acme/app:9.9"
	_, err := NewHTTPResolver(nil).ResolveDigest(context.Background(), ref)
	if err == nil {
		t.Fatal("ResolveDigest should fail on a 404")
	}
	if !strings.Contains(err.Error(), ref) {
		t.Errorf("error %q does not name the image %q", err, ref)
	}
	if !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("error %q does not carry the registry's reason", err)
	}
}

func TestHTTPResolver_AlreadyPinnedReturnsDigestWithoutRequest(t *testing.T) {
	ref := "ghcr.io/acme/app:1.0@" + testDigest
	got, err := NewHTTPResolver(nil).ResolveDigest(context.Background(), ref)
	if err != nil {
		t.Fatalf("ResolveDigest: %v", err)
	}
	if got != testDigest {
		t.Errorf("digest = %q, want %q", got, testDigest)
	}
}
