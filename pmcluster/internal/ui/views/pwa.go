package views

import (
	"bytes"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// The PWA entry points live at the console root, not under /web/static/: a
// service worker may only control URLs inside its own directory unless the
// response opts into a wider scope, and a manifest's start_url should sit at
// the app root. Both are still embedded assets, so they share the same content
// hash and ETag as everything else.
const (
	ManifestPath      = "/web/manifest.webmanifest"
	ServiceWorkerPath = "/web/sw.js"
	manifestAsset     = "manifest.webmanifest"
	serviceWorkerFile = "sw.js"
	// ConsoleRoot is the URL prefix of the operator console. It matches
	// controllers.WebBase; views cannot import controllers without a cycle.
	ConsoleRoot = "/web"
)

// ManifestHandler serves the web app manifest with a validator and a
// revalidate policy: an installed app may keep it, but a deploy that changes
// the name, scope or icons must be picked up on the next check.
func ManifestHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		servePWAFile(c, manifestAsset, "application/manifest+json; charset=utf-8", nil)
	}
}

// ServiceWorkerHandler serves the console service worker. The worker is
// mounted at the console root so it can control /web/* without a
// Service-Worker-Allowed header, while the script itself stays no-cache: the
// browser must be able to see a deploy's new worker on the next update check.
func ServiceWorkerHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		servePWAFile(c, serviceWorkerFile, "text/javascript; charset=utf-8", map[string]string{
			"Service-Worker-Allowed": ConsoleRoot + "/",
		})
	}
}

// servePWAFile answers one embedded file with an ETag and a revalidate policy.
// http.ServeContent provides If-None-Match, HEAD and Range handling; the bytes
// are the same ones the static handler would serve, so a deploy changes the
// validator too.
func servePWAFile(c *gin.Context, name, contentType string, extra map[string]string) {
	a, ok := consoleAssets()[name]
	if !ok {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", revalidateCache)
	c.Header("ETag", `"`+a.version+`"`)
	for k, v := range extra {
		c.Header(k, v)
	}
	http.ServeContent(c.Writer, c.Request, name, time.Time{}, bytes.NewReader(a.body))
}
