package stacks

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
)

// driftDocker is a test-local runtime.Client that only implements ServiceList
// (the surface stackdrift.InSync + Sync read); everything else embeds the
// interface and panics if invoked.
type driftDocker struct {
	runtime.Client
	svcs []runtime.Service
	err  error
}

func (d *driftDocker) ServiceList(context.Context) ([]runtime.Service, error) {
	return d.svcs, d.err
}

// specHashesFromCompose parses a rendered compose and returns each service's
// io.pmcluster.spec_hash CONTAINER label (the service-level `labels:` block),
// failing the test if any service is missing the label.
func specHashesFromCompose(t *testing.T, yml []byte) map[string]string {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Labels map[string]string `json:"labels"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal(yml, &doc); err != nil {
		t.Fatalf("parse rendered compose: %v", err)
	}
	if len(doc.Services) == 0 {
		t.Fatalf("rendered compose has no services:\n%s", yml)
	}
	out := map[string]string{}
	for name, svc := range doc.Services {
		h := svc.Labels[runtime.SpecHashLabel]
		if h == "" {
			t.Fatalf("service %q is missing the %s container label:\n%s", name, runtime.SpecHashLabel, yml)
		}
		out[name] = h
	}
	return out
}

// TestDeploy_StampsSpecHashOnEveryService verifies the app-stack render path
// stamps a distinct io.pmcluster.spec_hash CONTAINER label on every service,
// that it is deterministic across repeated deploys of the same manifest, and
// that the legacy stack-wide label is no longer stamped in deploy.labels.
func TestDeploy_StampsSpecHashOnEveryService(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	svc := newService(s, dep)
	ctx := context.Background()

	res, err := svc.Deploy(ctx, Payload{Manifest: donationCampaignManifest})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	rev, err := s.Revision(ctx, "donation-campaign", res.Revision)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	hashes := specHashesFromCompose(t, []byte(rev.RenderedYAML))
	for _, name := range []string{"db", "migration", "api"} {
		if len(hashes[name]) != 64 {
			t.Errorf("service %q spec hash = %q, want 64 hex chars", name, hashes[name])
		}
	}
	if hashes["db"] == hashes["api"] || hashes["api"] == hashes["migration"] {
		t.Errorf("distinct services share a spec hash: %v", hashes)
	}

	// The legacy stack-wide label is no longer stamped on deploy labels.
	var doc struct {
		Services map[string]struct {
			Deploy struct {
				Labels map[string]string `json:"labels"`
			} `json:"deploy"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal([]byte(rev.RenderedYAML), &doc); err != nil {
		t.Fatalf("parse rendered compose: %v", err)
	}
	for name, srv := range doc.Services {
		if _, ok := srv.Deploy.Labels[runtime.RenderedHashLabel]; ok {
			t.Errorf("service %q still carries legacy deploy label %s", name, runtime.RenderedHashLabel)
		}
	}

	// Deterministic on a repeat deploy of the same manifest.
	res2, err := svc.Deploy(ctx, Payload{Manifest: donationCampaignManifest})
	if err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	rev2, err := s.Revision(ctx, "donation-campaign", res2.Revision)
	if err != nil {
		t.Fatalf("Revision (second): %v", err)
	}
	hashes2 := specHashesFromCompose(t, []byte(rev2.RenderedYAML))
	for name, h := range hashes {
		if hashes2[name] != h {
			t.Errorf("service %q hash not deterministic: %q vs %q", name, h, hashes2[name])
		}
	}
}

// TestDeploy_OrderedLevelsKeepPerServiceSpecHash guards the multi-level trap:
// a per-level (depends_on) subset compose must carry each service's OWN full-
// render hash, never a per-subset value, or drift would redeploy every pass.
func TestDeploy_OrderedLevelsKeepPerServiceSpecHash(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	svc := newService(s, dep)
	ctx := context.Background()

	const manifest = `
app: ordered-app
env: production
domain: example.com
services:
  db:
    image: postgres:14-alpine
    volumes: [db_data:/var/lib/postgresql/data]
  migration:
    image: ghcr.io/acme/app:latest
    command: [./migrate]
    run_once: true
    depends_on: [db]
  api:
    image: ghcr.io/acme/app:latest
    replicas: 1
    depends_on: [db]
    expose:
      port: 8080
      host: api.ordered-app.example.com
`
	res, err := svc.Deploy(ctx, Payload{Manifest: manifest})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	rev, err := s.Revision(ctx, "ordered-app", res.Revision)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	full := specHashesFromCompose(t, []byte(rev.RenderedYAML))

	if len(dep.noPruneCalls) != 2 {
		t.Fatalf("DeployStackNoPrune calls = %d, want 2", len(dep.noPruneCalls))
	}
	for i, call := range dep.noPruneCalls {
		level := specHashesFromCompose(t, call.yaml)
		for name, h := range level {
			if h != full[name] {
				t.Errorf("depends_on level %d service %q hash %q != full-stack hash %q", i, name, h, full[name])
			}
		}
	}
}

// TestSync_RedeploysWhenLiveSwarmDrifted verifies Sync's live-swarm check: a
// matching stored hash is not sufficient — each live service's spec_hash
// container label must match the fresh render. A missing service or a stale
// label forces a redeploy; matching labels stay a no-op.
func TestSync_RedeploysWhenLiveSwarmDrifted(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	svc := newService(s, dep)
	ctx := context.Background()

	res, err := svc.Deploy(ctx, Payload{Manifest: donationCampaignManifest})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	rev, err := s.Revision(ctx, "donation-campaign", res.Revision)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	hashes := specHashesFromCompose(t, []byte(rev.RenderedYAML))

	matching := func() []runtime.Service {
		var out []runtime.Service
		for _, name := range []string{"db", "migration", "api"} {
			out = append(out, runtime.Service{
				Name:            "donation-campaign_" + name,
				Stack:           "donation-campaign",
				ContainerLabels: map[string]string{runtime.SpecHashLabel: hashes[name]},
			})
		}
		return out
	}

	// In sync: matching live labels → no-op.
	svc.Docker = &driftDocker{svcs: matching()}
	got, err := svc.Sync(ctx, "donation-campaign")
	if err != nil {
		t.Fatalf("Sync (in sync): %v", err)
	}
	if got.Changed {
		t.Error("Sync reported Changed=true when the live swarm matches the fresh render")
	}
	if len(dep.calls) != 1 {
		t.Errorf("deployer calls = %d, want 1 (no redeploy when live swarm matches)", len(dep.calls))
	}

	// Missing service → redeploy.
	svc.Docker = &driftDocker{svcs: matching()[:2]} // api is gone from the swarm
	got, err = svc.Sync(ctx, "donation-campaign")
	if err != nil {
		t.Fatalf("Sync (missing service): %v", err)
	}
	if !got.Changed {
		t.Error("Sync reported Changed=false when a live service is missing from the swarm")
	}
	if len(dep.calls) != 2 {
		t.Errorf("deployer calls = %d, want 2 (redeploy on a missing service)", len(dep.calls))
	}

	// Stale label on one service → redeploy.
	stale := matching()
	stale[2].ContainerLabels = map[string]string{runtime.SpecHashLabel: "stale-from-an-older-render"}
	svc.Docker = &driftDocker{svcs: stale}
	got, err = svc.Sync(ctx, "donation-campaign")
	if err != nil {
		t.Fatalf("Sync (stale label): %v", err)
	}
	if !got.Changed {
		t.Error("Sync reported Changed=false when a live service carries a stale spec-hash label")
	}
	if len(dep.calls) != 3 {
		t.Errorf("deployer calls = %d, want 3 (redeploy on a stale label)", len(dep.calls))
	}
}

// TestSync_TransientDockerErrorTreatsAsInSync verifies a transient ServiceList
// error does NOT trigger a redeploy loop: Sync logs it and continues the no-op.
func TestSync_TransientDockerErrorTreatsAsInSync(t *testing.T) {
	s := openTestStore(t)
	dep := &recordingDeployer{}
	svc := newService(s, dep)
	ctx := context.Background()

	if _, err := svc.Deploy(ctx, Payload{Manifest: donationCampaignManifest}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	svc.Docker = &driftDocker{err: errors.New("docker API down")}
	got, err := svc.Sync(ctx, "donation-campaign")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got.Changed {
		t.Error("Sync reported Changed=true on a transient docker error (must treat as in sync)")
	}
	if len(dep.calls) != 1 {
		t.Errorf("deployer calls = %d, want 1 (no redeploy on a transient docker error)", len(dep.calls))
	}
}
