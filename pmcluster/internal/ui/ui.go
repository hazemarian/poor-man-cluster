package ui

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/observability"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/remote"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/controllers"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/middleware"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/pmapi"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/store"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/views"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/views/i18n"
)

// App ties the store, pmapi client, renderer, session auth and controllers
// together. Its routes can be mounted into a shared gin engine (the edge
// service combines the operator console with the reverse proxy) or served
// standalone via Handler().
type App struct {
	Cfg   Config
	Store *store.Store
	API   *pmapi.Client
	Auth  *middleware.Auth
	ctrl  *controllers.Controller
}

// NewApp opens the local store, boots the initial user, and wires the UI.
func NewApp(cfg Config) (*App, error) {
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	seedCtx := context.Background()

	// A login-enabled console started without an explicit session secret (no
	// PMCLUSTER_UI_SECRET, no edge_ui_secret mount) generates and persists a
	// random secret in the UI store so sessions are unforgeable and stable
	// across reloads — never the built-in insecure default.
	if len(cfg.SessionSecret) == 0 && !cfg.LoginDisabled {
		secret, err := sessionSecretFor(st, seedCtx)
		if err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("provision session secret: %w", err)
		}
		cfg.SessionSecret = secret
	}

	if cfg.PMAPIToken != "" {
		if err := st.SeedSettingOnce(seedCtx, store.KeyToken, cfg.PMAPIToken); err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("seed api token: %w", err)
		}
	}
	if cfg.PMAPIURL != "" {
		if err := st.SeedSettingOnce(seedCtx, store.KeyAPIURL, cfg.PMAPIURL); err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("seed api url: %w", err)
		}
	}
	renderer, err := views.NewRenderer()
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("renderer: %w", err)
	}
	// Full page loads of fragment routes (browser refresh / deep link) embed
	// the fragment into the app shell so the console keeps its styles.
	// ShellBase adds language, direction, theme and breadcrumb; the fields
	// below are the ones only the app knows about.
	renderer.ShellData = func(c *gin.Context) gin.H {
		shell := views.ShellBase(c)
		shell["User"] = middleware.CurrentUser(c)
		shell["Version"] = cfg.AppVersion
		shell["LoginDisabled"] = cfg.LoginDisabled
		shell["SSOEnabled"] = cfg.SSOEnabled
		shell["Domain"] = cfg.ClusterDomain
		return shell
	}
	api := pmapi.New(cfg.PMAPIURL, cfg.PMAPIToken, cfg.UpstreamTimeout)

	if err := bootstrapUsers(context.Background(), st, cfg); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("bootstrap users: %w", err)
	}

	auth := middleware.NewAuth(st, cfg.SessionSecret, cfg.CookieName)
	auth.LoginDisabled = cfg.LoginDisabled
	// With SSO, oauth2-proxy asserts the identity on every request and the user
	// table decides the role. Without it, the session cookie does.
	auth.SSO = cfg.SSOEnabled
	// One resolver for the chrome and for the routes: the template helper 'can'
	// and RequirePermission both land here, so hiding a button and refusing a
	// request can never disagree.
	renderer.Can = func(c *gin.Context, perm string) bool {
		u := middleware.CurrentUser(c)
		if u == nil {
			return false
		}
		return middleware.Can(c.Request.Context(), st, u.Role, perm)
	}
	auth.NudgeSetup = func(ctx context.Context) (bool, error) {
		n, err := st.CountUsers(ctx)
		if err != nil {
			return false, err
		}
		if n == 0 {
			return true, nil
		}
		fu, err := st.FirstUser(ctx)
		if err != nil {
			return false, nil
		}
		return !fu.PasswordSet, nil
	}

	// A zero Logger has a nil writer and would panic on first use; Nop is the honest default for
	// tests and for any caller that has not installed one.
	uiLog := cfg.Logger
	if uiLog.GetLevel() == zerolog.Disabled {
		uiLog = zerolog.Nop()
	}
	ctrl := &controllers.Controller{
		Store: st, API: api, Views: renderer, Auth: auth, Log: uiLog,
		Version: cfg.AppVersion, Domain: cfg.ClusterDomain,
		EnvAPI: cfg.PMAPIURL, EnvToken: cfg.PMAPIToken,
		// The console asks the daemon for telemetry; it never holds the
		// backend credential and never reaches the telemetry store itself. One
		// credential lives in one process (the daemon), and this page inherits
		// the daemon's auth, redaction and bounds for free.
		Telemetry:         remote.NewTelemetry(cfg.PMAPIURL, cfg.PMAPIToken, cfg.UpstreamTimeout),
		Redactor:          observability.NewRedactor(cfg.PMAPIToken),
		ObservabilityRate: rate.NewLimiter(10, 40),
		ObsCache:          controllers.NewObservabilityCache(),
		EvidenceCache:     controllers.NewEvidenceCache(),
	}

	return &App{Cfg: cfg, Store: st, API: api, Auth: auth, ctrl: ctrl}, nil
}

// WebBase is the URL prefix the operator console is mounted under. Traefik
// gates /web/* with the admin-auth middleware (basicAuth against the
// admin_credentials secret) so the console is only reachable through the
// cluster admin gate; /api/* and /webhook/* fall through to the edge proxy and
// keep their own Bearer/webhook auth.
const WebBase = controllers.WebBase

// Mount registers every UI route on the provided gin engine. This is how the
// edge service combines the operator console with its reverse proxy on one
// HTTP listener.
func (a *App) Mount(engine *gin.Engine) {
	auth := controllers.Auth{Controller: a.ctrl}
	// CSRF guard for state-changing console requests: the Origin/Referer host
	// must match the request host (a cookieless POST — curl/CLI/tests — is
	// still allowed). Mounted globally so login/setup/logout and the session-
	// gated groups are all covered.
	engine.Use(a.ctrl.Auth.CSRF())
	// The bare origin redirects to the console so pmcluster.<domain> still
	// lands on the UI (Traefik routes the non-/web root to the edge; the edge
	// bounces it here).
	engine.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusFound, WebBase+"/")
	})
	// Console assets are public: the sign-in screen needs the stylesheet and
	// the font stack before a session exists.
	engine.GET(views.StaticBase+"/*filepath", middleware.Gzip(), views.StaticHandler())
	// PWA entry points are public too: the manifest and the worker must be
	// reachable before anyone signs in, and the worker is scoped to /web/.
	engine.GET(views.ManifestPath, views.ManifestHandler())
	engine.GET(views.ServiceWorkerPath, views.ServiceWorkerHandler())
	// Language switch. Public, so it also works from the sign-in screen, and
	// the target is constrained to the console to avoid an open redirect.
	engine.GET(WebBase+"/lang/:code", func(c *gin.Context) {
		lang := string(i18n.Parse(c.Param("code")))
		c.SetCookie(views.CookieLang, lang, 31536000, WebBase, "", false, false)
		next := c.Query("next")
		if !strings.HasPrefix(next, WebBase) {
			next = WebBase + "/"
		}
		c.Redirect(http.StatusFound, next)
	})
	engine.GET(WebBase+"/login", auth.LoginPage)
	engine.POST(WebBase+"/login", auth.Login)
	engine.GET(WebBase+"/setup", auth.SetupPage)
	engine.POST(WebBase+"/setup", auth.Setup)
	engine.POST(WebBase+"/logout", auth.Logout)

	// Observability sign-in bridge: served on the observ.<domain> origin, routed
	// there by the Traefik sso-bridge router. It writes the browser-storage state
	// the observability SPA reads to decide it is logged in — which cannot be set
	// from anywhere but that origin — using the same managed credential the
	// router's injection middleware sends.
	engine.GET("/sso-bridge", (controllers.ObservBridge{Controller: a.ctrl}).Page)

	g := engine.Group(WebBase)
	g.Use(middleware.Gzip()) // console responses only: Mount shares the engine with the edge proxy
	g.Use(a.ctrl.Auth.Require())

	// The one page a pending identity may reach. It sits inside Require (identity
	// is known) and outside every role group (a pending user has no role yet).
	g.GET("/pending", (controllers.Access{Controller: a.ctrl}).Pending)

	// ---- viewer: read-only console (all GET page/fragment/list routes) ----
	vr := g.Group("")
	// Permission, not rank: the role table decides, so a role created in the
	// console is a real grant and not a label.
	vr.Use(a.ctrl.Auth.RequirePermission())

	ov := controllers.Overview{Controller: a.ctrl}
	vr.GET("/", ov.App)
	vr.GET("/overview", ov.Fragment)

	st := controllers.Stacks{Controller: a.ctrl}
	vr.GET("/stacks", st.List)
	vr.GET("/stacks/:name", st.Show)
	vr.GET("/stacks/:name/revisions/:rev", st.ShowRevision)
	vr.GET("/stacks/:name/backups", st.ShowBackups)

	svc := controllers.Services{Controller: a.ctrl}
	vr.GET("/services", svc.List)
	vr.GET("/services/:stack/:service/tasks", svc.Tasks)
	vr.GET("/services/:stack/:service/logs", svc.Logs)

	// ---- observability: bounded read-only cluster telemetry ----
	// The page and its fragments are viewer-level reads. Every number they show
	// comes from the daemon API, so the console holds no backend credential and
	// the daemon's bearer + role + stack-scope rules stay the single gate.
	obs := controllers.Observability{Controller: a.ctrl}
	vr.GET("/observability", obs.Page)
	vr.GET("/observability/summary", obs.Summary)
	vr.GET("/observability/evidence", obs.Evidence)
	vr.GET("/observability/traces", obs.Traces)

	// Platform-managed services (edge/traefik/observability/backup/sso) live on
	// their own read-only page, apart from the customer app services.
	pf := controllers.Platform{Controller: a.ctrl}
	vr.GET("/platform", pf.List)

	scc := controllers.StackConfigs{Controller: a.ctrl}
	vr.GET("/stacks/:name/config", scc.Page)
	vr.GET("/stacks/:name/configs/new", scc.ConfigNew)
	vr.GET("/stacks/:name/configs/edit/:config_name", scc.ConfigEdit)
	vr.GET("/stacks/:name/secrets/new", scc.SecretNew)
	vr.GET("/stacks/:name/secrets/edit/:secret_name", scc.SecretEdit)

	bk := controllers.Backups{Controller: a.ctrl}
	vr.GET("/backups", bk.List)
	vr.GET("/backups/:id/files", bk.Browse)

	dp := controllers.Deploy{Controller: a.ctrl}
	vr.GET("/deploy", dp.Page)

	stt := controllers.Settings{Controller: a.ctrl}
	vr.GET("/settings", stt.Page)
	// Cluster-scope configs/secrets: the pages are viewable, the form pages
	// render into the modal, and the mutations live in the operator group.
	vr.GET("/settings/configs/new", stt.ConfigNew)
	vr.GET("/settings/configs/edit/:name", stt.ConfigEdit)
	vr.GET("/settings/secrets/new", stt.SecretNew)
	// Service-scope items for a stack the operator types: the cluster-scope forms
	// above create items with no stack, and the per-stack forms live on a stack
	// page that only exists after a successful deploy.
	vr.GET("/settings/secrets/for-stack", stt.SecretForStack)
	vr.GET("/settings/configs/for-stack", stt.ConfigForStack)
	vr.GET("/settings/secrets/edit/:name", stt.SecretEdit)
	// Rendered configs embed the OpenObserve root Basic-auth value and the
	// session cookie, so the CONTENT is operator-only (not viewer). The
	// viewer group keeps the rendered LIST on the settings page, but not the
	// rendered content modal.

	// The runners panel is a read for any signed-in user: it is the cluster's CI
	// state, and the node picker's save / kill / restart are operator actions.
	rnr := controllers.Runners{Controller: a.ctrl}
	vr.GET("/runners", rnr.Page)

	// The CI board is a READ of what GitHub says about every repo's latest run:
	// any signed-in user may look, and nothing here acts on a run.
	vr.GET("/ci", controllers.CI{Controller: a.ctrl}.Page)

	tlsC := controllers.TLS{Controller: a.ctrl}
	vr.GET("/tls", tlsC.Page)
	vr.GET("/tls/site/new", tlsC.SiteNew)
	vr.GET("/tls/hosts/new", tlsC.HostNew)

	wh := controllers.Webhooks{Controller: a.ctrl}
	vr.GET("/webhooks", wh.Page)
	vr.GET("/webhooks/:source/deliveries", wh.Deliveries)

	usg := controllers.Usage{Controller: a.ctrl}
	vr.GET("/usage", usg.Page)

	inv := controllers.Inventory{Controller: a.ctrl}
	vr.GET("/inventory", inv.Page)
	vr.GET("/inventory/retag/:kind/:name", inv.RetagForm)

	// ---- operator: mutations (sync/rollback/remove, service ops, backups,
	// deploy submit, configs/secrets edits, tls, webhooks) ----
	op := g.Group("")
	op.Use(a.ctrl.Auth.RequirePermission())

	op.POST("/stacks/:name/sync", st.Sync)
	op.POST("/stacks/:name/rollback", st.Rollback)
	op.POST("/stacks/:name/move", st.Move)
	op.POST("/stacks/:name/ack", st.AckFailover)
	op.POST("/stacks/:name/remove", st.Remove)

	op.POST("/services/:stack/:service/restart", svc.Restart)
	op.POST("/services/:stack/:service/exec", svc.Exec)

	// Interactive terminal (L3): a standalone xterm page + its websocket
	// relay. Operator-only — an interactive shell in a container is a
	// mutation, not a read. The page renders outside the app shell (full
	// viewport), so it gets its own route here rather than a fragment.
	tm := controllers.Terminal{Controller: a.ctrl}
	op.GET("/stacks/:name/terminal", tm.Page)
	op.GET("/stacks/:name/terminal/ws", tm.WS)
	// The on-demand shell: a throwaway container on the daemon's own node, joined to the stack's
	// networks with its secrets and configs, destroyed when the socket closes. This is what makes a
	// terminal reach a container that lives on another node than the console's daemon.
	// A write, not a view: it creates a container on the leader with the stack's secrets mounted.
	// GET made it reachable by a link, an <img>, or a same-site GET from a compromised app (H4 of the
	// 2026-11-21 audit). The console's Origin/Referer guard covers POST; it exempts GET by design.
	op.POST("/stacks/:name/shell", tm.ShellPage)
	op.GET("/shells/:id/ws", tm.ShellWS)
	op.POST("/shells/:id/report", tm.ShellReport)
	// The page beacons the browser's reason for a failed handshake; it is a diagnostic, not an
	// action, so it is POST but goes nowhere near cluster state.
	op.POST("/stacks/:name/terminal/report", tm.Report)

	nd := controllers.Nodes{Controller: a.ctrl}
	op.POST("/nodes/:hostname/storage", nd.Promote)
	op.POST("/nodes/:hostname/adopt", nd.Adopt)
	op.DELETE("/nodes/:hostname/storage", nd.Demote)

	op.POST("/stacks/:name/configs/add", scc.AddConfig)
	op.POST("/stacks/:name/configs/edit", scc.EditConfig)
	op.POST("/stacks/:name/configs/rollback/:config_name/:version_id", scc.RollbackConfig)
	op.POST("/stacks/:name/configs/remove/:config_name", scc.RemoveConfig)
	op.POST("/stacks/:name/secrets/add", scc.AddSecret)
	op.POST("/stacks/:name/secrets/edit", scc.EditSecret)
	op.POST("/stacks/:name/secrets/remove/:secret_name", scc.RemoveSecret)
	op.GET("/stacks/:name/secrets/reveal/:secret_name", scc.RevealSecret)

	op.POST("/backups", bk.Create)
	op.POST("/backups/platform", bk.Platform)
	op.POST("/backups/:id/restore", bk.Restore)

	op.POST("/deploy", dp.Submit)

	op.POST("/settings/configs/add", stt.AddConfig)
	op.POST("/settings/configs/edit", stt.EditConfig)
	op.POST("/settings/configs/rollback/:name/:version_id", stt.RollbackConfig)
	op.POST("/settings/configs/remove/:name", stt.RemoveConfig)
	op.POST("/settings/secrets/add", stt.AddSecret)
	op.POST("/settings/secrets/edit", stt.EditSecret)
	op.POST("/settings/secrets/remove/:name", stt.RemoveSecret)
	op.GET("/settings/secrets/reveal/:name", stt.RevealSecret)
	// The GitHub App Test button mints a token, so it is a mutation guarded by
	// the operator role (the card itself is readable by any signed-in user).
	op.POST("/settings/github/test", stt.GitHubTest)
	// Storing or rotating the App private key is a credential write: operator
	// only, and the controller refuses a cleartext browser hop on top of that.
	op.POST("/settings/github/app", stt.GitHubAppSet)
	// Runner mutations live next to the settings surface they change: killing a
	// runner fails a job and removing a node from the picker de-registers its
	// runner, so both are operator work, not reads.
	op.POST("/runners/nodes", rnr.SaveNodes)
	op.POST("/runners/restart-all", rnr.RestartAll)
	op.POST("/runners/:name/kill", rnr.Kill)
	op.POST("/runners/:name/restart", rnr.Restart)
	// Rendered config content is operator-only (embeds root credentials).
	op.GET("/settings/rendered/:name", stt.RenderedGet)

	op.POST("/inventory/retag", inv.Retag)
	op.POST("/inventory/remove/:kind/:name", inv.Remove)

	op.POST("/tls", tlsC.Add)
	op.POST("/tls/site", tlsC.SetSite)
	op.POST("/tls/remove/:host", tlsC.Remove)

	op.POST("/webhooks", wh.Add)
	op.POST("/webhooks/remove/:source", wh.Remove)

	// ---- admin: API keys, settings save/apply, and the users CRUD ----
	ad := g.Group("")
	ad.Use(a.ctrl.Auth.RequirePermission())

	ak := controllers.APIKeys{Controller: a.ctrl}
	ad.GET("/apikeys", ak.Page)
	ad.POST("/apikeys", ak.Add)
	ad.POST("/apikeys/remove/:id", ak.Remove)

	ad.POST("/settings", stt.Save)
	ad.POST("/settings/apply", stt.Apply)
	ad.GET("/settings/cluster", stt.ClusterSettingsPage)
	ad.POST("/settings/cluster", stt.ClusterSettingsSave)

	us := controllers.Users{Controller: a.ctrl}
	ad.GET("/users", us.List)
	ad.GET("/users/new", us.New)
	ad.GET("/users/edit/:id", us.Edit)
	ad.POST("/users/add", us.Create)
	ad.POST("/users/edit", us.EditSave)
	ad.POST("/users/remove/:id", us.Remove)
	// SSO identities waiting for a role: approving one is an account decision,
	// so it sits with the rest of the account surface (admin only).
	ad.POST("/users/approve", us.Approve)
	ad.POST("/users/reject", us.Reject)

	// Roles are data: the page that defines them sits with the accounts they are
	// assigned to.
	rl := controllers.Roles{Controller: a.ctrl}
	ad.GET("/roles", rl.List)
	ad.GET("/roles/new", rl.New)
	ad.POST("/roles/add", rl.Create)
	ad.GET("/roles/edit/:name", rl.Edit)
	ad.POST("/roles/edit", rl.EditSave)
	ad.POST("/roles/remove/:name", rl.Remove)
}

// Handler returns a gin engine with every UI route. The edge service mounts
// these into its combined router instead; this is used standalone by tests.
func (a *App) Handler() http.Handler {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	a.Mount(r)
	return r
}

// sessionSecretFor returns the console session secret to use, generating and
// persisting a random 32-byte secret in the UI store when none exists yet.
// A persisted secret is stable across reloads and never the forgeable
// built-in default. Login-disabled callers never reach this path.
func sessionSecretFor(st *store.Store, ctx context.Context) ([]byte, error) {
	if existing, err := st.Setting(ctx, store.KeySessionSecret); err == nil && existing != "" {
		return []byte(existing), nil
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate session secret: %w", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(raw)
	if err := st.SetSetting(ctx, store.KeySessionSecret, secret); err != nil {
		return nil, fmt.Errorf("persist session secret: %w", err)
	}
	return []byte(secret), nil
}

// bootstrapUsers seeds the initial login. If env user/pass are set, that user
// is created once (password pre-set, admin role). Otherwise the first-run
// /web/setup page creates the first admin account (username + password) when
// there are no users — no placeholder is pre-created. When login is disabled
// (EDGE_LOGIN_DISABLED) no user rows are created at all — Traefik's admin-auth
// is the only gate, and the user CRUD + setup pages are hidden.
func bootstrapUsers(ctx context.Context, st *store.Store, cfg Config) error {
	if cfg.LoginDisabled {
		return nil
	}
	if cfg.EnvUser != "" && cfg.EnvPass != "" {
		if controllers.PasswordTooLong(cfg.EnvPass) {
			return fmt.Errorf("PMCLUSTER_UI_PASS exceeds %d bytes (the bcrypt limit)", controllers.MaxPasswordBytes)
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(cfg.EnvPass), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		_, err = st.CreateEnvUser(ctx, cfg.EnvUser, string(hash))
		return err
	}
	return nil
}

// Run serves the UI on a standalone listener until ctx is cancelled, then shuts
// down gracefully. (In the edge service the UI shares the engine with the
// proxy instead of calling this directly.)
func (a *App) Run(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		err := srv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			errCh <- nil
		} else {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = a.Store.Close()
		return srv.Shutdown(sctx)
	case err := <-errCh:
		_ = a.Store.Close()
		return err
	}
}
