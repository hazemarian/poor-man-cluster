// Package views renders the HTMX templates that power the UI.
//
// Controllers (MVC "C") hand a template name + typed data to these helpers,
// which execute the embedded templates (MVC "V"). Fragments are partials meant
// to be swapped into the app shell by HTMX; pages are standalone documents
// (login, setup, the app shell itself).
package views

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/views/i18n"
)

//go:embed templates/*.html
var files embed.FS

// StaticFS embeds the console's static assets (stylesheet, fonts), served
// as-is from under StaticBase.
//
//go:embed all:static
var StaticFS embed.FS

// Cookie names owned by the console UI.
const (
	CookieLang  = "pmc_lang"
	CookieTheme = "pmc_theme"
)

// Lang resolves the request language: explicit ?lang= wins, then the persisted
// cookie, then the browser's Accept-Language, then English.
func Lang(c *gin.Context) i18n.Lang {
	if q := c.Query("lang"); q != "" {
		return i18n.Parse(q)
	}
	if ck, err := c.Cookie(CookieLang); err == nil && ck != "" {
		return i18n.Parse(ck)
	}
	return i18n.Parse(c.GetHeader("Accept-Language"))
}

// Localize returns the localizer for the current request.
func Localize(c *gin.Context) *i18n.Localizer { return i18n.New(Lang(c)) }

// Theme resolves the persisted theme. Light is the default because the
// console's identity is warm paper (#F7F5F2) with deep-green primary and gold
// accent; dark remains a first-class toggle for terminal-adjacent use.
func Theme(c *gin.Context) string {
	if ck, err := c.Cookie(CookieTheme); err == nil && (ck == "light" || ck == "dark") {
		return ck
	}
	return "light"
}

// CrumbKey maps a console path to its navigation key, so the breadcrumb, the
// document title and the sidebar agree without every controller repeating it.
func CrumbKey(path string) string {
	seg := strings.TrimPrefix(path, "/web/")
	if i := strings.IndexAny(seg, "/?"); i >= 0 {
		seg = seg[:i]
	}
	switch seg {
	case "overview", "stacks", "services", "platform", "deploy", "webhooks", "tls",
		"backups", "users", "apikeys", "settings", "inventory", "runners":
		return "nav." + seg
	default:
		return "nav.overview"
	}
}

// ShellBase returns the fields the app shell needs beyond its page payload —
// where the operator is, and what to call that place.
func ShellBase(c *gin.Context) gin.H {
	l := Localize(c)
	key := CrumbKey(c.Request.URL.Path)
	return gin.H{
		"Theme": Theme(c),
		"Path":  c.Request.URL.Path,
		"Crumb": key,
		"Title": l.T(key),
	}
}

// StaticBase is the URL prefix the console's own assets are served from.
const StaticBase = "/web/static"

// Renderer executes HTML templates from the embedded FS.
type Renderer struct {
	tmpl *template.Template
	// ShellData builds the data object for the app shell (sidebar + styles)
	// when a fragment route is hit with a full page load — a browser refresh
	// or deep link. When nil, fragment routes always render bare partials
	// (used by login/setup, which have their own documents).
	ShellData func(c *gin.Context) gin.H
	// Can answers "may the current user do this". The app wires it to the same
	// resolver the route guard uses (middleware.Can), so a hidden control and a
	// refused request always agree.
	Can func(c *gin.Context, perm string) bool
}

// NewRenderer parses all embedded templates and their helper funcs.
func NewRenderer() (*Renderer, error) {
	// Request-bound funcs are registered here as inert placeholders and rebound
	// per request by withRequest. They must exist at parse time because
	// text/template validates function names while parsing, not while
	// executing.
	t, err := template.New("ui").Funcs(template.FuncMap{
		"ts":      formatTime,
		"tsAPI":   formatAPITime,
		"tsRange": formatRange,
		"tb":      toBytes,
		"sp":      statusPill,
		"icon":    icon,
		// dict builds a map for {{template "banner" (dict "Tone" "bad" ...)}}: a
		// template takes one argument, so shared components take a keyed bag.
		"dict": dict,
		// partial renders a named template to HTML so a shared component can take a
		// caller-supplied block (a banner's list, a card's actions). Rebound per request.
		"partial": func(name string, data any) (template.HTML, error) { return "", nil },
		// WebBase is the console mount prefix; templates use it for links
		// back into the app shell (login/setup/terminal are standalone docs
		// that do not render inside the shell's base URL context).
		"WebBase": func() string { return "/web" },
		// static returns the content-addressed URL of an embedded asset, so
		// a stylesheet change is a URL change and no page can pin the old
		// bytes in its HTTP cache across a deploy.
		"static": StaticURL,
		"T":      func(key string) string { return key },
		// can asks whether the signed-in role may do something. Inert until bound
		// per request (below), like T: a template may call it regardless of the
		// data shape it was handed.
		"can": func(perm string) bool { return false },
		"TN":  func(key string) string { return "" },
		"TF":  func(key string, args ...any) string { return key },
		// Numbers arrive as int, int64, uint64 or float64 depending on the
		// data source, so every numeric helper takes any and coerces.
		"P":  func(count any, key string, dualCase ...i18n.Case) string { return key },
		"N":  func(v any) string { return strconv.FormatInt(i18n.Num(v), 10) },
		"N0": func(v any) string { return strconv.FormatInt(i18n.Num(v), 10) },
		"NF": func(v any, decimals int) string { return strconv.FormatFloat(i18n.Float(v), 'f', decimals, 64) },
		// compact abbreviates a large count for a KPI tile: 1.2k, 3.4M.
		"compact": func(v any) string {
			return compactNum(i18n.Num(v), func(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }, func(n int64) string { return strconv.FormatInt(n, 10) })
		},
		"shortImage": func(v string) string { return v },
		"DIR":        func() string { return "ltr" },
		"LANG":       func() string { return string(i18n.Default) },
		"THEME":      func() string { return "light" },
		"RTL":        func() bool { return false },
	}).ParseFS(files, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	return &Renderer{tmpl: t}, nil
}

// withRequest returns a template set whose translation funcs are bound to this
// request's language.
//
// The funcs are bound per request rather than injected into page data because
// controllers pass typed structs — a per-request clone is the only way a
// template can call {{T "key"}} no matter what data shape it was given.
func (r *Renderer) withRequest(c *gin.Context) *template.Template {
	t, err := r.tmpl.Clone()
	if err != nil {
		return r.tmpl
	}
	l := Localize(c)
	return t.Funcs(template.FuncMap{
		"can": func(perm string) bool {
			if r.Can == nil {
				return false
			}
			return r.Can(c, perm)
		},
		"partial": func(name string, data any) (template.HTML, error) {
			var b strings.Builder
			if err := t.ExecuteTemplate(&b, name, data); err != nil {
				return "", err
			}
			return template.HTML(b.String()), nil
		},
		// A date and an hour are two number runs, so a right-to-left paragraph shows
		// the hour first ("16:35 2026-12-24"). The isolate keeps the reading order.
		"ts":    func(epoch any) string { return bidiTime(l, formatTime(epoch)) },
		"tsAPI": func(s string) string { return bidiTime(l, formatAPITime(s)) },
		"T":     l.T,
		"TN":    l.TN,
		"TF":    l.TF,
		// Templated call sites pass int, int64 or float64; coerce so a data
		// source never decides whether a page renders.
		"P": func(count any, key string, dualCase ...i18n.Case) string {
			return l.P(int(i18n.Num(count)), key, dualCase...)
		},
		"N": func(v any) string { return l.N(i18n.Num(v)) },
		// N0 is the ungrouped integer form of N: revision IDs and other opaque
		// identifiers are never comma-grouped ("1,789,849,639" is a sum, not an
		// ID). Counts and sizes use N (grouped) and NF.
		"N0":         func(v any) string { return strconv.FormatInt(i18n.Num(v), 10) },
		"NF":         func(v any, decimals int) string { return l.NF(i18n.Float(v), decimals) },
		"shortImage": shortImage,
		"DIR":        l.Dir,
		"LANG":       l.Lang,
		"RTL":        l.IsRTL,
		"THEME":      func() string { return Theme(c) },
	})
}

// iconNameOK reports whether name is a safe sprite token: lowercase letters,
// digits and dashes only. Anything else is a typo or an injection attempt.
func iconNameOK(name string) bool {
	for _, r := range name {
		lower := r >= 'a' && r <= 'z'
		digit := r >= '0' && r <= '9'
		if !lower && !digit && r != '-' {
			return false
		}
	}
	return true
}

// icon renders a sprite reference to one of the inline SVG symbols defined in
// frag_icons.html. Tokens are validated so a template cannot inject markup.
func icon(name string) template.HTML {
	if !iconNameOK(name) {
		return ""
	}
	return template.HTML(`<svg class="ic" aria-hidden="true" focusable="false"><use href="#i-` + template.HTMLEscapeString(name) + `"></use></svg>`)
}

// Page renders a standalone document (login/setup/app).
func (r *Renderer) Page(c *gin.Context, name string, data any) {
	// Sign-in and setup pages carry forms tied to the session; the terminal is
	// private. Never let a browser keep one after the session ends.
	c.Header("Cache-Control", "no-store")
	r.execute(c, name, data)
}

// shortImage trims a container image reference for display: everything from
// the "@" digest marker onward is dropped from the visible text. The full
// reference (including the sha256 digest) stays available in the element's
// title attribute, so hovering reveals it without widening the column.
func shortImage(v string) string {
	if i := strings.IndexByte(v, '@'); i >= 0 {
		return v[:i]
	}
	return v
}

// Fragment renders a named template as a page fragment. When the request is a
// full page load (no HX-Request header — a browser refresh or deep link on a
// fragment URL) and ShellData is set, it renders the app shell with the
// fragment embedded in #view so navigation styles survive a refresh.
//
// HX-History-Restore-Request is a full page load too, and that is not obvious:
// when the operator presses Back or Forward, HTMX re-requests the pushed URL
// WITH HX-Request set and replaces the entire document with what comes back. A
// fragment there produces a page that is literally the fragment — no <head>, no
// stylesheets, no sidebar, raw HTML — which is exactly how the console looked on
// 2026-11-16 at /web/overview. The console pushes a URL on 21 links, so Back was
// always going to find it. htmx documents this: history restore must be answered
// with a full page.
func (r *Renderer) Fragment(c *gin.Context, name string, data any) {
	// The same URL answers two ways (fragment for htmx, whole page otherwise), so caches must key on the
	// request kind, and revalidate: otherwise Back can show a stored fragment with no stylesheet.
	c.Header("Vary", "HX-Request, HX-History-Restore-Request")
	c.Header("Cache-Control", "no-cache")
	// htmx's history restore (Back/Forward after its snapshot expired) also sends HX-Request but swaps the
	// response in as the whole page, so it needs the shell, not a fragment.
	if r.ShellData != nil && (c.GetHeader("HX-Request") == "" || c.GetHeader("HX-History-Restore-Request") == "true") {
		var buf bytes.Buffer
		if err := r.withRequest(c).ExecuteTemplate(&buf, name, data); err != nil {
			http.Error(c.Writer, "template error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		shell := r.ShellData(c)
		shell["ViewContent"] = template.HTML(buf.String())
		r.execute(c, "app", shell)
		return
	}
	r.execute(c, name, data)
}

func (r *Renderer) execute(c *gin.Context, name string, data any) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	if err := r.withRequest(c).ExecuteTemplate(c.Writer, name, data); err != nil {
		http.Error(c.Writer, "template error: "+err.Error(), http.StatusInternalServerError)
	}
}

// formatTime renders a Unix epoch (seconds) as a local, human-readable time.
// A 0/nil timestamp renders as an em-dash.
func formatTime(epoch any) string {
	var sec int64
	switch v := epoch.(type) {
	case int64:
		sec = v
	case int:
		sec = int64(v)
	case nil:
		return "—"
	default:
		return "—"
	}
	if sec == 0 {
		return "—"
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04")
}

// formatAPITime renders an RFC 3339 string from the daemon the way formatTime
// renders an epoch. Text that is not a timestamp is returned as it came.
func formatAPITime(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return formatTime(t.Unix())
}

func bidiTime(l *i18n.Localizer, s string) string {
	if l.IsRTL() {
		return isolate(s)
	}
	return s
}

// isolate wraps a value that mixes digits with Latin letters ("7.7 GiB") in First
// Strong Isolates. In an RTL paragraph the space between the digit run and the letter
// run resolves to RTL — bidi rule N1 treats EN digits as R for neutral resolution — so
// the two runs lay out right-to-left and the value renders "GiB 7.7" (measured in the
// live DOM of the Arabic overview). The isolate holds the value in reading order in an
// RTL paragraph and is a no-op in an LTR one.
func isolate(s string) string { return "\u2068" + s + "\u2069" }

// toBytes humanizes a byte count (memory, sizes).
func toBytes(b any) string {
	var n int64
	switch v := b.(type) {
	case int64:
		n = v
	case int:
		n = int64(v)
	default:
		return "—"
	}
	const unit = 1024
	if n < unit {
		return isolate(fmt.Sprintf("%d B", n))
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return isolate(fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp]))
}

// statusPill maps an arbitrary status string to a CSS pill class ("good" /
// "warn" / "bad") for the dark theme, plus a fallback.
func statusPill(s string) string {
	switch s {
	case "running", "active", "callable", "ready", "success", "completed", "leader":
		return "good"
	case "pending", "starting", "syncing", "worker", "released", "created":
		return "warn"
	case "error", "failed", "crash-loop", "down", "unreachable", "drain":
		return "bad"
	default:
		return "warn"
	}
}

// compactNum abbreviates a count for a KPI tile: 1.2k, 3.4M, else the number.
func compactNum(n int64, one func(float64) string, plain func(int64) string) string {
	switch {
	case n >= 1_000_000:
		return one(float64(n)/1e6) + "M"
	case n >= 1000:
		return one(float64(n)/1e3) + "k"
	}
	return plain(n)
}

// dict pairs up its arguments into a map for shared template components.
func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, fmt.Errorf("dict: odd number of arguments")
	}
	m := make(map[string]any, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
		}
		m[k] = kv[i+1]
	}
	return m, nil
}

// formatRange renders an RFC 3339 window as "2026-11-12 · 20:04 – 21:04 UTC" (same day) or
// "2026-11-12 20:04 – 2026-11-13 02:00 UTC". It falls back to the raw strings if either
// end does not parse, so a changed API format never blanks the header.
func formatRange(start, end string) string {
	a, errA := time.Parse(time.RFC3339, start)
	b, errB := time.Parse(time.RFC3339, end)
	if errA != nil || errB != nil {
		return start + " – " + end
	}
	a, b = a.UTC(), b.UTC()
	if a.Format("2006-01-02") == b.Format("2006-01-02") {
		return a.Format("2006-01-02") + " · " + a.Format("15:04") + " – " + b.Format("15:04") + " UTC"
	}
	return a.Format("2006-01-02 15:04") + " – " + b.Format("2006-01-02 15:04") + " UTC"
}
