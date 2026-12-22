package ui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/store"
)

// fakeDaemon simulates the pmcluster /api endpoints the UI drives. It returns
// canned JSON matching the real shapes (see internal/api).
func fakeDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body) //nolint:errcheck
	}

	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pmc_test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		write(w, `{"id":1,"name":"cli"}`)
	})
	mux.HandleFunc("/api/cluster/info", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"node_name":"mgr","server_version":"28","os":"linux","arch":"amd64","cpus":8,"memory_bytes":8589934592,"swarm":{"state":"active","control_available":true,"managers":1,"nodes":2}}`)
	})
	mux.HandleFunc("/api/nodes", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"nodes":[{"hostname":"manager-1","role":"manager","status":"ready","is_leader":true,"engine_version":"28.5"}]}`)
	})

	mux.HandleFunc("/api/stacks", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			write(w, `{"stacks":[{"name":"demo","current_revision":3,"repo_url":"https://example.com/demo","created_at":1,"updated_at":2}]}`)
		default:
			write(w, `{"stack":"demo","revision":3}`)
		}
	})

	mux.HandleFunc("/api/stacks/demo", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		write(w, `{"stack":{"name":"demo","current_revision":3,"repo_url":"https://example.com/demo","last_error":[{"revision":3,"error":"docker stack deploy (depends_on level 1): boom","created_at":20}]},"revisions":[{"revision":3,"created_at":30,"error":"docker stack deploy (depends_on level 1): boom"},{"revision":2,"created_at":20}],"last_backup":{"status":"succeeded","started_at":25}}`)
	})
	mux.HandleFunc("/api/stacks/demo/revisions/3", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"stack":"demo","revision":3,"created_at":30,"source_yaml":"app: demo\nversion: v3\n","rendered_yaml":"services:\n  demo:\n","payload":"{}"}`)
	})

	mux.HandleFunc("/api/stacks/demo/rollback", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"stack":"demo","new_revision":3,"rolled_back_to":2}`)
	})

	mux.HandleFunc("/api/stacks/demo/sync", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"stack":"demo","revision":4,"changed":true}`)
	})

	mux.HandleFunc("/api/stacks/demo/backups", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"backups":[{"id":9,"status":"succeeded","stack_name":"demo","revision":3,"archive_paths":["a.tar.gz"],"started_at":10,"finished_at":11}]}`)
	})

	mux.HandleFunc("/api/backups", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			write(w, `{"id":10,"status":"running","stack_name":"","revision":0,"archive_paths":[],"started_at":50,"finished_at":0}`)
		default:
			write(w, `{"backups":[{"id":9,"status":"succeeded","stack_name":"demo","revision":3,"archive_paths":["a.tar.gz"],"started_at":10,"finished_at":11}]}`)
		}
	})

	mux.HandleFunc("/api/webhooks", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			write(w, `{"source":"github","secret":"the-one-time-secret-value"}`)
		default:
			write(w, `{"webhooks":[{"source":"github","description":"bookfair ci","created_at":55}]}`)
		}
	})
	mux.HandleFunc("/api/webhooks/github", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("/api/api_keys", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			write(w, `{"id":2,"name":"ci","token":"pmc_tokenabc"}`)
		default:
			write(w, `{"keys":[{"id":1,"name":"admin","created_at":40}]}`)
		}
	})
	mux.HandleFunc("/api/api_keys/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("/api/cluster/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"settings":{"domain":"example.com","log_level":"debug"}}`) //nolint:errcheck
			return
		}
		io.WriteString(w, `{"settings":{"domain":"example.com","volume_root":"/var/stack/data","log_level":"debug"}}`) //nolint:errcheck
	})

	mux.HandleFunc("/api/secrets", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			write(w, `{"id":7,"scope":"service","name":"db_pass","hash":"a1b2c3"}`)
		default:
			// One cluster-scope row and one service-scope row, with names that
			// cannot be confused: the stack page must never print site_cert,
			// and Inventory → Platform must never print demo_db_pass.
			write(w, `{"secrets":[{"id":6,"scope":"cluster","name":"site_cert","hash":"abc123","created_at":60},{"id":7,"scope":"service","stack":"demo","name":"demo_db_pass","hash":"d1e2f3","created_at":61}]}`)
		}
	})
	mux.HandleFunc("/api/secrets/db_pass", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			write(w, `{"name":"db_pass","hash":"z9"}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/secrets/db_pass/value", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"name":"db_pass","value":"the-decrypted-value"}`)
	})

	mux.HandleFunc("/api/configs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			write(w, `{"id":3,"scope":"service","name":"nginx_conf","kind":"file","version":"v0.2.30","hash":"h1","created_at":70,"updated_at":70}`)
		default:
			// Two service-scope rows (one attached to demo, one shared) and one
			// cluster-scope row. The scope split on Inventory, and the stack
			// page's scope guard, are asserted by name against these.
			write(w, `{"configs":[{"id":2,"scope":"service","name":"app_env","kind":"env","version":"v0.2.30","hash":"h2","created_at":65,"updated_at":66},{"id":3,"scope":"service","stack":"demo","name":"demo_app_config","kind":"file","version":"v0.2.30","hash":"h3","created_at":65,"updated_at":66},{"id":9,"scope":"cluster","name":"traefik-dynamic","kind":"template","version":"v0.2.40","hash":"h9","rendered":true,"created_at":65,"updated_at":66}]}`)
		}
	})
	mux.HandleFunc("/api/configs/app_env", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/secrets/demo_db_pass", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/configs/app_env/stack", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"name":"app_env","scope":"service","stack":"demo"}`)
	})
	mux.HandleFunc("/api/secrets/demo_db_pass/stack", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"name":"demo_db_pass","scope":"service","stack":"demo"}`)
	})
	mux.HandleFunc("/api/configs/nginx_conf", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			write(w, `{"name":"nginx_conf","hash":"h1-new"}`)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			write(w, `{"id":3,"scope":"service","name":"nginx_conf","kind":"file","version":"v0.2.30","hash":"h1","created_at":70,"updated_at":70,"content":"worker_processes 4;"}`)
		}
	})
	mux.HandleFunc("/api/configs/nginx_conf/versions", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"versions":[{"id":2,"hash":"h0","created_at":68},{"id":1,"hash":"h-1","created_at":60}]}`)
	})
	mux.HandleFunc("/api/configs/nginx_conf/rollback", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"name":"nginx_conf","hash":"h0","rolled_back_to":2}`)
	})
	mux.HandleFunc("/api/update", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"otel_config":"pmcluster_otel_config_v034","traefik_config":"pmcluster_traefik_dynamic_v044","cert_secret":"cert_v041","key_secret":"key_v041","edge_config":"pmcluster_edge_v005","stacks_deployed":["infra"]}`)
	})
	mux.HandleFunc("/api/cluster/rendered", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"configs":[{"name":"traefik-dynamic","content":"tls:\n  certificates: []\n"},{"name":"infra-stack","content":"version: \"3.9\"\nservices:\n  traefik:\n    image: traefik:v3.6.5\n"}]}`)
	})

	siteSoon := time.Now().AddDate(0, 0, 10).UTC().Format(time.RFC3339)
	siteFar := time.Now().AddDate(1, 0, 0).UTC().Format(time.RFC3339)
	mux.HandleFunc("/api/tls/site", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			write(w, `{"domain":"example.com","cert_secret":"cert_v041","key_secret":"key_v041","not_before":"2026-09-01T00:00:00Z","not_after":"`+siteFar+`","sans":["example.com","*.example.com"],"cert_hash":"cafe1234","key_hash":"beef5678","created_at":"2026-09-12T00:00:00Z","updated_at":"2026-09-16T00:00:00Z"}`)
		default:
			write(w, `{"domain":"example.com","cert_secret":"cert_v041","key_secret":"key_v041","not_before":"2026-09-01T00:00:00Z","not_after":"`+siteSoon+`","sans":["example.com"],"cert_hash":"cafe1234","key_hash":"beef5678","created_at":"2026-09-12T00:00:00Z","updated_at":"2026-09-16T00:00:00Z"}`)
		}
	})
	mux.HandleFunc("/api/tls/hosts", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"hosts":[{"host":"bookfair.example.com","sans":["bookfair.example.com","www.example.com"],"not_after":"`+siteFar+`","not_before":"2026-01-01T00:00:00Z","cert_secret":"hostcert-bookfair-com_v001","key_secret":"hostkey-bookfair-com_v001","cert_hash":"aa11","key_hash":"bb22","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}]}`)
	})
	mux.HandleFunc("/api/tls/hosts/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			write(w, `{"host":"bookfair.example.com","sans":["bookfair.example.com"],"not_after":"`+siteFar+`","not_before":"2026-01-01T00:00:00Z","cert_secret":"hostcert-bookfair-com_v001","key_secret":"hostkey-bookfair-com_v001","cert_hash":"aa11","key_hash":"bb22","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})

	// Service ops (the Portainer replacement).
	mux.HandleFunc("/api/services", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"services":[{"name":"demo_web","stack":"demo","replicas":2,"desired":2,"image":"ghcr.io/nextrum-sy/demo:1.0","mode":"replicated","updated":70,"image_created":1788000000},{"name":"infra_traefik","stack":"infra","replicas":1,"desired":1,"image":"traefik:v3","mode":"global","updated":71,"platform":true}]}`)
	})
	mux.HandleFunc("/api/services/demo", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"services":[{"name":"demo_web","stack":"demo","replicas":2,"desired":2,"image":"ghcr.io/nextrum-sy/demo:1.0","mode":"replicated","updated":70}]}`)
	})
	mux.HandleFunc("/api/services/demo/web/tasks", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"service":"demo_web","tasks":[{"task_id":"t1","node":"mgr","slot":1,"state":"running","error":"","started_at":65,"finished_at":0}]}`)
	})
	mux.HandleFunc("/api/services/demo/web/logs", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"service":"demo_web","logs":[{"stream":"stdout","line":"listening on :8080"}]}`)
	})
	mux.HandleFunc("/api/services/demo/web/restart", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"service":"demo_web","restarted":true}`)
	})
	mux.HandleFunc("/api/services/demo/web/exec", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"service":"demo_web","exit_code":0,"stdout":"root","stderr":""}`)
	})
	return httptest.NewServer(mux)
}

func newTestApp(t *testing.T, daemon *httptest.Server) *App {
	t.Helper()
	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = daemon.URL
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	return app
}

// doRequest performs a request against the app router, keeping a cookie jar so
// session state flows between calls. nonRedirects requests are returned as-is.
func doRequest(t *testing.T, app *App, method, path string, body string, jar map[string]*http.Cookie) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://x"+path, rd)
	// A real browser sends an Origin on state-changing requests; simulate it so
	// the CSRF guard sees a same-origin POST (matching the request host "x").
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodDelete {
		req.Header.Set("Origin", "http://x")
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if ck, ok := jar[app.Auth.CookieName()]; ok {
		req.AddCookie(ck)
	}
	rr := httptest.NewRecorder()
	app.Handler().ServeHTTP(rr, req)
	for _, c := range rr.Result().Cookies() {
		jar[c.Name] = c
	}
	return rr.Result()
}

// doRequestWithHeaders is doRequest plus identity headers — how an SSO request
// arrives at the console, after oauth2-proxy has authenticated it.
// doPostFormWithHeaders is the SSO-gated equivalent of a form submit: identity
// headers plus a url-encoded body, which is exactly what the browser sends.
func doPostFormWithHeaders(t *testing.T, app *App, path string, headers map[string]string, jar map[string]*http.Cookie, form url.Values) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if ck, ok := jar[app.Auth.CookieName()]; ok {
		req.AddCookie(ck)
	}
	rr := httptest.NewRecorder()
	app.Handler().ServeHTTP(rr, req)
	resp := rr.Result()
	for _, ck := range resp.Cookies() {
		jar[ck.Name] = ck
	}
	return resp
}

func doRequestWithHeaders(t *testing.T, app *App, method, path string, headers map[string]string, jar map[string]*http.Cookie) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if ck, ok := jar[app.Auth.CookieName()]; ok {
		req.AddCookie(ck)
	}
	rr := httptest.NewRecorder()
	app.Handler().ServeHTTP(rr, req)
	for _, c := range rr.Result().Cookies() {
		jar[c.Name] = c
	}
	return rr.Result()
}

func TestBootstrap_Setup_Login_Overview(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()

	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	resp := doRequest(t, app, http.MethodGet, "/web/setup", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /setup = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Create the admin account") {
		t.Errorf("setup page missing prompt, got: %s", body)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/setup",
		"username=admin&password=supersecret&confirm=supersecret", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /setup = %d, want 200", resp.StatusCode)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=wrong", jar)
	// v2 voice: the copy says the pair does not match instead of calling the operator's
	// input "invalid", and the failure must render as an alert rather than only in a title.
	badLogin := readBody(t, resp)
	if resp.StatusCode != http.StatusOK ||
		!strings.Contains(badLogin, "do not match") || !strings.Contains(badLogin, `role="alert"`) {
		t.Errorf("bad login should show an error")
	}

	resp = doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("POST /login = %d, want 302", resp.StatusCode)
	}
	cookied := len(jar[app.Auth.CookieName()].Value) > 0
	if !cookied {
		t.Fatalf("no session cookie issued after login")
	}

	delete(jar, app.Auth.CookieName())
	resp = doRequest(t, app, http.MethodGet, "/web/overview", "", jar)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/web/login" {
		t.Errorf("unauth /overview should redirect to /login")
	}
	doRequest(t, app, http.MethodGet, "/web/overview", "", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp = doRequest(t, app, http.MethodGet, "/web/overview", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /overview = %d, want 200", resp.StatusCode)
	}
	b := readBody(t, resp)
	for _, want := range []string{"manager-1", "Cluster Overview", "8"} {
		if !strings.Contains(b, want) {
			t.Errorf("overview missing %q", want)
		}
	}
}

func TestDeploy_SendsManifest(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	form := url.Values{"app_name": {"demo"}, "manifest": {"app: demo\nversion: v1\n"}}
	resp := doRequest(t, app, http.MethodPost, "/web/deploy", form.Encode(), jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /deploy = %d, want 200", resp.StatusCode)
	}
	b := readBody(t, resp)
	if !strings.Contains(b, "revision 3") {
		t.Errorf("deploy result not shown, got: %s", b)
	}
}

func TestSettings_RoundTrip(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodPost, "/web/settings",
		"api_url=http://override:9999&api_token=pmc_overridden", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /settings = %d, want 200", resp.StatusCode)
	}
	if app.API.Configured() != true {
		t.Errorf("API should still be configured")
	}
}

// TestAllControllers exercises every UI route, which drives every pmapi client
// method (Me, ClusterInfo, Nodes, ListStacks, Stack, Revision, Deploy,
// Rollback, ListBackups, CreateBackup, ListStackBackups) and every controller.
func TestAllControllers(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	login := func() {
		doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
		doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)
	}

	assertFragment := func(method, path, body string, want ...string) string {
		t.Helper()
		resp := doRequest(t, app, method, path, body, jar)
		b := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d, want 200; body: %s", method, path, resp.StatusCode, b)
		}
		for _, w := range want {
			if !strings.Contains(b, w) {
				t.Errorf("%s %s missing %q; got: %s", method, path, w, b)
			}
		}
		return b
	}

	login()

	assertFragment(http.MethodGet, "/web/", "", "Poor Man's", "Overview", "Log out")
	assertFragment(http.MethodGet, "/web/overview", "", "manager-1", "Cluster Overview")

	assertFragment(http.MethodGet, "/web/stacks", "", "Stacks", "demo", "3")
	// The demo stack's only deficit is a completed run-once migration job
	// (0 running of 1 desired) — it must not read as degraded: the list
	// shows the healthy 2/2 and the stack state is "running".
	assertFragment(http.MethodGet, "/web/stacks", "", "Running 2/2")
	// The stack detail is its own page: the head carries the stack name and the
	// page shows the stack's services (replica health), its last backup and its
	// revision history.
	assertFragment(http.MethodGet, "/web/stacks/demo", "", `dir="ltr">demo<`, "Services in This Stack", "web", "Running 2/2", "Last Backup", "succeeded", "Revision History", "Deploy failed", "docker stack deploy (depends_on level 1): boom")
	assertFragment(http.MethodGet, "/web/stacks/demo/revisions/3", "", "Revision 3 · demo", "Source Manifest")
	// The per-stack backups route hands the operator to the backups page, which owns
	// listing and filtering them, instead of the stacks controller building another
	// page's model. A redirect is the contract, so assert it rather than a rendered list.
	if redirected := doRequest(t, app, http.MethodGet, "/web/stacks/demo/backups", "", jar); redirected.StatusCode != http.StatusFound {
		t.Errorf("GET /web/stacks/demo/backups = %d, want 302 (/web/backups)", redirected.StatusCode)
	}

	// A mutation answer is asserted on the stack name in the page head and the
	// flash message, not on an in-body "Stack · name" heading that no longer exists.
	assertFragment(http.MethodPost, "/web/stacks/demo/rollback", "revision=2", `dir="ltr">demo<`,
		"Rolled back demo to revision 2 — recorded as revision 3.")
	assertFragment(http.MethodPost, "/web/stacks/demo/sync", "", `dir="ltr">demo<`,
		"Redeployed demo — revision 4.")
	assertFragment(http.MethodPost, "/web/stacks/demo/remove", "", "Stacks", "Stack demo deleted.")

	assertFragment(http.MethodPost, "/web/backups", "", "Backups", "Backup triggered.")

	assertFragment(http.MethodGet, "/web/deploy", "", "Deploy")
	assertFragment(http.MethodGet, "/web/settings", "", "Settings")

	// The platform page lists the platform-managed services (ingress here) and
	// keeps them off the customer app surface.
	assertFragment(http.MethodGet, "/web/platform", "", "Platform Services", "traefik:v3")

	// Inventory is two tabs: Stacks lists the service-scope rows (its own plus
	// the shared ones), Platform lists the cluster-scope rows. Only the active
	// tab renders, so neither scope can be mistaken for the other.
	b := assertFragment(http.MethodGet, "/web/inventory", "",
		"inventory", "Stacks", "Platform",
		"app_env", "demo_app_config", "demo_db_pass")
	for _, leaked := range []string{"traefik-dynamic", "site_cert"} {
		if strings.Contains(b, leaked) {
			t.Errorf("inventory Stacks tab leaked the platform row %q", leaked)
		}
	}
	b = assertFragment(http.MethodGet, "/web/inventory?tab=platform", "",
		"traefik-dynamic", "site_cert", `hx-get="/web/settings/rendered/traefik-dynamic"`)
	for _, leaked := range []string{"app_env", "demo_app_config", "demo_db_pass"} {
		if strings.Contains(b, leaked) {
			t.Errorf("inventory Platform tab leaked the stack row %q", leaked)
		}
	}

	resp := doRequest(t, app, http.MethodPost, "/web/logout", "", jar)
	if resp.StatusCode != http.StatusFound {
		t.Errorf("POST /logout = %d, want 302", resp.StatusCode)
	}
	if len(jar[app.Auth.CookieName()].Value) != 0 {
		t.Error("logout did not clear the session cookie")
	}

	delete(jar, app.Auth.CookieName())
	resp = doRequest(t, app, http.MethodGet, "/web/stacks", "", jar)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/web/login" {
		t.Errorf("unauth /stacks should redirect to /login")
	}
}

// hxPost sends a form POST as htmx would (HX-Request set) and returns the body.
func hxPost(t *testing.T, app *App, path, body string, jar map[string]*http.Cookie) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://x"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://x") // same-origin, as the browser sends
	req.Header.Set("HX-Request", "true")
	if ck, ok := jar[app.Auth.CookieName()]; ok {
		req.AddCookie(ck)
	}
	rr := httptest.NewRecorder()
	app.Handler().ServeHTTP(rr, req)
	for _, c := range rr.Result().Cookies() {
		jar[c.Name] = c
	}
	return rr.Result(), rr.Body.String()
}

// TestWebhookCreateOpensSecretInDialog pins where the one-time secret appears.
// The create form sits at the bottom of the Webhooks page; swapping the whole
// view with the secret in a panel at the top left it above the fold and people
// lost the only copy. The htmx response must instead be a dialog fragment for
// #modal-body, with the list behind refreshed out-of-band and no page banner
// telling the operator to copy a secret that is only in the dialog.
func TestWebhookCreateOpensSecretInDialog(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp, b := hxPost(t, app, "/web/webhooks", "source=github&description=bookfair ci", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HX POST /web/webhooks = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		`id="wh-secret"`,
		`the-one-time-secret-value`,
		`data-copy="the-one-time-secret-value"`,
		`Copy secret`,
		`onclick="closeModal()"`,
		`hx-swap-oob="innerHTML:#view"`,
		`bookfair ci`, // the refreshed list carries the source's description
	} {
		if !strings.Contains(b, want) {
			t.Errorf("htmx webhook create missing %q; got: %s", want, b)
		}
	}
	// The response is the dialog content, not the page: the page comes back
	// only inside the out-of-band swap.
	beforeOOB, _, ok := strings.Cut(b, `hx-swap-oob="innerHTML:#view"`)
	if !ok {
		t.Fatalf("htmx webhook create has no out-of-band view refresh; got: %s", b)
	}
	if strings.Contains(beforeOOB, `class="page-head"`) {
		t.Errorf("the dialog fragment is a whole page; the secret would land at the top of the view again")
	}
	if !strings.Contains(b, `class="page-head"`) {
		t.Errorf("the out-of-band refresh did not render the page")
	}
	// The page behind the dialog must not carry the success banner: once the
	// dialog is closed it would tell the operator to copy a secret that is gone.
	if strings.Contains(b, "Copy the shared secret now") {
		t.Errorf("success banner outlives the dialog; got: %s", b)
	}

	// A validation error answers in the same dialog and does not touch the list.
	resp, b = hxPost(t, app, "/web/webhooks", "source=", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HX POST /web/webhooks (empty source) = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(b, "A source name is required") {
		t.Errorf("empty-source error missing from dialog; got: %s", b)
	}
	if strings.Contains(b, `hx-swap-oob`) {
		t.Errorf("a failed create refreshed the page behind the dialog; got: %s", b)
	}
}

// TestWebhookPageRendersConsoleHostEndpoint checks the URL the page hands the
// operator is the host the edge actually routes /webhook/ on, pmcluster.<domain>
// — not the bare cluster domain, which serves only the applications.
func TestWebhookPageRendersConsoleHostEndpoint(t *testing.T) {
	t.Setenv("PMCLUSTER_DOMAIN", "example.com")
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodGet, "/web/webhooks", "", jar)
	b := readBody(t, resp)
	if !strings.Contains(b, "https://pmcluster.example.com/webhook/") {
		t.Errorf("webhooks page does not show the console host as the receiver base; got: %s", b)
	}
	if strings.Contains(b, "https://example.com/webhook/") {
		t.Errorf("webhooks page still renders the bare cluster domain as the receiver; got: %s", b)
	}

	_, b = hxPost(t, app, "/web/webhooks", "source=github&description=bookfair ci", jar)
	if !strings.Contains(b, "POST https://pmcluster.example.com/webhook/github") {
		t.Errorf("created dialog does not show the console-host endpoint; got: %s", b)
	}
}

// TestWebhooksAndAPIKeys drives the Webhooks and API Keys controllers: list,
// create (surfacing the one-time secret/token), remove, and confirms the secret
// is NOT present on a subsequent list.
func TestWebhooksAndAPIKeys(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodGet, "/web/webhooks", "", jar)
	b := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /webhooks = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{"Webhook Keys", "github", "bookfair ci"} {
		if !strings.Contains(b, want) {
			t.Errorf("webhooks page missing %q; got: %s", want, b)
		}
	}

	resp = doRequest(t, app, http.MethodPost, "/web/webhooks", "source=github&description=bookfair ci", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /webhooks = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{"shown once", "the-one-time-secret-value", "Webhook source github created"} {
		if !strings.Contains(b, want) {
			t.Errorf("webhook create missing %q; got: %s", want, b)
		}
	}

	resp = doRequest(t, app, http.MethodPost, "/web/webhooks/remove/github", "", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /webhooks/remove/github = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(b, "Removed webhook source github") {
		t.Errorf("webhook remove missing confirmation; got: %s", b)
	}

	resp = doRequest(t, app, http.MethodGet, "/web/apikeys", "", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /apikeys = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(b, "admin") {
		t.Errorf("apikeys page missing admin; got: %s", b)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/apikeys", "name=ci", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /apikeys = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(b, "pmc_tokenabc") {
		t.Errorf("apikey create missing one-time token; got: %s", b)
	}
	if !strings.Contains(b, "shown once") {
		t.Errorf("apikey create missing 'shown once' hint; got: %s", b)
	}
	if !strings.Contains(b, "Copy token") {
		t.Errorf("apikey create missing copy button; got: %s", b)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/webhooks", "source=github&description=bookfair ci", jar)
	b = readBody(t, resp)
	if !strings.Contains(b, "Copy secret") {
		t.Errorf("webhook create missing copy button; got: %s", b)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/apikeys/remove/2", "", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /apikeys/remove/2 = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(b, "Removed API key 2") {
		t.Errorf("apikey remove missing confirmation; got: %s", b)
	}
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

// TestSecretsAndConfigs drives the Settings cluster-scope sections and the
// per-stack config page: list, create, edit, rollback, delete, secret reveal
// (with confirmation) and the apply-to-swarm update — exercising every new
// pmapi method (ListSecrets/CreateSecret/UpdateSecret/DeleteSecret/
// RevealSecret, ListConfigs/Config/CreateConfig/UpdateConfig/
// ConfigVersions/RollbackConfig/DeleteConfig, TriggerUpdate).
func TestSecretsAndConfigs(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	assertFragment := func(method, path, body string, want ...string) string {
		t.Helper()
		resp := doRequest(t, app, method, path, body, jar)
		b := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d, want 200; body: %s", method, path, resp.StatusCode, b)
		}
		for _, w := range want {
			if !strings.Contains(b, w) {
				t.Errorf("%s %s missing %q; got: %s", method, path, w, b)
			}
		}
		return b
	}

	// Settings no longer lists cluster-scope configs and secrets: they live in
	// Inventory → Platform now, and the page links there rather than printing a
	// second copy of the tables. Assert on the fixture names, so a list that
	// creeps back in is unambiguous.
	b := assertFragment(http.MethodGet, "/web/settings", "",
		"Settings", "Apply to swarm", `href="/web/inventory?tab=platform"`)
	for _, leaked := range []string{"site_cert", "traefik-dynamic", "demo_db_pass"} {
		if strings.Contains(b, leaked) {
			t.Errorf("settings page still lists the cluster-scope row %q", leaked)
		}
	}
	if strings.Contains(b, "topsecret") || strings.Contains(b, "abc123") {
		t.Errorf("secret value or hash leaked into the rendered page")
	}

	// Rendered configs view: the post-substitution YAML shown read-only.
	assertFragment(http.MethodGet, "/web/settings/rendered/traefik-dynamic", "",
		"Rendered Config", "traefik-dynamic", "tls:", "certificates: []")

	// Cluster config lifecycle — create/edit/rollback via modals.
	assertFragment(http.MethodPost, "/web/settings/configs/add",
		"name=nginx_conf&kind=file&content=worker_processes 4;",
		"Config nginx_conf created")

	assertFragment(http.MethodGet, "/web/settings/configs/edit/nginx_conf", "",
		"Edit config", "worker_processes 4;", "Version History", "h0",
		"/web/settings/configs/rollback/nginx_conf/2")

	assertFragment(http.MethodPost, "/web/settings/configs/edit",
		"name=nginx_conf&content=worker_processes 8;", "Config nginx_conf updated")

	assertFragment(http.MethodPost, "/web/settings/configs/rollback/nginx_conf/2", "",
		"Config nginx_conf rolled back to version 2")

	// Cluster secret lifecycle — value never leaks; reveal requires confirm.
	b = assertFragment(http.MethodPost, "/web/settings/secrets/add",
		"name=db_pass&value=topsecret", "Secret db_pass created")
	if strings.Contains(b, "topsecret") {
		t.Errorf("secret value leaked back into the rendered page")
	}

	assertFragment(http.MethodGet, "/web/settings/secrets/edit/db_pass", "",
		"Edit secret", "Editing <code>db_pass</code>")

	assertFragment(http.MethodPost, "/web/settings/secrets/edit",
		"name=db_pass&value=newvalue", "Secret db_pass updated")

	assertFragment(http.MethodGet, "/web/settings/secrets/reveal/db_pass", "",
		"Secret ·", "the-decrypted-value", "Copy value")

	assertFragment(http.MethodPost, "/web/settings/secrets/remove/db_pass", "", "Deleted secret db_pass.")

	// Apply to swarm triggers a cluster update via the daemon.
	assertFragment(http.MethodPost, "/web/settings/apply", "",
		"Cluster update applied", "infra")

	// Per-stack config & secrets page: its own service-scope rows plus the
	// shared (unattached) ones — and never a cluster-scope row. The fake daemon
	// ignores the scope filter and returns everything, so this asserts the
	// controller's own scope guard, not the daemon's.
	b = assertFragment(http.MethodGet, "/web/stacks/demo/config", "",
		"Config &amp; Secrets", "demo", "app_env", "demo_db_pass")
	for _, leaked := range []string{"traefik-dynamic", "site_cert"} {
		if strings.Contains(b, leaked) {
			t.Errorf("stack config page leaked the cluster-scope row %q", leaked)
		}
	}

	assertFragment(http.MethodPost, "/web/stacks/demo/configs/add",
		"name=demo_nginx_conf&kind=file&content=worker_processes 4;",
		"Config demo_nginx_conf created for stack demo")

	assertFragment(http.MethodGet, "/web/stacks/demo/configs/edit/nginx_conf", "",
		"Edit config", "worker_processes 4;", "h0",
		"/web/stacks/demo/configs/rollback/nginx_conf/2")

	assertFragment(http.MethodPost, "/web/stacks/demo/configs/edit",
		"name=nginx_conf&content=worker_processes 8;", "Config nginx_conf updated")

	// v2 copy names the noun first and keeps the passive voice ("X deleted"), which is
	// the same wording the settings page uses, so one action reads one way everywhere.
	assertFragment(http.MethodPost, "/web/stacks/demo/configs/remove/nginx_conf", "",
		"Config nginx_conf deleted.")

	b = assertFragment(http.MethodPost, "/web/stacks/demo/secrets/add",
		"name=demo_db&value=topsecret", "Secret demo_db created for stack demo")
	if strings.Contains(b, "topsecret") {
		t.Errorf("secret value leaked into the rendered page")
	}

	assertFragment(http.MethodGet, "/web/stacks/demo/secrets/edit/db_pass", "",
		"Edit secret", "Editing <code>db_pass</code>")

	assertFragment(http.MethodGet, "/web/stacks/demo/secrets/reveal/db_pass", "",
		"the-decrypted-value")

	assertFragment(http.MethodGet, "/web/stacks/demo/secrets/new", "",
		"Add Secret", "/web/stacks/demo/secrets/add")

	// v2 confirms through htmx (hx-confirm) so the prompt survives a partial swap, and
	// the copy names what is about to be exposed on screen.
	assertFragment(http.MethodGet, "/web/stacks/demo/config", "",
		`hx-confirm="Reveal the value of demo_db_pass?`)

	assertFragment(http.MethodPost, "/web/stacks/demo/secrets/remove/db_pass", "",
		"Secret db_pass deleted.")
}

func TestTLSMainAndHosts(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodGet, "/web/tls", "", jar)
	b := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /tls = %d, want 200; body: %s", resp.StatusCode, b)
	}
	for _, want := range []string{
		// v2 states the remaining life as a number of days instead of a vague
		// "expires soon", so the operator can judge the urgency.
		"Main certificate", "example.com", "days left",
		"Per-Host Certificates", "bookfair.example.com",
		"Upload / renew", "Add certificate",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("tls page missing %q; got: %s", want, b)
		}
	}

	resp = doRequest(t, app, http.MethodGet, "/web/tls/site/new", "", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /tls/site/new = %d, want 200; body: %s", resp.StatusCode, b)
	}
	for _, want := range []string{"Upload / Renew Main Certificate", `hx-post="/web/tls/site"`, `name="cert"`, `name="key"`} {
		if !strings.Contains(b, want) {
			t.Errorf("tls site form missing %q; got: %s", want, b)
		}
	}

	resp = doRequest(t, app, http.MethodGet, "/web/tls/hosts/new", "", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /tls/hosts/new = %d, want 200; body: %s", resp.StatusCode, b)
	}
	for _, want := range []string{"Add a Per-Host Certificate", `hx-post="/web/tls"`, `name="host"`} {
		if !strings.Contains(b, want) {
			t.Errorf("tls host form missing %q; got: %s", want, b)
		}
	}

	resp = doRequest(t, app, http.MethodPost, "/web/tls/site",
		"cert=-----BEGIN CERTIFICATE-----&key=-----BEGIN PRIVATE KEY-----", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /tls/site = %d, want 200; body: %s", resp.StatusCode, b)
	}
	// The v2 confirmation also says the proxy was reloaded, because a stored certificate
	// that Traefik has not picked up looks identical to one that works.
	if !strings.Contains(b, "Site certificate for example.com updated and Traefik refreshed.") {
		t.Errorf("tls site upload missing confirmation; got: %s", b)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/tls/site",
		"cert=-----BEGIN CERTIFICATE-----", jar)
	b = readBody(t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("POST /tls/site missing key = %d, want 422; body: %s", resp.StatusCode, b)
	}
	if !strings.Contains(b, "Certificate and private key are both required.") {
		t.Errorf("tls site missing-field error absent; got: %s", b)
	}

	resp = doRequest(t, app, http.MethodPost, "/web/tls",
		"host=bookfair.example.com&cert=-----BEGIN CERTIFICATE-----&key=-----BEGIN PRIVATE KEY-----", jar)
	b = readBody(t, resp)
	if !strings.Contains(b, "Certificate for bookfair.example.com stored and Traefik refreshed.") {
		t.Errorf("per-host add missing confirmation; got: %s", b)
	}
}

func TestServicesUI(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()

	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	// login
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	resp := doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login = %d, want 302", resp.StatusCode)
	}

	// services list
	resp = doRequest(t, app, http.MethodGet, "/web/services", "", jar)
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	// demo_web is a customer app service (main table); infra_traefik is a
	// platform service and is kept in the separated "Platform Services" section
	// as its unqualified name/image.
	if !strings.Contains(s, "demo_web") || !strings.Contains(s, "traefik:v3") {
		t.Errorf("services list missing rows; got: %s", s)
	}
	if !strings.Contains(s, "Platform Services") {
		t.Errorf("services list missing the platform section; got: %s", s)
	}
	// The replica pair lives inside the status pill ("Running 2/2"), as on the stacks list.
	if !strings.Contains(s, "demo") || !strings.Contains(s, "2/2") {
		t.Errorf("services list missing stack/replica info; got: %s", s)
	}
	// regression: a service whose local image is >30 days old renders the stale
	// pill via {{TF "services.image_stale" (N .ImageAge)}} without a template error
	// (the old {{T ...}} two-arg form panicked → 500 on the live console).
	if !strings.Contains(s, "days old") {
		t.Errorf("services list missing stale-image pill for demo_web; got: %s", s)
	}

	// tasks fragment for demo_web (unqualified: stack=demo, service=web)
	resp = doRequest(t, app, http.MethodGet, "/web/services/demo/web/tasks", "", jar)
	body, _ = io.ReadAll(resp.Body)
	s = string(body)
	// The state word comes from the shared dictionary, so it is capitalised like every
	// other status label ("Running") rather than the upstream lower-case fragment.
	if !strings.Contains(s, "t1") || !strings.Contains(s, "Running") {
		t.Errorf("tasks fragment missing task row; got: %s", s)
	}
	if !strings.Contains(s, "Restart") {
		t.Errorf("tasks fragment missing restart button; got: %s", s)
	}

	// logs fragment
	resp = doRequest(t, app, http.MethodGet, "/web/services/demo/web/logs", "", jar)
	body, _ = io.ReadAll(resp.Body)
	s = string(body)
	if !strings.Contains(s, "listening on :8080") {
		t.Errorf("logs fragment missing output; got: %s", s)
	}

	// exec
	resp = doRequest(t, app, http.MethodPost, "/web/services/demo/web/exec", "argv=whoami", jar)
	body, _ = io.ReadAll(resp.Body)
	s = string(body)
	if !strings.Contains(s, "root") {
		t.Errorf("exec fragment missing output; got: %s", s)
	}
}

// TestHistoryRestoreRendersAppShell covers the page that came back as raw HTML:
// when the operator pressed Back, HTMX re-requested the pushed URL WITH
// HX-Request set and replaced the whole document — so a fragment response
// produced a page with no <head>, no stylesheets and no sidebar. Measured on
// 2026-11-16 at /web/overview. History restore must be answered with a full page.
func TestHistoryRestoreRendersAppShell(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	for _, path := range []string{"/web/overview", "/web/stacks", "/web/settings"} {
		req := httptest.NewRequest(http.MethodGet, "http://x"+path, nil)
		// Both headers, exactly as HTMX sends them on Back/Forward.
		req.Header.Set("HX-Request", "true")
		req.Header.Set("HX-History-Restore-Request", "true")
		if ck, ok := jar[app.Auth.CookieName()]; ok {
			req.AddCookie(ck)
		}
		rr := httptest.NewRecorder()
		app.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("history restore on %s = %d, want 200", path, rr.Code)
		}
		body := rr.Body.String()
		for _, want := range []string{"<html", "web/static/base.css", `id="view"`} {
			if !strings.Contains(body, want) {
				t.Errorf("history restore on %s is not a full page: missing %q (got %d bytes starting %q)",
					path, want, len(body), body[:min(len(body), 80)])
			}
		}
	}
}

// TestFragmentRefreshRendersAppShell covers the deep-link refresh bug: a
// browser refresh on an HTMX fragment URL (e.g. /stacks) is a full page load
// (no HX-Request header) and must return the app shell with the fragment
// embedded in #view — styles and sidebar survive the refresh. HTMX partial
// loads (with HX-Request) must keep returning the bare fragment.
func TestFragmentRefreshRendersAppShell(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}

	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	fullPage := func(path string) string {
		t.Helper()
		resp := doRequest(t, app, http.MethodGet, path, "", jar)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
		return readBody(t, resp)
	}
	hxPartial := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://x"+path, nil)
		req.Header.Set("HX-Request", "true")
		if ck, ok := jar[app.Auth.CookieName()]; ok {
			req.AddCookie(ck)
		}
		rr := httptest.NewRecorder()
		app.Handler().ServeHTTP(rr, req)
		for _, c := range rr.Result().Cookies() {
			jar[c.Name] = c
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("HX GET %s = %d, want 200", path, rr.Code)
		}
		return rr.Body.String()
	}

	// Full page load of a fragment URL: app shell (style block + sidebar +
	// nav) wrapping the fragment content in #view.
	b := fullPage("/web/stacks")
	for _, want := range []string{
		// v2 links the stylesheets instead of inlining a <style> block: the shell's
		// own CSS is proved by the link, and the asset being served is checked in
		// TestLoginDisabled_PassThrough.
		`href="/web/static/base.css?v=`, "Poor Man's", "Overview", "Stacks", "Services",
		`id="view"`, "demo", "Log out",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("full-page GET /stacks missing %q", want)
		}
	}
	if strings.Contains(b, `<span hx-get="/web/overview" hx-trigger="load">`) {
		t.Errorf("full-page GET /stacks must not auto-load overview over the embedded fragment")
	}

	// HTMX partial load of the same URL: bare fragment, no shell.
	b = hxPartial("/web/stacks")
	for _, want := range []string{"demo", "Stacks"} {
		if !strings.Contains(b, want) {
			t.Errorf("HX GET /stacks missing %q", want)
		}
	}
	if strings.Contains(b, "<style>") || strings.Contains(b, "Poor Man's") {
		t.Errorf("HX GET /stacks should return the bare fragment, got the shell")
	}
}

// setupUsersAndLogin performs first-run setup (creates the admin) then logs in,
// returning the cookie jar. Extra users can be created via POST /web/users/add.
func setupUsersAndLogin(t *testing.T, app *App) map[string]*http.Cookie {
	t.Helper()
	jar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	resp := doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("admin login = %d, want 302", resp.StatusCode)
	}
	return jar
}

func addUser(t *testing.T, app *App, jar map[string]*http.Cookie, username, role, password string) {
	t.Helper()
	form := url.Values{"username": {username}, "role": {role}, "password": {password}}
	resp := doRequest(t, app, http.MethodPost, "/web/users/add", form.Encode(), jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add user %s = %d, want 200", username, resp.StatusCode)
	}
}

func loginAs(t *testing.T, app *App, username, password string) map[string]*http.Cookie {
	t.Helper()
	jar := map[string]*http.Cookie{}
	resp := doRequest(t, app, http.MethodPost, "/web/login", "username="+username+"&password="+password, jar)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login %s = %d, want 302 (body: %s)", username, resp.StatusCode, readBody(t, resp))
	}
	return jar
}

// TestCustomRoleGrantsExactlyWhatItSays — the point of roles as data: a role that
// grants only reads is refused where an operator would be allowed, and allowed
// exactly one step further than a viewer nowhere.
func TestCustomRoleGrantsExactlyWhatItSays(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	adminJar := setupUsersAndLogin(t, app)

	if _, err := app.Store.CreateRole(t.Context(), "reader", "reads only", []string{"console.view"}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	addUser(t, app, adminJar, "rita", "reader", "readerpass1")
	jar := loginAs(t, app, "rita", "readerpass1")

	// Reads: allowed.
	if resp := doRequest(t, app, http.MethodGet, "/web/stacks", "", jar); resp.StatusCode != http.StatusOK {
		t.Errorf("reader GET /web/stacks = %d, want 200", resp.StatusCode)
	}
	// A stack mutation: refused — the role says reads only.
	if resp := doRequest(t, app, http.MethodPost, "/web/stacks/demo/sync", "", jar); resp.StatusCode != http.StatusForbidden {
		t.Errorf("reader POST /web/stacks/demo/sync = %d, want 403", resp.StatusCode)
	}
	// Account management: refused.
	if resp := doRequest(t, app, http.MethodGet, "/web/users", "", jar); resp.StatusCode != http.StatusForbidden {
		t.Errorf("reader GET /web/users = %d, want 403", resp.StatusCode)
	}
}

// TestCanHelperAgreesWithTheRouteGuard — the template helper 'can' and
// RequirePermission must answer the same question. This checks both ends: a role
// without roles.manage does not SEE the nav entry, and does not get the page
// either. A UI that hides a control the server would allow is annoying; one that
// offers a control the server refuses is a bug report.
func TestCanHelperAgreesWithTheRouteGuard(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	adminJar := setupUsersAndLogin(t, app)

	// Admin: link present, page allowed.
	body := readBody(t, doRequest(t, app, http.MethodGet, "/web/", "", adminJar))
	if !strings.Contains(body, `href="/web/roles"`) {
		t.Errorf("admin shell has no Roles link")
	}
	if resp := doRequest(t, app, http.MethodGet, "/web/roles", "", adminJar); resp.StatusCode != http.StatusOK {
		t.Errorf("admin GET /web/roles = %d, want 200", resp.StatusCode)
	}

	// A role with reads only: no link, and the page refused.
	if _, err := app.Store.CreateRole(t.Context(), "reader", "", []string{"console.view"}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	addUser(t, app, adminJar, "rita", "reader", "readerpass1")
	jar := loginAs(t, app, "rita", "readerpass1")
	body = readBody(t, doRequest(t, app, http.MethodGet, "/web/", "", jar))
	if strings.Contains(body, `href="/web/roles"`) {
		t.Errorf("reader shell offers a Roles link the route would refuse")
	}
	if strings.Contains(body, `href="/web/users"`) {
		t.Errorf("reader shell offers a Users link the route would refuse")
	}
	if resp := doRequest(t, app, http.MethodGet, "/web/roles", "", jar); resp.StatusCode != http.StatusForbidden {
		t.Errorf("reader GET /web/roles = %d, want 403", resp.StatusCode)
	}
}

// TestRBAC_ViewerIsReadOnly verifies the viewer role can read everything but
// cannot mutate anything (403 on operator/admin routes).
func TestRBAC_ViewerIsReadOnly(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	adminJar := setupUsersAndLogin(t, app)
	addUser(t, app, adminJar, "carol", "viewer", "viewerpass1")

	jar := loginAs(t, app, "carol", "viewerpass1")

	// Reads: 200.
	for _, path := range []string{
		"/web/overview", "/web/stacks", "/web/services", "/web/backups",
		"/web/deploy", "/web/tls", "/web/webhooks", "/web/settings",
	} {
		resp := doRequest(t, app, http.MethodGet, path, "", jar)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("viewer GET %s = %d, want 200", path, resp.StatusCode)
		}
	}

	// Mutations: 403.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/web/stacks/demo/rollback"},
		{http.MethodPost, "/web/stacks/demo/sync"},
		{http.MethodPost, "/web/stacks/demo/remove"},
		{http.MethodPost, "/web/services/demo/web/restart"},
		{http.MethodPost, "/web/services/demo/web/exec"},
		{http.MethodPost, "/web/backups"},
		{http.MethodPost, "/web/deploy"},
		{http.MethodPost, "/web/settings"},
		{http.MethodPost, "/web/settings/apply"},
		{http.MethodPost, "/web/tls"},
		{http.MethodPost, "/web/webhooks"},
		{http.MethodPost, "/web/apikeys"},
		{http.MethodGet, "/web/users"},
		{http.MethodGet, "/web/users/new"},
	} {
		resp := doRequest(t, app, tc.method, tc.path, "", jar)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("viewer %s %s = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Admin-only reads: 403.
	for _, path := range []string{"/web/apikeys", "/web/settings/rendered/traefik-dynamic"} {
		resp := doRequest(t, app, http.MethodGet, path, "", jar)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("viewer GET %s = %d, want 403", path, resp.StatusCode)
		}
	}
}

// TestRBAC_OperatorCanMutateButNotAdmin verifies the operator role gets all
// mutations but is blocked from admin-only surfaces (API keys, settings apply,
// users CRUD).
func TestRBAC_OperatorCanMutateButNotAdmin(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	adminJar := setupUsersAndLogin(t, app)
	addUser(t, app, adminJar, "bob", "operator", "operatorpass1")

	jar := loginAs(t, app, "bob", "operatorpass1")

	// Operator mutations succeed.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/web/stacks/demo/rollback", ""},
		{http.MethodPost, "/web/services/demo/web/restart", ""},
		{http.MethodPost, "/web/backups", ""},
		{http.MethodPost, "/web/tls", "host=bookfair.example.com&cert=-----BEGIN CERTIFICATE-----&key=-----BEGIN PRIVATE KEY-----"},
		{http.MethodPost, "/web/webhooks", ""},
	} {
		resp := doRequest(t, app, tc.method, tc.path, tc.body, jar)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("operator %s %s = %d, want 200", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Admin-only surfaces: 403.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/web/settings/apply"},
		{http.MethodGet, "/web/apikeys"},
		{http.MethodPost, "/web/apikeys"},
		{http.MethodGet, "/web/users"},
		{http.MethodGet, "/web/users/new"},
		{http.MethodGet, "/web/users/edit/2"},
	} {
		resp := doRequest(t, app, tc.method, tc.path, "", jar)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("operator %s %s = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// FIX 5: rendered config content is operator-level (embeds root
	// credentials) — an operator can read it, a viewer cannot.
	resp := doRequest(t, app, http.MethodGet, "/web/settings/rendered/traefik-dynamic", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("operator GET /web/settings/rendered/traefik-dynamic = %d, want 200", resp.StatusCode)
	}
}

// TestUsers_CRUDAndGuards exercises the full users admin surface: create,
// edit (role + password), self-demote guard, self-delete guard, and
// last-admin delete guard.
func TestUsers_CRUDAndGuards(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	adminJar := setupUsersAndLogin(t, app)

	// List shows the admin.
	resp := doRequest(t, app, http.MethodGet, "/web/users", "", adminJar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /users = %d, want 200", resp.StatusCode)
	}
	if b := readBody(t, resp); !strings.Contains(b, "admin") {
		t.Errorf("users list missing admin; got: %s", b)
	}

	// Create with short password → 422 modal.
	form := url.Values{"username": {"dave"}, "role": {"operator"}, "password": {"short"}}
	resp = doRequest(t, app, http.MethodPost, "/web/users/add", form.Encode(), adminJar)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("short-password create = %d, want 422", resp.StatusCode)
	}

	// Create with bad role → 422.
	form.Set("password", "password123")
	form.Set("role", "root")
	resp = doRequest(t, app, http.MethodPost, "/web/users/add", form.Encode(), adminJar)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("bad-role create = %d, want 422", resp.StatusCode)
	}

	// Create operator + viewer.
	addUser(t, app, adminJar, "dave", "operator", "password123")
	addUser(t, app, adminJar, "erin", "viewer", "password123")

	// Edit dave → viewer role.
	resp = doRequest(t, app, http.MethodGet, "/web/users/edit/2", "", adminJar)
	if b := readBody(t, resp); !strings.Contains(b, "dave") {
		t.Errorf("edit form missing dave; got: %s", b)
	}
	form = url.Values{"id": {"2"}, "role": {"viewer"}}
	resp = doRequest(t, app, http.MethodPost, "/web/users/edit", form.Encode(), adminJar)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("edit role = %d, want 200", resp.StatusCode)
	}

	// Self-demote guard: admin editing own id (1) to viewer → 422.
	form = url.Values{"id": {"1"}, "role": {"viewer"}}
	resp = doRequest(t, app, http.MethodPost, "/web/users/edit", form.Encode(), adminJar)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("self-demote = %d, want 422", resp.StatusCode)
	}

	// Self-delete guard: admin removing own id (1) → error, still exists.
	resp = doRequest(t, app, http.MethodPost, "/web/users/remove/1", "", adminJar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("self-delete = %d, want 200 (fragment with error)", resp.StatusCode)
	}
	if b := readBody(t, resp); !strings.Contains(b, "cannot delete your own account") {
		t.Errorf("self-delete guard message absent; got: %s", b)
	}

	// Last-admin delete guard: only admin left after removing others.
	// dave+erin are the only non-admins; deleting them is fine, then only
	// admin remains and deleting admin was already blocked above.
	doRequest(t, app, http.MethodPost, "/web/users/remove/2", "", adminJar)
	doRequest(t, app, http.MethodPost, "/web/users/remove/3", "", adminJar)
	if b := readBody(t, doRequest(t, app, http.MethodGet, "/web/users", "", adminJar)); !strings.Contains(b, "admin") {
		t.Errorf("users list broken after deletes; got: %s", b)
	}

	// A viewer cannot reach the users page at all (403).
	addUser(t, app, adminJar, "frank", "viewer", "password123")
	frankJar := loginAs(t, app, "frank", "password123")
	resp = doRequest(t, app, http.MethodGet, "/web/users", "", frankJar)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("viewer GET /users = %d, want 403", resp.StatusCode)
	}
}

// TestLoginDisabled_StillRequiresASession: EDGE_LOGIN_DISABLED now hides the
// password form on an SSO console and nothing else. It used to treat every request
// as an authenticated admin — C1 of the 2026-11-21 audit, since the console port is
// reachable from any exposed app on the overlay. A session (or an SSO identity) is
// required either way.
func TestLoginDisabled_StillRequiresASession(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()

	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = daemon.URL
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	cfg.LoginDisabled = true
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp(login disabled): %v", err)
	}
	jar := map[string]*http.Cookie{}

	// No cookie and no identity header: this used to render the console for
	// anyone who could reach the port (C1). It must bounce to the sign-in page.
	resp := doRequest(t, app, http.MethodGet, "/web/", "", jar)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("GET /web/ without identity = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "/web/login") && !strings.Contains(loc, "/web/setup") {
		t.Fatalf("redirected to %q, want the sign-in page", loc)
	}
	// With a real session the shell renders as before.
	jar = setupUsersAndLogin(t, app)
	resp = doRequest(t, app, http.MethodGet, "/web/", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /web/ as a signed-in admin = %d, want 200", resp.StatusCode)
	}
	b := readBody(t, resp)
	for _, want := range []string{`href="/web/static/base.css?v=`, "Poor Man's", "Overview"} {
		if !strings.Contains(b, want) {
			t.Errorf("login-disabled /web/ missing %q", want)
		}
	}
	// The console CSS is an external asset now. With login disabled this is also the
	// no-session path, so the stylesheet must be reachable without a cookie — a 404
	// here would leave every page unstyled and no other assertion would notice.
	css := doRequest(t, app, http.MethodGet, "/web/static/base.css", "", jar)
	if css.StatusCode != http.StatusOK {
		t.Errorf("GET /web/static/base.css = %d, want 200", css.StatusCode)
	} else if cssBody := readBody(t, css); !strings.Contains(cssBody, "--border-control") {
		t.Errorf("served stylesheet is not the console CSS (no custom property found)")
	}
	// The shell links the stylesheet with a content version, and that URL must
	// be served as immutable: this is the end-to-end form of the fix for the
	// deploy-old-URL bug (the browser kept v0.2.262's CSS for an hour).
	const href = `href="/web/static/base.css`
	i := strings.Index(b, href)
	if i < 0 {
		t.Fatalf("login-disabled /web/ does not link base.css through the static helper")
	}
	rest := b[i+len(`href="`):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		t.Fatalf("unterminated base.css href in the rendered shell")
	}
	versionedURL := rest[:end]
	if !strings.Contains(versionedURL, "?v=") {
		t.Fatalf("rendered shell links base.css without a content version: %s", versionedURL)
	}
	versioned := doRequest(t, app, http.MethodGet, versionedURL, "", jar)
	if versioned.StatusCode != http.StatusOK {
		t.Errorf("GET %s = %d, want 200", versionedURL, versioned.StatusCode)
	}
	if cc := versioned.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("versioned stylesheet Cache-Control = %q, want an immutable policy", cc)
	}
	if versioned.Header.Get("ETag") == "" {
		t.Errorf("versioned stylesheet has no ETag")
	}
	if strings.Contains(b, "Log out") {
		t.Errorf("login-disabled shell must not show the Log out form")
	}
	// Users used to be hidden when login was disabled, because accounts came from
	// the IdP. It is now the approval queue, so an admin sees it — the permission
	// (users.manage) decides, not the auth mode.
	if !strings.Contains(b, `href="/web/users"`) {
		t.Errorf("admin shell must keep the Users link: it is where identities are approved")
	}
	// API Keys is admin-owned but must stay reachable when login is disabled —
	// the nav link must render for admins even without the login/setup surface.
	if !strings.Contains(b, `href="/web/apikeys"`) {
		t.Errorf("login-disabled shell must keep the API Keys nav link")
	}

	// Admin-only routes are reachable without login.
	resp = doRequest(t, app, http.MethodGet, "/web/users", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /users (login disabled) = %d, want 200", resp.StatusCode)
	}

	// /web/login still renders: with SSO off it is the only way in, so the flag
	// must not hide it. (It hides the form only when SSO is the authenticator.)
	resp = doRequest(t, app, http.MethodGet, "/web/login", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /login (login disabled, no SSO) = %d, want 200 — hiding it locks the console out",
			resp.StatusCode)
	}

	// Mutations work for the signed-in admin.
	resp = doRequest(t, app, http.MethodPost, "/web/stacks/demo/rollback", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("POST rollback (login disabled) = %d, want 200", resp.StatusCode)
	}
}

// TestPendingPageRedirectsAnApprovedAccount — /web/pending belongs to people who
// are waiting. An approved account that refreshes a stale tab (or bookmarks the
// page) must land back in the console, not on a page telling it its access is
// pending.
func TestPendingPageRedirectsAnApprovedAccount(t *testing.T) {
	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = "http://127.0.0.1:1"
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	cfg.SSOEnabled = true
	cfg.LoginDisabled = true
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	ident := map[string]string{"X-Auth-Request-Email": "late@example.com", "X-Auth-Request-User": "late"}
	jar := map[string]*http.Cookie{}

	// First sight: pending, so the page renders.
	if resp := doRequestWithHeaders(t, app, http.MethodGet, "/web/pending", ident, jar); resp.StatusCode != http.StatusOK {
		t.Fatalf("pending account on /web/pending = %d, want 200", resp.StatusCode)
	}
	row, err := app.Store.ByEmail(t.Context(), "late@example.com")
	if err != nil {
		t.Fatalf("row: %v", err)
	}
	if err := app.Store.SetStatus(t.Context(), row.ID, "active", "operator"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// Approved: the same URL must send them into the console.
	resp := doRequestWithHeaders(t, app, http.MethodGet, "/web/pending", ident, jar)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("approved account on /web/pending = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.HasSuffix(loc, "/web/") {
		t.Fatalf("redirected to %q, want the console root", loc)
	}
}

// newSSOApp builds a console behind the SSO gate and returns it with a jar that
// authenticates "boss@example.com" as an approved admin — the state an operator is
// in when they open the Users page.
func newSSOApp(t *testing.T) (*App, map[string]string, map[string]*http.Cookie) {
	t.Helper()
	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = "http://127.0.0.1:1"
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	cfg.SSOEnabled = true
	cfg.LoginDisabled = true
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	ident := map[string]string{"X-Auth-Request-Email": "boss@example.com", "X-Auth-Request-User": "boss"}
	jar := map[string]*http.Cookie{}
	doRequestWithHeaders(t, app, http.MethodGet, "/web/pending", ident, jar)
	u, err := app.Store.ByEmail(t.Context(), "boss@example.com")
	if err != nil {
		t.Fatalf("boss row: %v", err)
	}
	if err := app.Store.SetStatus(t.Context(), u.ID, "active", "admin"); err != nil {
		t.Fatalf("approve boss: %v", err)
	}
	return app, ident, jar
}

// TestInvitedIdentitySkipsTheApprovalQueue — the whole point of inviting by
// address: the person's FIRST sign-in lands in the console, not on a waiting page.
func TestInvitedIdentitySkipsTheApprovalQueue(t *testing.T) {
	app, bossIdent, bossJar := newSSOApp(t)

	form := url.Values{"who": {"nina@example.com"}, "role": {"operator"}}
	resp := doPostFormWithHeaders(t, app, "/web/users/add", bossIdent, bossJar, form)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("invite = %d: %s", resp.StatusCode, readBody(t, resp))
	}

	nina := map[string]string{"X-Auth-Request-Email": "nina@example.com", "X-Auth-Request-User": "nina"}
	jar := map[string]*http.Cookie{}
	if got := doRequestWithHeaders(t, app, http.MethodGet, "/web/", nina, jar); got.StatusCode != http.StatusOK {
		t.Fatalf("invited identity on /web/ = %d, want 200 (it must not queue)", got.StatusCode)
	}
	row, err := app.Store.ByEmail(t.Context(), "nina@example.com")
	if err != nil {
		t.Fatalf("nina row: %v", err)
	}
	if row.Status != "active" || row.Role != "operator" {
		t.Fatalf("nina = %s/%s, want active/operator", row.Status, row.Role)
	}
	if row.LastLoginAt == 0 {
		t.Errorf("sign-in was not recorded: last_login_at is 0")
	}
}

// TestInviteByLoginForHiddenEmail — GitHub reports no email for accounts that hide
// it, and oauth2-proxy then sends an EMPTY X-Auth-Request-Email with only the
// login. Inviting such a person by login must work, or they queue forever.
func TestInviteByLoginForHiddenEmail(t *testing.T) {
	app, bossIdent, bossJar := newSSOApp(t)

	form := url.Values{"who": {"nina-login"}, "role": {"viewer"}}
	if resp := doPostFormWithHeaders(t, app, "/web/users/add", bossIdent, bossJar, form); resp.StatusCode != http.StatusOK {
		b := readBody(t, resp)
		if i := strings.Index(b, "b-row"); i >= 0 && i+400 < len(b) {
			b = b[i : i+400]
		}
		t.Fatalf("invite by login = %d: %s", resp.StatusCode, b)
	}
	// Exactly what the proxy sends for a private-email account: no email header.
	nina := map[string]string{"X-Auth-Request-User": "nina-login"}
	jar := map[string]*http.Cookie{}
	if got := doRequestWithHeaders(t, app, http.MethodGet, "/web/", nina, jar); got.StatusCode != http.StatusOK {
		t.Fatalf("login-only identity on /web/ = %d, want 200", got.StatusCode)
	}
}

// TestLoginDisabledWithoutSSOStillAllowsPasswordLogin — the flag retires the
// password form only when an identity provider replaces it. With SSO off there is
// nothing to replace it with, so the password path must keep working: otherwise an
// operator who set the flag defensively would brick their own console, and the
// "nobody can sign in" banner would be the only thing left telling them why.
func TestLoginDisabledWithoutSSOStillAllowsPasswordLogin(t *testing.T) {
	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = "http://127.0.0.1:1"
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	cfg.SSOEnabled = false
	cfg.LoginDisabled = true
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}

	// The login page still exists and still posts.
	if got := doRequest(t, app, http.MethodGet, "/web/login", "", map[string]*http.Cookie{}); got.StatusCode != http.StatusOK {
		t.Fatalf("login page with SSO off = %d, want 200", got.StatusCode)
	}
	// Bootstrap the first admin through /web/setup — the real first-run path —
	// then sign in with the password it set.
	setupJar := map[string]*http.Cookie{}
	setup := url.Values{"username": {"local"}, "password": {"correct-horse-1"}, "confirm": {"correct-horse-1"}}
	setupResp := doPostFormWithHeaders(t, app, "/web/setup", nil, setupJar, setup)
	if setupResp.StatusCode != http.StatusOK || setupJar[app.Auth.CookieName()] == nil {
		t.Fatalf("setup = %d (cookie %v), want 200 with a session", setupResp.StatusCode, setupJar[app.Auth.CookieName()] != nil)
	}
	jar := map[string]*http.Cookie{} // start clean, so this is a fresh login
	form := url.Values{"username": {"local"}, "password": {"correct-horse-1"}}
	resp := doPostFormWithHeaders(t, app, "/web/login", nil, jar, form)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("password login with SSO off = %d, want 302 into the console", resp.StatusCode)
	}
	if got := doRequest(t, app, http.MethodGet, "/web/", "", jar); got.StatusCode != http.StatusOK {
		t.Fatalf("console after password login = %d, want 200", got.StatusCode)
	}

	// The page must say the flag is inert, not that nobody can sign in — the
	// second was a lie that would send an operator hunting for a broken IdP.
	body := readBody(t, doRequest(t, app, http.MethodGet, "/web/users", "", jar))
	if !strings.Contains(body, "EDGE_LOGIN_DISABLED has no effect here") {
		t.Errorf("users page does not explain that the flag is inert without SSO")
	}
	if strings.Contains(body, "Nobody can sign in") {
		t.Errorf("users page still claims nobody can sign in, which is false without SSO")
	}
}

// TestEditingTheAddressRepointsTheAccount — the address is the identity behind
// SSO, so an admin correcting it must move the account with it. Before this the
// edit form had no address field at all: the list showed one and nothing could
// change it, which is the worst of both.
func TestEditingTheAddressRepointsTheAccount(t *testing.T) {
	app, bossIdent, bossJar := newSSOApp(t)

	old := url.Values{"who": {"nina@example.com"}, "role": {"operator"}}
	if resp := doPostFormWithHeaders(t, app, "/web/users/add", bossIdent, bossJar, old); resp.StatusCode != http.StatusOK {
		t.Fatalf("invite = %d", resp.StatusCode)
	}
	nina, err := app.Store.ByEmail(t.Context(), "nina@example.com")
	if err != nil {
		t.Fatalf("nina row: %v", err)
	}

	// Fix the address, the way an admin would after a typo.
	edit := url.Values{
		"id": {strconv.FormatInt(nina.ID, 10)}, "username": {"nina"},
		"email": {"nina.new@example.com"}, "role": {"operator"},
	}
	if resp := doPostFormWithHeaders(t, app, "/web/users/edit", bossIdent, bossJar, edit); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit = %d: %s", resp.StatusCode, readBody(t, resp)[:0])
	}

	// The new address is the account now.
	fresh := map[string]string{"X-Auth-Request-Email": "nina.new@example.com", "X-Auth-Request-User": "nina"}
	if got := doRequestWithHeaders(t, app, http.MethodGet, "/web/", fresh, map[string]*http.Cookie{}); got.StatusCode != http.StatusOK {
		t.Errorf("sign-in from the corrected address = %d, want 200", got.StatusCode)
	}
	// And the old one is a stranger again, not a second way in.
	stale := map[string]string{"X-Auth-Request-Email": "nina@example.com", "X-Auth-Request-User": "nina-old"}
	if got := doRequestWithHeaders(t, app, http.MethodGet, "/web/", stale, map[string]*http.Cookie{}); got.StatusCode != http.StatusFound {
		t.Errorf("sign-in from the old address = %d, want 302 to the approval queue", got.StatusCode)
	}
}

// TestUsersPageOffersTheInviteButtonBehindSSO — the page used to hide its create
// button whenever the password form was off, which is precisely the SSO console
// where accounts are invited. The button must be gated on users.manage, like the
// route it posts to.
func TestUsersPageOffersTheInviteButtonBehindSSO(t *testing.T) {
	app, bossIdent, bossJar := newSSOApp(t)

	body := readBody(t, doRequestWithHeaders(t, app, http.MethodGet, "/web/users", bossIdent, bossJar))
	if !strings.Contains(body, `hx-get="/web/users/new"`) {
		t.Errorf("admin on an SSO console is not offered the invite button")
	}

	// And somebody without users.manage must not see it, nor reach the route.
	if _, err := app.Store.CreateRole(t.Context(), "reader", "", []string{"console.view"}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	if _, err := app.Store.InviteSSOAccount(t.Context(), "rita@example.com", "", "reader"); err != nil {
		t.Fatalf("invite rita: %v", err)
	}
	rita := map[string]string{"X-Auth-Request-Email": "rita@example.com"}
	jar := map[string]*http.Cookie{}
	doRequestWithHeaders(t, app, http.MethodGet, "/web/", rita, jar)
	if got := doRequestWithHeaders(t, app, http.MethodGet, "/web/users", rita, jar); got.StatusCode != http.StatusForbidden {
		t.Errorf("reader on /web/users = %d, want 403", got.StatusCode)
	}
}

// TestStrangerStillQueues — pre-provisioning must not turn the gate into an
// open door: an address nobody invited still waits.
func TestStrangerStillQueues(t *testing.T) {
	app, _, _ := newSSOApp(t)
	who := map[string]string{"X-Auth-Request-Email": "stranger@example.com", "X-Auth-Request-User": "stranger"}
	jar := map[string]*http.Cookie{}
	resp := doRequestWithHeaders(t, app, http.MethodGet, "/web/pending", who, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stranger on /web/pending = %d, want 200", resp.StatusCode)
	}
	u, err := app.Store.ByEmail(t.Context(), "stranger@example.com")
	if err != nil || u.Status != "pending" {
		t.Fatalf("stranger = %+v, %v; want a pending row", u, err)
	}
}

// TestUsersPageSaysWhatSignsPeopleIn — the banner about EDGE_LOGIN_DISABLED used
// to claim every request was treated as an admin, which stopped being true when
// the console started identifying people. It now has to name the SSO gate, because
// that page is where an unapproved identity is expected to appear.
func TestUsersPageSaysWhatSignsPeopleIn(t *testing.T) {
	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = "http://127.0.0.1:1"
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	cfg.SSOEnabled = true
	cfg.LoginDisabled = true
	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	ident := map[string]string{"X-Auth-Request-Email": "boss@example.com", "X-Auth-Request-User": "boss"}
	jar := map[string]*http.Cookie{}
	doRequestWithHeaders(t, app, http.MethodGet, "/web/pending", ident, jar) // registers them as pending

	row, err := app.Store.ByEmail(t.Context(), "boss@example.com")
	if err != nil {
		t.Fatalf("row: %v", err)
	}
	if err := app.Store.SetStatus(t.Context(), row.ID, "active", "admin"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	body := readBody(t, doRequestWithHeaders(t, app, http.MethodGet, "/web/users", ident, jar))
	if !strings.Contains(body, "People sign in through SSO here") {
		t.Errorf("users page does not explain that SSO does the signing in")
	}
	if strings.Contains(body, "treated as an admin") {
		t.Errorf("users page still claims requests are treated as an admin")
	}
}

// TestSSOSignOutAffordance verifies that when SSO is the gate (login disabled
// + EDGE_SSO_ENABLED) the console shell renders a sign-out affordance pointing
// at oauth2-proxy's /oauth2/sign_out — the console session cookie is not the
// authenticator in this mode, so the /web/logout form alone would not sign the
// operator out of the SSO session.
func TestSSOSignOutAffordance(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()

	newSSOApp := func(ssoEnabled bool) *App {
		t.Helper()
		cfg := FromEnv()
		cfg.DataDir = t.TempDir()
		cfg.PMAPIURL = daemon.URL
		cfg.PMAPIToken = "pmc_test"
		cfg.SessionSecret = []byte("0123456789abcdefgh")
		cfg.CookieName = "pmui_session"
		cfg.LoginDisabled = true
		cfg.SSOEnabled = ssoEnabled
		app, err := NewApp(cfg)
		if err != nil {
			t.Fatalf("NewApp(login disabled, sso=%v): %v", ssoEnabled, err)
		}
		return app
	}

	// SSO enabled: an unknown identity is real, but has no role yet. The first
	// request creates the pending row and lands on the waiting page — the shell
	// is not reachable until an admin approves.
	app := newSSOApp(true)
	jar := map[string]*http.Cookie{}
	pending := doRequestWithHeaders(t, app, http.MethodGet, "/web/", map[string]string{
		"X-Auth-Request-Email": "stranger@example.com",
		"X-Auth-Request-User":  "stranger",
	}, jar)
	if pending.StatusCode != http.StatusFound {
		t.Fatalf("pending identity on /web/ = %d, want 302 to the waiting page", pending.StatusCode)
	}
	if loc := pending.Header.Get("Location"); !strings.Contains(loc, "/web/pending") {
		t.Fatalf("pending identity redirected to %q, want /web/pending", loc)
	}
	row, err := app.Store.ByEmail(t.Context(), "stranger@example.com")
	if err != nil {
		t.Fatalf("first SSO login did not create a row: %v", err)
	}
	if row.Status != "pending" || row.Role == "admin" {
		t.Fatalf("new SSO identity = status %q role %q, want pending and not admin", row.Status, row.Role)
	}
	// An admin approves it; now the shell renders with the SSO sign-out link.
	if err := app.Store.SetStatus(t.Context(), row.ID, "active", "operator"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	resp := doRequestWithHeaders(t, app, http.MethodGet, "/web/", map[string]string{
		"X-Auth-Request-Email": "stranger@example.com",
		"X-Auth-Request-User":  "stranger",
	}, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /web/ after approval = %d, want 200", resp.StatusCode)
	}
	b := readBody(t, resp)
	if !strings.Contains(b, `href="/oauth2/sign_out"`) {
		t.Errorf("SSO-enabled shell must render the /oauth2/sign_out sign-out link:\n%s", b)
	}
	if strings.Contains(b, `action="/web/logout"`) {
		t.Errorf("SSO-enabled shell must not render the /web/logout form:\n%s", b)
	}

	// SSO disabled (admin-auth basic auth): no sign-out affordance — there is
	// no app-side sign-out for a browser-managed basic-auth gate.
	app = newSSOApp(false)
	jar = map[string]*http.Cookie{}
	resp = doRequest(t, app, http.MethodGet, "/web/", "", jar)
	b = readBody(t, resp)
	if strings.Contains(b, `href="/oauth2/sign_out"`) {
		t.Errorf("non-SSO login-disabled shell must not render the SSO sign-out link:\n%s", b)
	}
}

// TestShellExternalLinks verifies the console shell renders the OpenObserve +
// Traefik external links when ClusterDomain is set, and hides them when it is
// empty (local/standalone runs).
func TestShellExternalLinks(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()

	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = daemon.URL
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"

	shell := func(clusterDomain string) string {
		t.Helper()
		cfg.ClusterDomain = clusterDomain
		app, err := NewApp(cfg)
		if err != nil {
			t.Fatalf("NewApp: %v", err)
		}
		jar := map[string]*http.Cookie{}
		doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
		doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)
		resp := doRequest(t, app, http.MethodGet, "/web/", "", jar)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /web/ = %d, want 200", resp.StatusCode)
		}
		return readBody(t, resp)
	}

	withDomain := shell("example.com")
	for _, want := range []string{
		"External",
		// The nav goes THROUGH the sign-in bridge, not straight to the backend:
		// the bridge seeds the SPA's browser-side session and then lands on the
		// root, so an SSO-authenticated operator is actually logged in.
		`href="https://observ.example.com/sso-bridge"`,
		`href="https://traefik.example.com/dashboard/"`,
	} {
		if !strings.Contains(withDomain, want) {
			t.Errorf("shell with ClusterDomain missing %q", want)
		}
	}

	withoutDomain := shell("")
	for _, bad := range []string{"External", "observ.", "traefik."} {
		if strings.Contains(withoutDomain, bad) {
			t.Errorf("shell without ClusterDomain must not contain %q", bad)
		}
	}
}

// TestCoverageWholeDiskBackupVerified covers the fix where a whole-disk
// (cluster-wide) run — no stack name, revision 0 — snapshots every stack's
// current data, so it must count as verified coverage for the live revision
// instead of being reported as "behind" / at risk.
func TestCoverageWholeDiskBackupVerified(t *testing.T) {
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body) //nolint:errcheck
	}
	mux.HandleFunc("/api/stacks", func(w http.ResponseWriter, r *http.Request) {
		write(w, `{"stacks":[{"name":"demo","current_revision":3,"repo_url":"https://example.com/demo","created_at":1,"updated_at":2}]}`)
	})
	mux.HandleFunc("/api/stacks/demo/backups", func(w http.ResponseWriter, r *http.Request) {
		// Whole-disk run: stack_name empty, revision 0, real archive.
		write(w, `{"backups":[{"id":7,"status":"succeeded","stack_name":"","revision":0,"archive_paths":["/var/stack/backup/backup-2026-09-22T03-00-00.tar.gz"],"started_at":100,"finished_at":101}]}`)
	})
	daemon := httptest.NewServer(mux)
	defer daemon.Close()

	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodGet, "/web/backups", "", jar)
	b := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /web/backups = %d, want 200; body: %s", resp.StatusCode, b)
	}
	for _, want := range []string{"Verified", "demo"} {
		if !strings.Contains(b, want) {
			t.Errorf("coverage page missing %q", want)
		}
	}
	if strings.Contains(b, "are running a revision that has no verified backup") {
		t.Error("whole-disk backup must not flag the stack as at risk")
	}
}

// TestSSOBridge serves the OpenObserve bootstrap page publicly (no session
// needed) and bakes the localStorage envelope the OO SPA expects.
func TestClusterSettingsLogLevelSelect(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)
	jar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodGet, "/web/settings/cluster", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /web/settings/cluster = %d, want 200", resp.StatusCode)
	}
	b := readBody(t, resp)
	// fakeDaemon returns log_level=debug for GET — the select must show it.
	for _, want := range []string{`name="log_level"`, `<option value="debug" selected>`, `<option value="info">`} {
		if !strings.Contains(b, want) {
			t.Errorf("cluster settings form missing %q", want)
		}
	}

	// Saving the form sends log_level back to the daemon.
	resp = doRequest(t, app, http.MethodPost, "/web/settings/cluster", "log_level=debug&domain=example.com&volume_root=/var/stack/data", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /web/settings/cluster = %d, want 200", resp.StatusCode)
	}
}

// TestStackDetailBadge verifies the stack detail page renders the copyable
// status-badge markdown when the console knows the cluster domain, and omits
// the card entirely when it does not (local/standalone runs).
func TestStackDetailBadge(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()

	cfg := FromEnv()
	cfg.DataDir = t.TempDir()
	cfg.PMAPIURL = daemon.URL
	cfg.PMAPIToken = "pmc_test"
	cfg.SessionSecret = []byte("0123456789abcdefgh")
	cfg.CookieName = "pmui_session"
	cfg.ClusterDomain = "example.com"

	app, err := NewApp(cfg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	jar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", jar)
	doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", jar)

	resp := doRequest(t, app, http.MethodGet, "/web/stacks/demo", "", jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /web/stacks/demo = %d, want 200", resp.StatusCode)
	}
	body := readBody(t, resp)
	for _, want := range []string{
		"Status badge",
		"![demo status](https://pmcluster.example.com/api/public/badge/demo)",
		`data-copy="![demo status](https://pmcluster.example.com/api/public/badge/demo)"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("stack detail missing badge %q", want)
		}
	}
}

// TestSecretsRevealControlsFollowThePermission walks the two pages that offer a
// reveal control as a role that DOES hold secrets.reveal (admin) and as one that
// does not (the operator seed: writing a secret and reading it back are different
// amounts of trust). The route table refuses the reveal URL for the second role,
// so the chrome must not offer it — a button that always answers 403 is a second
// policy that drifts. Each case also asserts the row, its EDIT control and the
// page heading are present, so "absent" cannot be satisfied by a page that
// rendered nothing at all.
func TestSecretsRevealControlsFollowThePermission(t *testing.T) {
	daemon := fakeDaemon(t)
	defer daemon.Close()
	app := newTestApp(t, daemon)

	adminJar := map[string]*http.Cookie{}
	doRequest(t, app, http.MethodPost, "/web/setup", "username=admin&password=supersecret&confirm=supersecret", adminJar)
	if resp := doRequest(t, app, http.MethodPost, "/web/login", "username=admin&password=supersecret", adminJar); resp.StatusCode != http.StatusFound {
		t.Fatalf("admin login = %d, want 302", resp.StatusCode)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte("operatorpass"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash operator password: %v", err)
	}
	if _, err := app.Store.CreateUser(context.Background(), "op", string(hash), true, store.RoleOperator); err != nil {
		t.Fatalf("create operator: %v", err)
	}
	opJar := map[string]*http.Cookie{}
	if resp := doRequest(t, app, http.MethodPost, "/web/login", "username=op&password=operatorpass", opJar); resp.StatusCode != http.StatusFound {
		t.Fatalf("operator login = %d, want 302", resp.StatusCode)
	}

	body := func(jar map[string]*http.Cookie, path string) string {
		t.Helper()
		resp := doRequest(t, app, http.MethodGet, path, "", jar)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
		return readBody(t, resp)
	}

	cases := []struct {
		path string
		// row is a secret this page lists; edit is its edit affordance.
		row, edit string
	}{
		{"/web/inventory", "demo_db_pass", "/web/stacks/demo/secrets/edit/demo_db_pass"},
		{"/web/inventory?tab=platform", "site_cert", "/web/settings/secrets/edit/site_cert"},
		{"/web/stacks/demo/config", "demo_db_pass", "/web/stacks/demo/secrets/edit/demo_db_pass"},
	}
	for _, c := range cases {
		t.Run("admin may reveal "+c.path, func(t *testing.T) {
			got := body(adminJar, c.path)
			for _, want := range []string{c.row, c.edit, "/secrets/reveal/"} {
				if !strings.Contains(got, want) {
					t.Errorf("%s as admin missing %q", c.path, want)
				}
			}
		})
		t.Run("operator is not offered reveal on "+c.path, func(t *testing.T) {
			got := body(opJar, c.path)
			for _, want := range []string{c.row, c.edit} {
				if !strings.Contains(got, want) {
					t.Fatalf("%s as operator missing %q — the page did not render the row, so the absence check below would prove nothing", c.path, want)
				}
			}
			if strings.Contains(got, "/secrets/reveal/") {
				t.Errorf("%s offers a reveal control to a role without secrets.reveal; the route refuses it, so the button is a dead end", c.path)
			}
		})
	}
}
