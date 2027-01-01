package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPWAEndpointsArePublic: the browser fetches the manifest and the worker
// before (and without) a console session, so both must bypass Require().
func TestPWAEndpointsArePublic(t *testing.T) {
	app := newTestApp(t, fakeDaemon(t))
	h := app.Handler()
	for _, path := range []string{"/web/manifest.webmanifest", "/web/sw.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}

// TestAppShellLinksTheManifest guards the join between the renderer and the
// PWA routes: a manifest served but never linked is not installable.
func TestAppShellLinksTheManifest(t *testing.T) {
	app := newTestApp(t, fakeDaemon(t))
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/web/login", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d", rec.Code)
	}
	for _, want := range []string{
		`<link rel="manifest" href="/web/manifest.webmanifest" crossorigin="use-credentials">`,
		`<script src="/web/static/pwa.js?v=`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("login page is missing %q", want)
		}
	}
}
