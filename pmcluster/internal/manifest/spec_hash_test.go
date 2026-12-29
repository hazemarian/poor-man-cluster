package manifest

import (
	"context"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
)

// renderSpecHashes parses, translates and renders a manifest, returning the
// per-service io.pmcluster.spec_hash container labels plus the full compose.
func renderSpecHashes(t *testing.T, source string) (map[string]string, []byte) {
	t.Helper()
	app, err := Parse([]byte(source))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := Interpolate(app); err != nil {
		t.Fatalf("Interpolate: %v", err)
	}
	if err := Validate(app); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	out, err := Translate(app)
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	var doc struct {
		Services map[string]struct {
			Labels map[string]string `json:"labels"`
			Deploy struct {
				Labels map[string]string `json:"labels"`
			} `json:"deploy"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("parse rendered compose: %v", err)
	}
	hashes := map[string]string{}
	for name, svc := range doc.Services {
		h := svc.Labels[runtime.SpecHashLabel]
		if h == "" {
			t.Fatalf("service %q missing container label %s:\n%s", name, runtime.SpecHashLabel, out)
		}
		if _, legacy := svc.Deploy.Labels[runtime.RenderedHashLabel]; legacy {
			t.Errorf("service %q still carries legacy stack-wide label %s in deploy.labels", name, runtime.RenderedHashLabel)
		}
		if len(h) != 64 {
			t.Errorf("service %q spec_hash = %q, want 64 hex chars", name, h)
		}
		hashes[name] = h
	}
	return hashes, out
}

// TestSpecHash_PerServiceSensitivity verifies the per-service spec hash is
// deterministic and sensitive: a change to service api's env, config, image,
// command or labels flips api's hash only, leaving db's hash byte-identical.
func TestSpecHash_PerServiceSensitivity(t *testing.T) {
	const base = `
app: demo
env: production
domain: example.com
services:
  db:
    image: postgres:16-3.4
    env:
      POSTGRES_DB: demo
    volumes: [db_data:/var/lib/postgresql/data]
  api:
    image: ghcr.io/acme/app:1.0
    command: [./serve]
    env:
      MODE: production
    configs: [config_path(app_config)]
    labels:
      team: core
`
	baseHashes, _ := renderSpecHashes(t, base)
	dbHash, apiHash := baseHashes["db"], baseHashes["api"]

	tests := []struct {
		name   string
		mutate func(string) string
		part   string
	}{
		{"env change on api", func(s string) string { return strings.Replace(s, "MODE: production", "MODE: debug", 1) }, "api"},
		{"command change on api", func(s string) string {
			return strings.Replace(s, "command: [./serve]", "command: [./serve, --verbose]", 1)
		}, "api"},
		{"image change on api", func(s string) string { return strings.Replace(s, "ghcr.io/acme/app:1.0", "ghcr.io/acme/app:1.1", 1) }, "api"},
		{"config change on api", func(s string) string {
			return strings.Replace(s, "configs: [config_path(app_config)]", "configs: [config_path(other_config)]", 1)
		}, "api"},
		{"label change on api", func(s string) string { return strings.Replace(s, "team: core", "team: platform", 1) }, "api"},
		{"env change on db", func(s string) string { return strings.Replace(s, "POSTGRES_DB: demo", "POSTGRES_DB: other", 1) }, "db"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hashes, _ := renderSpecHashes(t, tc.mutate(base))
			if tc.part == "api" {
				if hashes["api"] == apiHash {
					t.Errorf("api hash unchanged after %s", tc.name)
				}
				if hashes["db"] != dbHash {
					t.Errorf("db hash changed after an api-only change: %q != %q", hashes["db"], dbHash)
				}
			} else {
				if hashes["db"] == dbHash {
					t.Errorf("db hash unchanged after %s", tc.name)
				}
				if hashes["api"] != apiHash {
					t.Errorf("api hash changed after a db-only change: %q != %q", hashes["api"], apiHash)
				}
			}
		})
	}

	// Deterministic: the same manifest renders identical hashes twice.
	again, _ := renderSpecHashes(t, base)
	if again["db"] != dbHash || again["api"] != apiHash {
		t.Errorf("spec hashes not deterministic: %v vs %v", baseHashes, again)
	}
}

// TestSpecHash_ImageResolverPinnedImageInHash verifies the digest-pinned image
// reference participates in the hash (a new digest is a new spec) and that the
// writer's image resolver interface is injectable.
func TestSpecHash_ImageResolverPinnedImageInHash(t *testing.T) {
	const src = `
app: demo
env: production
domain: example.com
services:
  api:
    image: ghcr.io/acme/app:1.0
`
	render := func(pinned string) (string, []byte) {
		app, err := Parse([]byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := Interpolate(app); err != nil {
			t.Fatalf("Interpolate: %v", err)
		}
		if err := Validate(app); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		ir, err := BuildIR(context.Background(), app, nil)
		if err != nil {
			t.Fatalf("BuildIR: %v", err)
		}
		w := &ComposeWriter{ImageResolver: fakeImageResolver{image: pinned}}
		out, err := w.Write(context.Background(), ir)
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		var doc struct {
			Services map[string]struct {
				Image  string            `json:"image"`
				Labels map[string]string `json:"labels"`
			} `json:"services"`
		}
		if err := yaml.Unmarshal(out, &doc); err != nil {
			t.Fatalf("parse: %v", err)
		}
		return doc.Services["api"].Labels[runtime.SpecHashLabel], out
	}
	h1, out1 := render("ghcr.io/acme/app:1.0@sha256:aaaa")
	h2, _ := render("ghcr.io/acme/app:1.0@sha256:bbbb")
	if h1 == h2 {
		t.Error("changing the resolved digest must flip the service spec hash")
	}
	if !strings.Contains(string(out1), "image: ghcr.io/acme/app:1.0@sha256:aaaa") {
		t.Errorf("pinned image missing from rendered compose:\n%s", out1)
	}
}

type fakeImageResolver struct{ image string }

func (f fakeImageResolver) ResolveImage(context.Context, string, string) (string, error) {
	return f.image, nil
}
