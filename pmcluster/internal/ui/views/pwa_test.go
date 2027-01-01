package views

import (
	"encoding/json"
	"image"
	_ "image/png"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestManifestIsValidAndScoped pins the fields Chrome needs for an install
// prompt and the icons it will install with. A manifest that parses but has no
// 192/512 icon is not installable, so field presence is the test.
func TestManifestIsValidAndScoped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET(ManifestPath, ManifestHandler())

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ManifestPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/manifest+json") {
		t.Errorf("manifest Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != revalidateCache {
		t.Errorf("manifest Cache-Control = %q, want %q", cc, revalidateCache)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Error("manifest has no ETag")
	}

	var m struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		ShortName  string `json:"short_name"`
		StartURL   string `json:"start_url"`
		Scope      string `json:"scope"`
		Display    string `json:"display"`
		ThemeColor string `json:"theme_color"`
		Background string `json:"background_color"`
		Icons      []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	if m.Name == "" || m.ShortName == "" {
		t.Errorf("manifest needs name and short_name: %+v", m)
	}
	if m.StartURL != "/web/" || m.Scope != "/web/" || m.ID != "/web/" {
		t.Errorf("manifest must be scoped to the console: start=%q scope=%q id=%q", m.StartURL, m.Scope, m.ID)
	}
	if m.Display != "standalone" {
		t.Errorf("manifest display = %q, want standalone", m.Display)
	}
	if m.ThemeColor == "" || m.Background == "" {
		t.Error("manifest needs theme_color and background_color")
	}
	has := map[string]bool{}
	for _, ic := range m.Icons {
		if !strings.HasPrefix(ic.Src, StaticBase+"/icons/") {
			t.Errorf("icon %q is not under %s/icons", ic.Src, StaticBase)
		}
		if ic.Type != "image/png" {
			t.Errorf("icon %q type = %q", ic.Src, ic.Type)
		}
		if ic.Sizes == "192x192" {
			has["192"] = true
		}
		if ic.Sizes == "512x512" {
			has["512"] = true
			if ic.Purpose == "maskable" {
				has["maskable"] = true
			}
		}
	}
	for _, want := range []string{"192", "512", "maskable"} {
		if !has[want] {
			t.Errorf("manifest has no %s icon: %+v", want, m.Icons)
		}
	}

	// A validator lets an installed console re-check cheaply and pick up a
	// renamed app without re-downloading a byte-identical manifest.
	again := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, ManifestPath, nil)
	req.Header.Set("If-None-Match", etag)
	r.ServeHTTP(again, req)
	if again.Code != http.StatusNotModified {
		t.Errorf("conditional manifest = %d, want 304", again.Code)
	}
}

// TestServiceWorkerIsScopedToTheConsole: the worker must be JavaScript, must
// be allowed to control /web/* (it is mounted at the root, but the header is
// the contract), and must not itself be cached past a deploy.
func TestServiceWorkerIsScopedToTheConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET(ServiceWorkerPath, ServiceWorkerHandler())

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ServiceWorkerPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("service worker status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("service worker Content-Type = %q", ct)
	}
	if got := rec.Header().Get("Service-Worker-Allowed"); got != ConsoleRoot+"/" {
		t.Errorf("Service-Worker-Allowed = %q, want %q", got, ConsoleRoot+"/")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != revalidateCache {
		t.Errorf("service worker Cache-Control = %q, want %q", cc, revalidateCache)
	}

	body := rec.Body.String()
	// Caching static assets and refusing to cache HTML/API is the security
	// posture; both halves have to stay in the file.
	for _, want := range []string{
		"self.addEventListener('fetch'",
		"url.pathname.startsWith('/web/static/')",
		"req.mode === 'navigate'",
		"Cache-Control': 'no-store'",
		"searchParams.has('v')",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("service worker is missing %q", want)
		}
	}
	if strings.Contains(body, "cache.put(request, res)") {
		t.Error("service worker caches responses without a basic-type guard")
	}
}

// TestPWAIconsExist decodes the installed icon files: a manifest can point at
// a missing or mis-sized PNG, which browsers reject at install time, not at
// page load.
func TestPWAIconsExist(t *testing.T) {
	cases := []struct {
		path string
		want int
	}{
		{"static/icons/icon-192.png", 192},
		{"static/icons/icon-512.png", 512},
		{"static/icons/maskable-512.png", 512},
		{"static/icons/apple-touch-icon.png", 180},
	}
	for _, tc := range cases {
		f, err := StaticFS.Open(tc.path)
		if err != nil {
			t.Errorf("%s: %v", tc.path, err)
			continue
		}
		cfg, _, err := image.DecodeConfig(f)
		_ = f.Close()
		if err != nil {
			t.Errorf("%s: %v", tc.path, err)
			continue
		}
		if cfg.Width != tc.want || cfg.Height != tc.want {
			t.Errorf("%s = %dx%d, want %dx%d", tc.path, cfg.Width, cfg.Height, tc.want, tc.want)
		}
	}
}

// TestDocumentsAdvertiseTheInstallableApp: the manifest link, iOS icon and the
// registration script must be on the pages a user can install from.
func TestDocumentsAdvertiseTheInstallableApp(t *testing.T) {
	r, err := NewRenderer()
	if err != nil {
		t.Fatalf("NewRenderer: %v", err)
	}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	reqCtx, _ := gin.CreateTestContext(rec)
	reqCtx.Request = httptest.NewRequest(http.MethodGet, "/web/", nil)

	for _, page := range []struct {
		name string
		data any
	}{
		{"app", ShellBase(reqCtx)},
		{"login", gin.H{}},
	} {
		doc := renderDoc(t, r, page.name, page.data)
		for _, want := range []string{
			`<link rel="manifest" href="/web/manifest.webmanifest" crossorigin="use-credentials">`,
			`<link rel="apple-touch-icon" href="` + StaticBase + `/icons/apple-touch-icon.png?v=`,
			`<meta name="apple-mobile-web-app-capable" content="yes">`,
			`pwa.js?v=`,
		} {
			if !strings.Contains(doc, want) {
				t.Errorf("%s does not advertise %q", page.name, want)
			}
		}
	}
}

// TestPageIsNotCached: sign-in and terminal documents must not outlive the
// session in a browser cache.
func TestPageIsNotCached(t *testing.T) {
	r, err := NewRenderer()
	if err != nil {
		t.Fatalf("NewRenderer: %v", err)
	}
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/web/login", nil)
	r.Page(c, "login", gin.H{})
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("page Cache-Control = %q, want no-store", cc)
	}
}

func TestPWAAssetsAreEmbedded(t *testing.T) {
	for _, name := range []string{"manifest.webmanifest", "sw.js", "pwa.js"} {
		if _, err := fs.ReadFile(StaticFS, "static/"+name); err != nil {
			t.Errorf("embedded static/%s: %v", name, err)
		}
	}
}
