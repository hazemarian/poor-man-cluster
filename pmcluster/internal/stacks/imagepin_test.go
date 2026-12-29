package stacks

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/credentials"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

type fakeDigestResolver struct {
	calls   []string
	results map[string]string
	errFor  map[string]error
}

func (f *fakeDigestResolver) ResolveDigest(_ context.Context, ref string) (string, error) {
	f.calls = append(f.calls, ref)
	if err := f.errFor[ref]; err != nil {
		return "", err
	}
	if d, ok := f.results[ref]; ok && d != "" {
		return d, nil
	}
	return "", errors.New("no such image")
}

func digestOf(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func renderedImages(t *testing.T, yml []byte) map[string]string {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal(yml, &doc); err != nil {
		t.Fatalf("parse rendered compose: %v", err)
	}
	out := map[string]string{}
	for name, svc := range doc.Services {
		out[name] = svc.Image
	}
	return out
}

const pinManifest = `
app: pin-demo
env: production
domain: example.com
services:
  db:
    image: postgres:16-3.4
  api:
    image: ghcr.io/acme/app:1.0
`

func TestDeploy_DigestPinReuseAndReresolve(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	svc := newService(s, dep)
	ctx := context.Background()
	fake := &fakeDigestResolver{results: map[string]string{
		"postgres:16-3.4":      digestOf("a"),
		"ghcr.io/acme/app:1.0": digestOf("b"),
	}}
	svc.ImageDigests = fake

	// First deploy resolves every service once and pins the rendered images.
	res, err := svc.Deploy(ctx, Payload{Manifest: pinManifest})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(fake.calls) != 2 {
		t.Fatalf("resolver calls = %v, want 2 (one per service)", fake.calls)
	}
	imgs := renderedImages(t, res.RenderedYAML)
	if imgs["db"] != "postgres:16-3.4@"+digestOf("a") {
		t.Errorf("db image = %q, want pinned tag@digest", imgs["db"])
	}
	if imgs["api"] != "ghcr.io/acme/app:1.0@"+digestOf("b") {
		t.Errorf("api image = %q, want pinned tag@digest", imgs["api"])
	}
	hashes1 := specHashesFromCompose(t, res.RenderedYAML)

	// Lockfile persisted per stack/service.
	row, err := s.StackImageDigest(ctx, "pin-demo", "db")
	if err != nil {
		t.Fatalf("lockfile row for db: %v", err)
	}
	if row.ImageRef != "docker.io/library/postgres:16-3.4" || row.Digest != digestOf("a") {
		t.Errorf("db lockfile row = %+v", row)
	}

	// Upstream re-push of the same tag must NOT roll the db: the unchanged
	// reference reuses the stored digest and never calls the registry again.
	fake.results["postgres:16-3.4"] = digestOf("c")
	res2, err := svc.Deploy(ctx, Payload{Manifest: pinManifest})
	if err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	if len(fake.calls) != 2 {
		t.Errorf("resolver called again for unchanged refs: %v", fake.calls)
	}
	imgs2 := renderedImages(t, res2.RenderedYAML)
	if imgs2["db"] != "postgres:16-3.4@"+digestOf("a") {
		t.Errorf("db image moved on unchanged tag: %q", imgs2["db"])
	}
	hashes2 := specHashesFromCompose(t, res2.RenderedYAML)
	for name, h := range hashes1 {
		if hashes2[name] != h {
			t.Errorf("service %q hash changed on unchanged deploy: %q vs %q", name, h, hashes2[name])
		}
	}

	// Changing one service's tag re-resolves only that service.
	const changed = `
app: pin-demo
env: production
domain: example.com
services:
  db:
    image: postgres:16-3.4
  api:
    image: ghcr.io/acme/app:1.1
`
	fake.results["ghcr.io/acme/app:1.1"] = digestOf("d")
	res3, err := svc.Deploy(ctx, Payload{Manifest: changed})
	if err != nil {
		t.Fatalf("third Deploy: %v", err)
	}
	if len(fake.calls) != 3 || fake.calls[2] != "ghcr.io/acme/app:1.1" {
		t.Errorf("resolver calls = %v, want only the changed api tag appended", fake.calls)
	}
	imgs3 := renderedImages(t, res3.RenderedYAML)
	if imgs3["api"] != "ghcr.io/acme/app:1.1@"+digestOf("d") {
		t.Errorf("api image = %q, want the new pinned digest", imgs3["api"])
	}
	if imgs3["db"] != imgs2["db"] {
		t.Errorf("db image changed when only api's tag changed: %q vs %q", imgs3["db"], imgs2["db"])
	}
	hashes3 := specHashesFromCompose(t, res3.RenderedYAML)
	if hashes3["db"] != hashes2["db"] {
		t.Errorf("db spec hash changed when only api's tag changed")
	}
	if hashes3["api"] == hashes2["api"] {
		t.Errorf("api spec hash did not change with the new image digest")
	}
}

func TestDeploy_DigestResolutionFailureFailsDeploy(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	svc := newService(s, dep)
	ctx := context.Background()
	fake := &fakeDigestResolver{
		results: map[string]string{"postgres:16-3.4": digestOf("a")},
		errFor:  map[string]error{"ghcr.io/acme/app:1.0": errors.New("registry returned 403 Forbidden: denied")},
	}
	svc.ImageDigests = fake

	_, err := svc.Deploy(ctx, Payload{Manifest: pinManifest})
	if err == nil {
		t.Fatal("Deploy should fail when an image digest cannot be resolved")
	}
	if !strings.Contains(err.Error(), "ghcr.io/acme/app:1.0") {
		t.Errorf("error does not name the failing image: %v", err)
	}
	if !strings.Contains(err.Error(), "403 Forbidden") {
		t.Errorf("error does not carry the registry reason: %v", err)
	}
	if len(dep.calls) != 0 {
		t.Errorf("deployer was called %d times after a resolution failure, want 0", len(dep.calls))
	}
}

func TestDeploy_SecretRotationFlipsOnlyConsumerHash(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	ctx := context.Background()
	cipher, err := credentials.Open(filepath.Join(t.TempDir(), ".key"))
	if err != nil {
		t.Fatalf("credentials.Open: %v", err)
	}
	svc := newService(s, dep)
	svc.Resolver = &StoreConfigResolver{Store: s, Cipher: cipher}

	ct, err := cipher.Encrypt([]byte("first"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := s.CreateSecret(ctx, "service", "secret-demo", "db_pass", ct, store.SecretHash("first")); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	const src = `
app: secret-demo
env: production
domain: example.com
services:
  db:
    image: postgres:16-3.4
  api:
    image: ghcr.io/acme/app:1.0
    env:
      DB_PASS: secret(db_pass)
  worker:
    image: ghcr.io/acme/app:1.0
`
	res1, err := svc.Deploy(ctx, Payload{Manifest: src})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	h1 := specHashesFromCompose(t, res1.RenderedYAML)

	ct2, err := cipher.Encrypt([]byte("second"))
	if err != nil {
		t.Fatalf("encrypt second: %v", err)
	}
	if err := s.UpdateSecret(ctx, "db_pass", ct2, store.SecretHash("second")); err != nil {
		t.Fatalf("UpdateSecret: %v", err)
	}
	res2, err := svc.Deploy(ctx, Payload{Manifest: src})
	if err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	h2 := specHashesFromCompose(t, res2.RenderedYAML)
	if h2["api"] == h1["api"] {
		t.Error("api (secret consumer) hash did not change after rotating its secret")
	}
	if h2["db"] != h1["db"] {
		t.Errorf("db hash changed after rotating a secret it does not consume: %q vs %q", h2["db"], h1["db"])
	}
	if h2["worker"] != h1["worker"] {
		t.Errorf("worker hash changed after rotating a secret it does not consume: %q vs %q", h2["worker"], h1["worker"])
	}
}
