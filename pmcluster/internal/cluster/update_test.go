package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/buildinfo"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/credentials"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

func openTestStore(t *testing.T, path string) (*store.Store, error) {
	t.Helper()
	return store.Open(path)
}

func openTestCipher(t *testing.T, path string) *credentials.Cipher {
	t.Helper()
	c, err := credentials.Open(path)
	if err != nil {
		t.Fatalf("credentials.Open: %v", err)
	}
	return c
}

// TestUpdate_RedeploysWhenLiveServiceLabelDrifted covers BUG-017's drift
// detection: the stored rendered hash matches the fresh render, but a live
// service carries the rendered-hash label of a DIFFERENT render — a
// half-applied deploy, a skipped service, or an upgrade that never reached it.
// The DB-only comparison reported "nothing to redeploy" forever; the live
// comparison must redeploy. It also proves the inverse (matching labels → no
// redeploy) so the detector cannot simply always fire.
func TestUpdate_RedeploysWhenLiveServiceLabelDrifted(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	// Baseline: platform stacks deployed, stored hashes stamped.
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("baseline Update: %v", err)
	}

	f := deps.Docker.(*fakeDocker)
	row, err := deps.Store.Config(ctx, "backup-stack")
	if err != nil {
		t.Fatalf("read backup-stack: %v", err)
	}
	// Recover the label the fresh render stamps from the stored render itself.
	var doc struct {
		Services map[string]struct {
			Deploy struct {
				Labels map[string]string `json:"labels"`
			} `json:"deploy"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal([]byte(row.RenderedContent), &doc); err != nil {
		t.Fatalf("parse stored render: %v", err)
	}
	freshHash := ""
	for _, s := range doc.Services {
		if h := s.Deploy.Labels[runtime.RenderedHashLabel]; h != "" {
			freshHash = h
		}
	}
	if freshHash == "" {
		t.Fatal("stored render carries no rendered-hash label")
	}

	// In sync: every live backup service carries the current label.
	for name, svc := range f.services {
		if strings.HasPrefix(name, "backup_") {
			svc.Labels = map[string]string{runtime.RenderedHashLabel: freshHash}
			f.services[name] = svc
		}
	}
	deployer := &recordingDeployer{}
	deps.Deployer = deployer
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("in-sync Update: %v", err)
	}
	if len(deployer.deployedStacks) != 0 {
		t.Fatalf("expected no stacks deployed when live labels match, got %v", deployer.deployedStacks)
	}

	// Drifted: one service still carries an older render's hash.
	svc := f.services["backup_seaweedfs"]
	svc.Labels = map[string]string{runtime.RenderedHashLabel: "stale-from-an-older-render"}
	f.services["backup_seaweedfs"] = svc

	deployer2 := &recordingDeployer{}
	deps.Deployer = deployer2
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("drifted Update: %v", err)
	}
	var backupDeployed bool
	for _, d := range deployer2.deployedStacks {
		if d.Name == "backup" {
			backupDeployed = true
		}
	}
	if !backupDeployed {
		t.Fatalf("expected the backup stack to be redeployed after label drift, got %v", deployer2.deployedStacks)
	}
}

// TestUpdate_RedeploysWhenServiceLabelMissing covers the PARTIALLY APPLIED
// deploy: some services in a stack carry the rendered-hash label while others
// do not — the shape left behind when a `stack deploy` is cut off mid-flight
// (e.g. the daemon restarts during an install). That mixed state must be
// treated as drift and re-applied.
func TestUpdate_RedeploysWhenServiceLabelMissing(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("baseline Update: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	// The mixed state is set up on the OBSERVABILITY stack: it is the one platform stack
	// with several services since the backup stack lost its archivers and kept only the
	// store.
	row, err := deps.Store.Config(ctx, "observability-stack")
	if err != nil {
		t.Fatalf("read observability-stack: %v", err)
	}
	var doc struct {
		Services map[string]struct {
			Deploy struct {
				Labels map[string]string `json:"labels"`
			} `json:"deploy"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal([]byte(row.RenderedContent), &doc); err != nil {
		t.Fatalf("parse stored render: %v", err)
	}
	freshHash := ""
	for _, s := range doc.Services {
		if h := s.Deploy.Labels[runtime.RenderedHashLabel]; h != "" {
			freshHash = h
		}
	}
	if freshHash == "" {
		t.Fatal("stored render carries no rendered-hash label")
	}

	// Stamp every observability service except one: the interrupted-deploy shape.
	// Named explicitly before, which broke silently when a service was removed from a
	// stack — so pick the first service of the stack that exists and stamp the rest.
	stamped, unstamped := 0, ""
	for name, svc := range f.services {
		if !strings.HasPrefix(name, "observability_") {
			continue
		}
		if unstamped == "" {
			unstamped = name
			svc.Labels = map[string]string{}
		} else {
			svc.Labels = map[string]string{runtime.RenderedHashLabel: freshHash}
			stamped++
		}
		f.services[name] = svc
	}
	if unstamped == "" {
		t.Fatal("fixture has no observability services")
	}
	if stamped == 0 {
		t.Fatal("fixture stamped no services; the mixed state was not set up")
	}

	deployer := &recordingDeployer{}
	deps.Deployer = deployer
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("partial-deploy Update: %v", err)
	}
	var obsDeployed bool
	for _, d := range deployer.deployedStacks {
		if d.Name == "observability" {
			obsDeployed = true
		}
	}
	if !obsDeployed {
		t.Fatalf("expected the observability stack to be redeployed after a partial deploy, got %v", deployer.deployedStacks)
	}
}

func healthyService(name string) runtime.Service {
	// Derive the stack namespace from the service name ("infra_traefik" →
	// "infra") so the existence-aware reconcile loop can see which stacks are
	// present in the swarm.
	stack := name
	if i := strings.IndexByte(name, '_'); i >= 0 {
		stack = name[:i]
	}
	return runtime.Service{Name: name, Stack: stack, Replicas: 1, Desired: 1}
}

// stubHostMutations keeps a test off the real host filesystem: Update creates the
// storage roots and the platform bind sources, and on a non-root host those are
// /var/stack paths it cannot make. A test that builds UpdateDeps by hand calls
// this itself — before it existed, two of them passed only because an earlier test
// had leaked the stub, so they failed the day the leak was fixed.
func stubHostMutations(t *testing.T) {
	t.Helper()
	origStorage, origHost := ensureStorageDirs, ensurePlatformHostDirs
	t.Cleanup(func() { ensureStorageDirs, ensurePlatformHostDirs = origStorage, origHost })
	ensureStorageDirs = func(string) error { return nil }
	ensurePlatformHostDirs = func(string) error { return nil }
	ensureVolumeDirs = func([]byte) error { return nil }
}

// seedUpdateState runs a real Up with a fresh fake docker + deployer, then
// returns a freshly-wired UpdateDeps (separate recording deployer) — plus the
// config dir shared by up and update — so update tests observe exactly what
// Update deploys against the persisted state + Docker.
func seedUpdateState(t *testing.T) (UpdateDeps, string) {
	t.Helper()
	dir := t.TempDir()
	// Both seams are package-level: leaving them stubbed would hand a no-op
	// ensurePlatformHostDirs to every test that runs AFTER this helper, which is
	// how a later test "passes" while nothing was created. Restore them.
	origStorageDirs, origHostDirs, origVolDirs := ensureStorageDirs, ensurePlatformHostDirs, ensureVolumeDirs
	t.Cleanup(func() {
		ensureStorageDirs, ensurePlatformHostDirs, ensureVolumeDirs = origStorageDirs, origHostDirs, origVolDirs
	})
	// Volume directories are the same kind of host mutation: a test that renders
	// the default root must not try to create it.
	ensureVolumeDirs = func([]byte) error { return nil }
	ensureStorageDirs = func(string) error { return nil }
	// The host-directory step is the same kind of host mutation: keep it
	// out of the real filesystem (the real helper is covered by hostpaths_test).
	ensurePlatformHostDirs = func(string) error { return nil }
	ensureVolumeDirs = func([]byte) error { return nil }
	s, err := store.Open(filepath.Join(dir, "seed.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	cipher := openTestCipher(t, filepath.Join(dir, ".key"))

	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}

	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	f := newFakeDocker()
	f.info = goodSwarmInfo()
	seedHealthySwarm(f)

	if _, err := Up(context.Background(), UpDeps{
		Store:    s,
		Cipher:   cipher,
		Docker:   f,
		Deployer: &recordingDeployer{},
		Stdout:   io.Discard,
	}, UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
		ConfigDir:               cfgDir,
		Version:                 "v0.3.0",
	}); err != nil {
		t.Fatalf("seed Up: %v", err)
	}

	// Reconstruct the post-deploy swarm state the fakeDocker's recording
	// deployer does not build on its own: every live service carries the
	// rendered-hash label the stored render stamped. Otherwise `cluster
	// update`'s drift check sees zero labelled services and (correctly)
	// redeploys every platform stack on a no-op update.
	stampRenderedHashLabels(t, s, f)

	return UpdateDeps{
		Store:    s,
		Cipher:   cipher,
		Docker:   f,
		Deployer: &recordingDeployer{},
		Stdout:   io.Discard,
	}, cfgDir
}

// TestUpdate_StorageNodeLabelsRepaired verifies the update step that keeps the
// pmcluster.storage node label in sync with the storage_nodes setting: every
// listed hostname gets the label (best-effort per-node).
func TestUpdate_StorageNodeLabelsRepaired(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-1,node-2"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	// seed's fakeDocker has no nodes; give it the two hostnames.
	f := deps.Docker.(*fakeDocker)
	// Storage nodes are managers (a worker cannot read the control plane), so the
	// fixture is two managers — a worker in this list is now pruned, which
	// TestUpdate_DropsWorkerFromStorageNodes covers.
	f.nodes = []runtime.Node{
		{Hostname: "node-1", ID: "n1", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
		{Hostname: "node-2", ID: "n2", Role: "manager", Status: "ready", Availability: "active"},
	}

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(f.nodeLabels) != 2 {
		t.Fatalf("expected 2 SetNodeLabel calls, got %v", f.nodeLabels)
	}
	for _, l := range f.nodeLabels {
		if l != runtime.StorageNodeLabel+"=true" {
			t.Errorf("unexpected label call %q", l)
		}
	}
}

// TestUpdate_ClearsStaleStorageLabel verifies BUG-019b: a node removed from the
// storage_nodes setting by any other path keeps pmcluster.storage=true forever,
// which the backup agent's placement constraint and the stateful-storage logic
// still honour. The update step must clear the label on every node that carries
// it but is no longer in the resolved list.
func TestUpdate_AdoptsLabeledNodeIntoStorageNodes(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-2"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-1", ID: "n1", Role: "manager", Status: "ready", Availability: "active",
			Labels: map[string]string{runtime.StorageNodeLabel: "true"}},
		{Hostname: "node-2", ID: "n2", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
	}
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), "")
	if !strings.Contains(got, "node-1") {
		t.Fatalf("a labeled node must be adopted into storage_nodes, got %q", got)
	}
	for _, l := range f.nodeLabels {
		if l == runtime.StorageNodeLabel+"=" {
			t.Fatalf("the adopted node must not have its label cleared: %v", f.nodeLabels)
		}
	}
}
func TestUpdate_NoOpWhenNothingChanged(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	var out bytes.Buffer
	deps.Stdout = &out
	res, err := Update(context.Background(), deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	deployer := deps.Deployer.(*recordingDeployer)
	if len(deployer.deployedStacks) != 0 {
		t.Errorf("expected no stacks deployed on no-op, got %v", deployer.deployedStacks)
	}
	if res.OTelCreated || res.TraefikCreated || res.CertCreated || res.KeyCreated {
		t.Errorf("no-op update reported changes: %+v", res)
	}
	if len(res.ConfigsChanged) != 0 {
		t.Errorf("no-op update must replace no rendered configs, got %v", res.ConfigsChanged)
	}
	// The summary may say "nothing to redeploy" ONLY when neither axis moved.
	if !strings.Contains(out.String(), "no stacks re-deployed and no configs replaced") {
		t.Errorf("no-op summary must state specifically that neither stacks nor configs changed, got:\n%s", out.String())
	}
}

// TestUpdate_ReportsReplacedConfigWithoutStackDeploy covers the untrustworthy
// summary: a run that replaced a rendered CONFIG while re-deploying no stack
// used to print "No rendered content changed — nothing to redeploy", because
// only the stack axis was consulted. Here the platform stacks are legitimately
// settled (rendered hash matches, live labels match) and the only thing that
// moves is a rendered config object that has to be (re)created — the result
// must list it in ConfigsChanged and the summary must name it.
func TestUpdate_ReportsReplacedConfigWithoutStackDeploy(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	// Baseline: a full no-op — every config object already exists.
	base, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("baseline Update: %v", err)
	}
	if base.OTelConfig == "" {
		t.Fatal("baseline did not report an OTel config name")
	}
	if slices.Contains(base.ConfigsChanged, "pmcluster_otel_config") {
		t.Fatalf("baseline should not replace the OTel config, got %v", base.ConfigsChanged)
	}

	// Drop ONLY the rendered OTel config object from the Swarm. Nothing else
	// moves: the stacks' rendered content (and its stored hash) is unchanged,
	// so their fresh render still embeds the very same config name. This is
	// the config-replaced/no-stack-redeployed shape the summary misreported.
	f := deps.Docker.(*fakeDocker)
	delete(f.configs, base.OTelConfig)

	var out bytes.Buffer
	deps.Stdout = &out
	deployer := &recordingDeployer{}
	deps.Deployer = deployer

	res, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(deployer.deployedStacks) != 0 {
		t.Fatalf("fixture should re-deploy no stack, got %v", deployer.deployedStacks)
	}
	if len(res.StacksDeployed) != 0 {
		t.Fatalf("StacksDeployed should be empty, got %v", res.StacksDeployed)
	}
	if !slices.Contains(res.ConfigsChanged, "pmcluster_otel_config") {
		t.Errorf("ConfigsChanged must report the replaced rendered config, got %v", res.ConfigsChanged)
	}
	summary := out.String()
	if !strings.Contains(summary, "pmcluster_otel_config") {
		t.Errorf("summary must name the replaced config, got:\n%s", summary)
	}
	if strings.Contains(summary, "nothing to redeploy") {
		t.Errorf("summary must not claim nothing happened while a config was replaced, got:\n%s", summary)
	}
}

// failingDeployer records deploys like recordingDeployer but fails any
// DeployStack whose stack name is in the failNames set.
type failingDeployer struct {
	deployedStacks []string
	failNames      map[string]bool
}

func (f *failingDeployer) DeployStack(_ context.Context, name string, composeYAML []byte) error {
	f.deployedStacks = append(f.deployedStacks, name)
	if f.failNames[name] {
		return errors.New("simulated deploy failure")
	}
	return nil
}

func (f *failingDeployer) DeployStackNoPrune(_ context.Context, name string, composeYAML []byte) error {
	f.deployedStacks = append(f.deployedStacks, name)
	if f.failNames[name] {
		return errors.New("simulated deploy failure")
	}
	return nil
}

func (f *failingDeployer) PruneStack(_ context.Context, name string, _ []byte) error { return nil }
func (f *failingDeployer) RemoveStack(_ context.Context, name string) error          { return nil }
func (f *failingDeployer) ForceUpdateService(_ context.Context, fullName string) error {
	return nil
}
func (f *failingDeployer) PruneStaleContainers(_ context.Context, _ string, _ string) error {
	return nil
}

// TestUpdate_FailedDeployLeavesStaleHashRetriedOnNextUpdate verifies BUG-009:
// a failed platform-stack deploy must NOT stamp the rendered hash, so the next
// `cluster update` retries the deploy instead of silently skipping it (the
// swarm never received the stack, but the old code marked it up-to-date).
//
// The vehicle used to be the backup stack, whose per-volume archiver was the one
// service that re-rendered when the storage-node setting changed. That service is
// gone from the binary, so this uses the edge stack and a version bump — which
// still changes the rendered image tag, and therefore the hash.
func TestUpdate_FailedDeployLeavesStaleHashRetriedOnNextUpdate(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("baseline Update: %v", err)
	}
	row, err := deps.Store.Config(ctx, string(StackEdge)+"-stack")
	if err != nil {
		t.Fatalf("Config edge-stack: %v", err)
	}
	beforeHash := row.RenderedHash

	// Changing the domain re-renders the edge stack (its Traefik router host) →
	// it must be redeployed. Make that deploy fail.
	if err := deps.Store.SetSetting(ctx, SettingDomain(), "changed.example.com"); err != nil {
		t.Fatalf("SetSetting domain: %v", err)
	}
	failing := &failingDeployer{failNames: map[string]bool{string(StackEdge): true}}
	deps.Deployer = failing

	_, err = Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err == nil {
		t.Fatalf("expected Update to fail when the edge deploy fails")
	}

	// The edge-stack hash must be UNCHANGED after the failed deploy.
	row, err = deps.Store.Config(ctx, string(StackEdge)+"-stack")
	if err != nil {
		t.Fatalf("Config edge-stack: %v", err)
	}
	if row.RenderedHash != beforeHash {
		t.Errorf("BUG-009: failed deploy stamped a new rendered hash (before=%q after=%q); next update would skip redeploy",
			beforeHash, row.RenderedHash)
	}

	// A second update (deploy now succeeding) must RETRY the edge stack —
	// proving the stale hash isn't blocking redeploy.
	deps.Deployer = &recordingDeployer{}
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("retry Update: %v", err)
	}
	deployer := deps.Deployer.(*recordingDeployer)
	found := false
	for _, rec := range deployer.deployedStacks {
		if rec.Name == string(StackEdge) {
			found = true
		}
	}
	if !found {
		t.Errorf("BUG-009: the edge stack was NOT redeployed on the update after a failed deploy")
	}
}

// TestUpdate_EnablingSSOSelfHealsMissingCookieSecret verifies that enabling
// SSO on an existing cluster whose bootstrap predates the sso_cookie_secret
// credential self-heals: cluster update mints the credential + Swarm secret
// (idempotent Ensure) instead of erroring, and deploys the sso stack.
func TestUpdate_EnablingSSOSelfHealsMissingCookieSecret(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	// Simulate a cluster whose bootstrap predates the SSO credential: the
	// seed Up created it via Bootstrap, so remove the row + Swarm secret to
	// reproduce the legacy state cluster update must self-heal.
	if _, err := deps.Store.Credential(ctx, "sso_cookie_secret"); err != nil {
		t.Fatalf("seed should have bootstrapped sso_cookie_secret: %v", err)
	}
	if _, err := deps.Store.DB().ExecContext(ctx, "DELETE FROM managed_credentials WHERE name = ?", "sso_cookie_secret"); err != nil {
		t.Fatalf("delete sso_cookie_secret row: %v", err)
	}
	if err := deps.Docker.SecretRemove(ctx, "sso_cookie_secret"); err != nil {
		t.Fatalf("remove sso_cookie_secret swarm secret: %v", err)
	}

	for k, v := range map[string]string{
		SettingSSOEnabled():      "true",
		SettingSSOProvider():     "github",
		SettingSSOClientID():     "client-id",
		SettingSSOClientSecret(): "client-secret",
		SettingSSOGitHubOrg():    "nextrum-s",
	} {
		if err := deps.Store.SetSetting(ctx, k, v); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
	}

	res, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("Update with SSO enabled: %v", err)
	}

	mc, err := deps.Store.Credential(ctx, "sso_cookie_secret")
	if err != nil {
		t.Fatalf("sso_cookie_secret credential should have been minted: %v", err)
	}
	if mc.SwarmSecretName != "sso_cookie_secret" {
		t.Errorf("SwarmSecretName = %q, want sso_cookie_secret", mc.SwarmSecretName)
	}

	deployer := deps.Deployer.(*recordingDeployer)
	var ssoDeployed bool
	for _, d := range deployer.deployedStacks {
		if d.Name == "sso" {
			ssoDeployed = true
			for _, want := range []string{"client-id", "client-secret", "nextrum-s", "sso_cookie_secret", "sso.test.example.com"} {
				if !strings.Contains(d.YAML, want) {
					t.Errorf("sso deploy YAML missing %q", want)
				}
			}
		}
	}
	if !ssoDeployed {
		t.Errorf("expected sso stack deployed, got %v", deployer.deployedStacks)
	}
	if !slices.Contains(res.StacksDeployed, "sso") {
		t.Errorf("UpdateResult.StacksDeployed should include sso, got %v", res.StacksDeployed)
	}

	// Second run: credential now exists, Ensure is a no-op, sso still converges.
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("second Update with SSO enabled: %v", err)
	}
}

// TestUpdate_VersionBumpRedeploysEdgeWithPinnedTag verifies the edge stack
// pins the pmcluster release tag by default, so a version bump re-renders the
// edge stack with the new tag and re-deploys the edge. This keeps the edge
// image in lock-step with the binary (no more stale :latest on nodes). Since
// the config templates are stamped with the build version, a version bump also
// rotates the OTel + Traefik configs → observability + infra re-deploy too.
func TestUpdate_VersionBumpRedeploysEdgeWithPinnedTag(t *testing.T) {
	t.Setenv(EdgeImageEnv, "")
	deps, cfgDir := seedUpdateState(t)

	origVersion := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = origVersion })
	buildinfo.Version = "v0.3.1"

	res, err := Update(context.Background(), deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.1"})
	if err != nil {
		t.Fatalf("bump Update: %v", err)
	}
	if !res.EdgeCreated {
		t.Error("version bump should re-render the edge stack (new pinned tag → EdgeCreated)")
	}
	if !res.EdgeDeployed {
		t.Error("version bump should re-deploy the edge with the new pinned tag")
	}
	if res.OTelCreated || res.TraefikCreated {
		t.Error("version bump must NOT rotate OTel + Traefik configs (no version stamping — content is hash-compared)")
	}
	deployer := deps.Deployer.(*recordingDeployer)
	got := make([]string, 0, len(deployer.deployedStacks))
	for _, d := range deployer.deployedStacks {
		got = append(got, d.Name)
	}
	want := []string{"edge"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("version bump should re-deploy %v (edge image repinned, configs content-stable), got %v", want, got)
	}
}

// TestUpdate_EdgeImagePinRedeploysEdge verifies setting PMCLUSTER_EDGE_IMAGE
// (the way an operator ships a new edge release) changes the rendered edge
// compose → a new edge content fingerprint → an edge-only redeploy (no version
// bump in play, so the OTel/Traefik configs are untouched).
func TestUpdate_EdgeImagePinRedeploysEdge(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)

	t.Setenv(EdgeImageEnv, "")
	noopUp := &recordingDeployer{}
	deps.Deployer = noopUp
	if _, err := Update(context.Background(), deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("no-op Update: %v", err)
	}
	if len(noopUp.deployedStacks) != 0 {
		t.Fatalf("expected no deploy on no-op update, got %v", noopUp.deployedStacks)
	}

	t.Setenv(EdgeImageEnv, "v9.9.9")
	pinUp := &recordingDeployer{}
	deps.Deployer = pinUp
	res, err := Update(context.Background(), deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("pin Update: %v", err)
	}
	if !res.EdgeCreated {
		t.Error("expected edge content fingerprint to change when the edge image is pinned (EdgeCreated)")
	}
	if !res.EdgeDeployed {
		t.Error("expected EdgeDeployed=true when the edge image is pinned")
	}
	if len(pinUp.deployedStacks) != 1 || pinUp.deployedStacks[0].Name != "edge" {
		t.Errorf("expected only the edge stack re-deployed on image pin, got %v", pinUp.deployedStacks)
	}
	for _, d := range pinUp.deployedStacks {
		if !strings.Contains(string(d.YAML), "ghcr.io/hazemarian/pmcluster-edge:v9.9.9") {
			t.Errorf("edge stack should pin image :v9.9.9, got:\n%s", d.YAML)
		}
	}
}

func TestUpdate_ConfigsUseSeedVersionedNames(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	res, err := Update(context.Background(), deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	// Content-addressed naming: the seeded OTel + Traefik configs are
	// materialized as <base>_<sha8> objects. Same content → same name → reuse
	// (no number is ever added).
	if !strings.HasPrefix(res.OTelConfig, "pmcluster_otel_config_") {
		t.Errorf("OTelConfig = %q, want pmcluster_otel_config_<sha8>", res.OTelConfig)
	}
	if !strings.HasPrefix(res.TraefikConfig, "pmcluster_traefik_dynamic_") {
		t.Errorf("TraefikConfig = %q, want pmcluster_traefik_dynamic_<sha8>", res.TraefikConfig)
	}
}

// TestUpdate_PasswordRotationRedeploysObservabilityAndInfra verifies the
// render-level semantics: the OTel collector config authenticates with the ROOT
// admin credentials (Basic base64(email:password)) — the same ones OpenObserve
// itself runs with — so a password rotation DOES re-create the OTel config and
// re-deploy observability. The observability stack compose embeds
// ZO_ROOT_USER_PASSWORD directly AND the traefik-dynamic config embeds the OO
// root credentials in the openobserve-auto-auth middleware, so both stacks'
// rendered content changes and BOTH observability + infra are re-deployed —
// applying the new password to the running service and to the Traefik-injected
// Authorization header.
func TestUpdate_PasswordRotationRedeploysObservabilityAndInfra(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)

	ctx := context.Background()
	newPass, err := RandomPassword()
	if err != nil {
		t.Fatalf("random password: %v", err)
	}
	ct, err := deps.Cipher.Encrypt([]byte(newPass))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := deps.Store.RotateCredential(ctx, "observability_admin", ct); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	res, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !res.OTelCreated {
		t.Error("OTel config should be re-created after a password rotation (collector embeds the admin basic auth)")
	}
	if res.OTelConfig == "pmcluster_otel_config_v1" {
		t.Error("OTelConfig should have been minted to a new version after rotation")
	}
	deployer := deps.Deployer.(*recordingDeployer)
	// Three stacks, not two: the credential reaches the observability stack (its
	// env), infra (the traefik-dynamic auto-auth middleware) AND the edge console
	// (OBSERVABILITY_BASIC_AUTH, which its /sso-bridge page writes into the
	// backend SPA's browser storage). Any one of them left stale would leave a
	// login or an ingest path on the old password.
	if len(deployer.deployedStacks) != 3 {
		t.Fatalf("expected observability + infra + edge re-deployed (password env, auto-auth middleware and the sign-in bridge), got %v", deployer.deployedStacks)
	}
	if !res.TraefikCreated {
		t.Error("traefik-dynamic config should be re-created (openobserve-auto-auth middleware embeds the NEW password)")
	}
	var observability, infra, edge string
	for _, d := range deployer.deployedStacks {
		switch d.Name {
		case "observability":
			observability = d.YAML
		case "infra":
			infra = d.YAML
		case "edge":
			edge = d.YAML
		}
	}
	if observability == "" {
		t.Fatal("observability was not re-deployed")
	}
	if infra == "" {
		t.Fatal("infra was not re-deployed")
	}
	// LoadComposeFile escapes '$' as '$$' for Docker Compose variable
	// safety (escapeComposeDollar), so assert on the escaped form —
	// a raw "$" in a random password would otherwise flake the match.
	if !strings.Contains(string(observability), escapeComposeDollar(newPass)) {
		t.Errorf("observability re-deploy must carry the NEW password in ZO_ROOT_USER_PASSWORD")
	}
	// The edge carries the credential as the base64 the injection middleware
	// sends, so it must change with the rotation too.
	newBasicAuth := observabilityBasicAuth("ops@example.com", newPass)
	if !strings.Contains(edge, escapeComposeDollar(newBasicAuth)) {
		t.Errorf("edge re-deploy must carry the NEW credential for the sign-in bridge")
	}
}

// TestUpdate_TLSNotACMEWithoutCertPathsErrorsIfNoACMEEmail reproduces the latent
// bug where `cluster update` keyed its TLS cert/ACME branch on state.Mode=="cert"
// while the infra-stack template keys on ACMEEmail emptiness. On a box whose TLS
// mode was never persisted (mode="", ACMEEmail="", no cert/key paths — the exact
// situation on the live box before the workaround), the old code silently loaded
// no cert/key, leaving secrets(cert)/secrets(key) empty while the template
// still rendered the `[[ if not .ACMEEmail ]]` block → a dangling `:` in the
// global secrets → invalid YAML on `cluster update`. The fix: an empty ACMEEmail
// ALWAYS requires cert/key paths, so update must fail loudly here rather than
// emit broken config.
func TestUpdate_TLSNotACMEWithoutCertPathsErrorsIfNoACMEEmail(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "tls.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	cipher := openTestCipher(t, filepath.Join(dir, ".key"))

	ctx := context.Background()

	if err := s.SetSetting(ctx, settingDomain, "test.example.com"); err != nil {
		t.Fatalf("persist domain: %v", err)
	}
	ct, err := cipher.Encrypt([]byte("pass"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := s.InsertCredential(ctx, &store.ManagedCredential{
		Name: "observability_admin", Kind: string(KindObservability),
		Username: "ops@example.com", PasswordCiphertext: ct,
	}); err != nil {
		t.Fatalf("insert observability_admin: %v", err)
	}

	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}

	f := newFakeDocker()
	f.info = goodSwarmInfo()
	seedHealthySwarm(f)

	stubHostMutations(t)
	_, err = Update(ctx, UpdateDeps{
		Store:    s,
		Cipher:   cipher,
		Docker:   f,
		Deployer: &recordingDeployer{},
		Stdout:   io.Discard,
	}, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err == nil {
		t.Fatal("expected an error: ACMEEmail empty with no persisted cert/key paths must fail loudly, not emit invalid YAML")
	}
	if !strings.Contains(err.Error(), "no cert/key paths are persisted") {
		t.Errorf("error should explain the missing cert/key paths, got: %v", err)
	}
}

// TestPruneEmptyPlatformStack is the single-node case, in miniature: a retired platform service left
// a stack rendering an empty document. Skipping the empty render is right when nothing is live
// and wrong when something is — the service then survives the very update that removed it from
// the template (`control-plane-backup` stayed 1/1).
//
// It PRUNES and does not remove the stack: `docker stack rm` takes the stack's network with it
// asynchronously, and a render that becomes non-empty again a moment later then fails to deploy
// with "network backup_net not found" (measured on the shared swarm).
func TestPruneEmptyPlatformStack(t *testing.T) {
	ctx := context.Background()
	emptyCompose := []byte("services: {}\n")
	newDeps := func(liveServices ...string) (*fakeDocker, *recordingDeployer) {
		f := newFakeDocker()
		for _, name := range liveServices {
			f.services[name] = runtime.Service{ID: name, Name: name, Stack: "backup"}
		}
		return f, &recordingDeployer{}
	}

	t.Run("prunes when services are still live", func(t *testing.T) {
		f, dep := newDeps("backup_control-plane-backup")
		var out bytes.Buffer
		pruned, err := pruneEmptyPlatformStack(ctx, &out, f, dep, StackBackup, emptyCompose)
		if err != nil {
			t.Fatalf("pruneEmptyPlatformStack: %v", err)
		}
		if !pruned {
			t.Fatal("a stack rendering nothing over a live service must be pruned")
		}
		if len(dep.prunedStacks) != 1 || dep.prunedStacks[0] != "backup" {
			t.Fatalf("prunedStacks = %v, want [backup]", dep.prunedStacks)
		}
		if len(dep.removedStacks) != 0 {
			t.Errorf("removedStacks = %v: removing the stack takes its network with it", dep.removedStacks)
		}
		if !strings.Contains(out.String(), "renders no services") {
			t.Errorf("the operator was not told what happened: %q", out.String())
		}
	})

	t.Run("a genuinely empty stack is a no-op", func(t *testing.T) {
		f, dep := newDeps()
		pruned, err := pruneEmptyPlatformStack(ctx, io.Discard, f, dep, StackBackup, emptyCompose)
		if err != nil {
			t.Fatalf("pruneEmptyPlatformStack: %v", err)
		}
		if pruned || len(dep.prunedStacks) != 0 {
			t.Fatalf("pruned %v for a stack that was never live", dep.prunedStacks)
		}
	})

	t.Run("a docker error prunes nothing", func(t *testing.T) {
		f, dep := newDeps("backup_control-plane-backup")
		f.serviceListErr = errors.New("docker is unhappy")
		pruned, err := pruneEmptyPlatformStack(ctx, io.Discard, f, dep, StackBackup, emptyCompose)
		if err != nil || pruned || len(dep.prunedStacks) != 0 {
			t.Fatalf("a flaky ServiceList must leave the stack alone, got pruned=%v err=%v", pruned, err)
		}
	})
}

// TestUpdate_ACMEModeDoesNotRequireCertPaths ensures that a box in ACME mode
// (ACMEEmail persisted non-empty) updates without demanding cert/key paths and
// without a TLS error — update keys its branch on ACMEEmail exactly like the
// infra template, so the two never diverge.
func TestUpdate_ACMEModeDoesNotRequireCertPaths(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "tls.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	cipher := openTestCipher(t, filepath.Join(dir, ".key"))

	ctx := context.Background()
	if err := s.SetSetting(ctx, settingDomain, "test.example.com"); err != nil {
		t.Fatalf("persist domain: %v", err)
	}
	if err := s.SetSetting(ctx, settingTLSMode, "acme"); err != nil {
		t.Fatalf("persist tls_mode: %v", err)
	}
	if err := s.SetSetting(ctx, settingTLSACME, "ops@example.com"); err != nil {
		t.Fatalf("persist acme email: %v", err)
	}
	ct, err := cipher.Encrypt([]byte("pass"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := s.InsertCredential(ctx, &store.ManagedCredential{
		Name: "observability_admin", Kind: string(KindObservability),
		Username: "ops@example.com", PasswordCiphertext: ct,
	}); err != nil {
		t.Fatalf("insert observability_admin: %v", err)
	}

	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}

	f := newFakeDocker()
	f.info = goodSwarmInfo()
	seedHealthySwarm(f)

	stubHostMutations(t)
	if _, err := Update(ctx, UpdateDeps{
		Store:    s,
		Cipher:   cipher,
		Docker:   f,
		Deployer: &recordingDeployer{},
		Stdout:   io.Discard,
	}, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("ACME-mode update should succeed without cert/key paths, got: %v", err)
	}
}

// TestUpdate_AbsentStackRedeployedDespiteMatchingHash verifies the
// existence-aware reconcile: a stack whose rendered hash is unchanged but whose
// services are absent from the swarm (a wiped Swarm) is redeployed.
func TestUpdate_AbsentStackRedeployedDespiteMatchingHash(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	// Baseline no-op update: every stack present + hash matched.
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("baseline Update: %v", err)
	}

	// Simulate a wiped swarm: the backup stack's services are gone.
	f := deps.Docker.(*fakeDocker)
	for name := range f.services {
		if strings.HasPrefix(name, "backup_") {
			delete(f.services, name)
		}
	}

	deployer := &recordingDeployer{}
	deps.Deployer = deployer
	res, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	var backupDeployed bool
	for _, d := range deployer.deployedStacks {
		if d.Name == "backup" {
			backupDeployed = true
		}
	}
	if !backupDeployed {
		t.Errorf("absent backup stack was not redeployed despite matching hash: %v", deployer.deployedStacks)
	}
	if !slices.Contains(res.StacksDeployed, "backup") {
		t.Errorf("StacksDeployed should include backup, got %v", res.StacksDeployed)
	}
}

// TestUpdate_ReEnsuresNetworks verifies `cluster update` re-creates the
// external overlay networks that only `cluster up` used to ensure.
func TestUpdate_ReEnsuresNetworks(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	f := deps.Docker.(*fakeDocker)
	delete(f.networks, "traefik-net")
	delete(f.networks, "monitoring-net")

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	for _, name := range []string{"traefik-net", "monitoring-net"} {
		if _, ok := f.networks[name]; !ok {
			t.Errorf("network %s was not re-ensured by update", name)
		}
	}
}

// TestUpdate_MissingManagedCredentialSecretRecreated verifies update
// re-materializes a managed-credential Swarm secret from the DB ciphertext
// before the stack reconcile, without rotating the credential.
func TestUpdate_MissingManagedCredentialSecretRecreated(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	before, err := deps.Store.Credential(ctx, "traefik_dashboard")
	if err != nil {
		t.Fatalf("Credential traefik_dashboard: %v", err)
	}

	if err := deps.Docker.SecretRemove(ctx, "admin_credentials"); err != nil {
		t.Fatalf("remove admin_credentials: %v", err)
	}

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	f := deps.Docker.(*fakeDocker)
	if _, ok := f.secrets["admin_credentials"]; !ok {
		t.Fatal("admin_credentials swarm secret was not re-materialized by update")
	}

	after, err := deps.Store.Credential(ctx, "traefik_dashboard")
	if err != nil {
		t.Fatalf("Credential traefik_dashboard (after): %v", err)
	}
	if !bytes.Equal(before.PasswordCiphertext, after.PasswordCiphertext) {
		t.Error("credential ciphertext changed (rotated) — materialization must never rotate")
	}
}

// TestUpdate_SwarmIDChangeForcesRedeploy verifies a changed (or newly-seen)
// Swarm cluster ID force-redeploys every platform stack and persists the ID.
func TestUpdate_SwarmIDChangeForcesRedeploy(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	f := deps.Docker.(*fakeDocker)
	f.swarmID = "swarm-v2"
	deployer := &recordingDeployer{}
	deps.Deployer = deployer

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update after swarm ID change: %v", err)
	}

	got := map[string]bool{}
	for _, d := range deployer.deployedStacks {
		got[d.Name] = true
	}
	for _, s := range []string{"observability", "infra", "edge", "backup"} {
		if !got[s] {
			t.Errorf("swarm-ID change should force redeploy of %s, got %v", s, deployer.deployedStacks)
		}
	}
	if v := deps.Store.SettingDefault(ctx, settingSwarmID, ""); v != "swarm-v2" {
		t.Errorf("swarm_id setting = %q, want swarm-v2", v)
	}

	// Second update with the same ID: no change → no redeploy.
	deployer2 := &recordingDeployer{}
	deps.Deployer = deployer2
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("second Update: %v", err)
	}
	if len(deployer2.deployedStacks) != 0 {
		t.Errorf("expected no redeploy on unchanged swarm ID, got %v", deployer2.deployedStacks)
	}
}

// TestUpdate_ForceRedeploysAllStacks verifies the `cluster reset` force mode:
// every platform stack is redeployed regardless of hash or existence.
func TestUpdate_ForceRedeploysAllStacks(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)

	deployer := &recordingDeployer{}
	deps.Deployer = deployer

	if _, err := Update(context.Background(), deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0", Force: true}); err != nil {
		t.Fatalf("Update force: %v", err)
	}

	got := map[string]bool{}
	for _, d := range deployer.deployedStacks {
		got[d.Name] = true
	}
	for _, s := range []string{"observability", "infra", "edge", "backup"} {
		if !got[s] {
			t.Errorf("force update should redeploy %s, got %v", s, deployer.deployedStacks)
		}
	}
}

// TestUpdate_LeaderBecomesAStorageNodeWhenNoneIsSet is the single-node case: one manager, hourly
// verified backups, `storage_nodes` never set — so nobody was designated, `doctor` failed the
// backup-coverage check with "not a storage node", and the check was right about the flag
// while the data was in fact backed up.
//
// The reconcile documents "the leader MUST be a storage node" and implements it thirty lines
// below an `if raw == "" { return nil }`. Every fresh install starts empty, so that return
// silently disabled the invariant — and the label stamping that makes the coverage check
// agree — on exactly the clusters that had never configured anything.
func TestUpdate_LeaderBecomesAStorageNodeWhenNoneIsSet(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), ""); got != "" {
		t.Fatalf("precondition: storage_nodes = %q, want empty", got)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "solo-host", ID: "n1", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
	}
	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), "")
	if got != "solo-host" {
		t.Fatalf("storage_nodes = %q, want the leader designated — an empty setting means \"nothing designated yet\", not \"designation disabled\" (output:\n%s)", got, out.String())
	}
	labelled := false
	for _, l := range f.nodeLabels {
		if l == runtime.StorageNodeLabel+"=true" {
			labelled = true
		}
	}
	if !labelled {
		t.Fatalf("the leader was not labelled %s=true, so the coverage check still calls it a non-storage node: %v (output:\n%s)",
			runtime.StorageNodeLabel, f.nodeLabels, out.String())
	}
}

// TestUpdate_InstallsTheBackupAgentOnAStorageNode is ADR 0008: a node that is a storage node
// ends every update with a working backup agent. The agent used to be opt-in per node with
// nothing tracking adoption — measured on production 2026-11-16, a storage node held a live
// stack for weeks with no unit, no timer and no policy.
func TestUpdate_InstallsTheBackupAgentOnAStorageNode(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-a"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-a", ID: "na", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.StorageNodeLabel: "true"}},
		{Hostname: "node-b", ID: "nb", Role: "worker", Status: "ready", Availability: "active"},
	}
	// The reconcile asks the LOCAL hostname; pin it to the storage node for this test.
	prevHost := localHostnameFn
	localHostnameFn = func() (string, error) { return "node-a", nil }
	t.Cleanup(func() { localHostnameFn = prevHost })

	var installed int
	deps.EnsureBackupAgent = func(_ io.Writer, configPath string) error {
		installed++
		if configPath == "" {
			t.Error("the agent was installed with no config path to write its policy from")
		}
		return nil
	}
	var out bytes.Buffer
	deps.Stdout = &out
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, ConfigPath: "/tmp/config.yaml", Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if installed != 1 {
		t.Fatalf("the backup agent was installed %d time(s), want exactly 1 (output:\n%s)", installed, out.String())
	}
}

// TestUpdate_LeavesTheBackupAgentAloneOnANonStorageNode: a worker must not get an agent (it
// would snapshot an empty directory), and a node that is not designated must not either.
func TestUpdate_LeavesTheBackupAgentAloneOnANonStorageNode(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-a"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-a", ID: "na", Role: "manager", Status: "ready", Availability: "active", IsLeader: true},
		{Hostname: "node-b", ID: "nb", Role: "manager", Status: "ready", Availability: "active"},
	}
	prevHost := localHostnameFn
	localHostnameFn = func() (string, error) { return "node-b", nil }
	t.Cleanup(func() { localHostnameFn = prevHost })

	var installed int
	deps.EnsureBackupAgent = func(io.Writer, string) error { installed++; return nil }
	deps.Stdout = io.Discard
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, ConfigPath: "/tmp/config.yaml", Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if installed != 0 {
		t.Fatalf("a non-storage node received a backup agent (%d install(s))", installed)
	}
}

// TestUpdate_StorageSetSurvivesLeadershipChange is the regression for the
// incident: leadership moved from node-4-m to node-5-m and the apply
// rewrote storage_nodes (removing the former leader, adding the new one), which
// silently took the backup agent off one node and put it on another.
//
// Storage membership is the operator's setting. A manager that loses leadership
// is still a manager, so it stays a storage node until the operator demotes it,
// and the set must come out of the reconcile byte-identical.
func TestUpdate_StorageSetSurvivesLeadershipChange(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	const before = "node-a,node-b"
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), before); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	// A pre-fix cluster still carries the cursor it used to demote the former
	// leader. It must not drive anything any more.
	if err := deps.Store.SetSetting(ctx, "storage_leader", "node-a"); err != nil {
		t.Fatalf("SetSetting storage_leader: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		// node-a led until tonight; it is still a manager and still storage.
		{Hostname: "node-a", ID: "na", Role: "manager", Status: "ready", Availability: "active"},
		{Hostname: "node-b", ID: "nb", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
	}
	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), ""); got != before {
		t.Fatalf("storage_nodes = %q, want %q byte-identical — a leadership change is not consent to rewrite it (output:\n%s)", got, before, out.String())
	}
	for _, l := range f.nodeLabels {
		if l == runtime.StorageNodeLabel+"=" {
			t.Fatalf("the former leader's storage label was cleared: %v (output:\n%s)", f.nodeLabels, out.String())
		}
	}
	// Both managers are storage nodes, so both are labelled.
	if len(f.nodeLabels) != 2 {
		t.Fatalf("expected both storage nodes to be labelled, got %v", f.nodeLabels)
	}
}

// TestUpdate_AddsLeaderToStorageNodes pins the one-directional invariant: the
// leader must be a storage node (the backup agent and the edge run there), so an
// update that finds storage_nodes without the leader re-adds it and labels it.
// The OTHER direction — losing leadership — removes nothing; that is
// TestUpdate_StorageSetSurvivesLeadershipChange.
func TestUpdate_AddsLeaderToStorageNodes(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-2"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-1", ID: "n1", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
		{Hostname: "node-2", ID: "n2", Role: "manager", Status: "ready", Availability: "active"},
	}
	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), "")
	if !strings.Contains(got, "node-1") {
		t.Fatalf("the leader must be added to storage_nodes, got %q", got)
	}
	if !strings.Contains(got, "node-2") {
		t.Fatalf("the operator's existing entry was dropped: %q", got)
	}
	if len(f.nodeLabels) != 2 {
		t.Fatalf("expected the label for both storage nodes, got %v", f.nodeLabels)
	}
	if !strings.Contains(out.String(), "must be a storage node") {
		t.Fatalf("the apply must say why the leader was added, output:\n%s", out.String())
	}
}

// The leader is already in storage_nodes and still leads: nothing about the set
// changes, and no warning is printed for a non-event.
func TestUpdate_LeaderAlreadyAStorageNodeChangesNothing(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	const before = "node-a,node-b"
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), before); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-a", ID: "na", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
		{Hostname: "node-b", ID: "nb", Role: "manager", Status: "ready", Availability: "active"},
	}
	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), ""); got != before {
		t.Fatalf("storage_nodes changed on a no-op apply: %q, want %q", got, before)
	}
	if len(f.nodeLabels) != 2 {
		t.Fatalf("expected both storage nodes to be labelled, got %v", f.nodeLabels)
	}
	for _, l := range f.nodeLabels {
		if l != runtime.StorageNodeLabel+"=true" {
			t.Fatalf("a no-op apply must only stamp =true, saw %q in %v", l, f.nodeLabels)
		}
	}
	if strings.Contains(out.String(), "added to storage_nodes") {
		t.Fatalf("a no-op must not report an add, output:\n%s", out.String())
	}
}

// Leadership moves onto a manager that was not a storage node: the new leader is
// added (invariant 1), and the FORMER leader stays (the bug being fixed).
func TestUpdate_NewLeaderAddedAndFormerLeaderKept(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-a"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-a", ID: "na", Role: "manager", Status: "ready", Availability: "active"},
		{Hostname: "node-b", ID: "nb", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
	}

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), "")
	if !containsStorageNode(splitStorageNodes(got), "node-a") {
		t.Fatalf("the former leader was removed from storage_nodes: %q", got)
	}
	if !containsStorageNode(splitStorageNodes(got), "node-b") {
		t.Fatalf("the new leader was not added to storage_nodes: %q", got)
	}
	if len(f.nodeLabels) != 2 {
		t.Fatalf("both storage nodes must be labelled, got %v", f.nodeLabels)
	}
}

// TestUpdate_RepairsMissingRenderedSecretMount verifies FIX 3(b): a Swarm secret
// that a rendered platform stack mounts but that was deleted by hand is
// re-created during cluster update (the rendered hash is unchanged, so the
// reconcile loop alone would never redeploy the stack).
func TestUpdate_RepairsMissingRenderedSecretMount(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	f := deps.Docker.(*fakeDocker)
	if err := deps.Docker.SecretRemove(ctx, "observability_admin_password"); err != nil {
		t.Fatalf("remove observability_admin_password: %v", err)
	}
	if _, ok := f.secrets["observability_admin_password"]; ok {
		t.Fatal("fixture: observability_admin_password still present after remove")
	}

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, ok := f.secrets["observability_admin_password"]; !ok {
		t.Fatal("the rendered observability_admin_password mount was not repaired by update")
	}
}

// TestRepairMissingSecret_UserSecretRebuiltFromDB verifies the rebuild-from-DB
// path of the self-heal pass: a user secret (DB secrets index) whose
// content-addressed swarm secret is missing is re-created from the decrypted
// ciphertext.
func TestRepairMissingSecret_UserSecretRebuiltFromDB(t *testing.T) {
	deps, _ := seedUpdateState(t)
	ctx := context.Background()
	mgr := &CredentialsManager{Store: deps.Store, Cipher: deps.Cipher, Docker: deps.Docker, Deployer: deps.Deployer}

	plaintext := []byte("sup3r-s3cret")
	ct, err := deps.Cipher.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	hash := store.SecretHash(string(plaintext))
	if _, err := deps.Store.CreateSecret(ctx, "service", "", "my_app_secret", ct, hash); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	swarmName := store.SwarmSecretName("my_app_secret", hash)
	if _, ok := deps.Docker.(*fakeDocker).secrets[swarmName]; ok {
		t.Fatal("fixture: swarm secret should not exist yet")
	}

	repaired, err := repairMissingSecret(ctx, deps, mgr, swarmName)
	if err != nil {
		t.Fatalf("repairMissingSecret: %v", err)
	}
	if !repaired {
		t.Fatal("repairMissingSecret should report repaired=true")
	}
	spec, ok := deps.Docker.(*fakeDocker).secrets[swarmName]
	if !ok {
		t.Fatal("swarm secret was not re-created")
	}
	if string(spec.Data) != string(plaintext) {
		t.Errorf("recreated secret data = %q, want %q", spec.Data, plaintext)
	}
}

// TestUpdate_ReportsTheApplyAReconcileMade is the fix for "the no changes to
// deploy" report an operator got straight after an upgrade.
//
// The daemon's leader-only reconcile loop runs this same pipeline with its
// output discarded, so it can refresh the version-stamped templates and
// re-deploy the platform BEFORE the operator runs `cluster update`. That run
// then has nothing of its own to do and used to print a bare "nothing to
// redeploy" — which reads as "the upgrade did nothing" while the live Swarm had
// already moved. The summary must name the apply that happened, and who made it.
func TestUpdate_ReportsTheApplyAReconcileMade(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	// Baseline: the cluster as it stands on the old version.
	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.2.213"}); err != nil {
		t.Fatalf("baseline Update: %v", err)
	}

	// Create real drift for the loop to apply: a stored rendered hash that no
	// longer matches the fresh render, which is what a version-stamped template
	// refresh produces in production.
	if err := deps.Store.SetRendered(ctx, "backup-stack", "services: {}\n"); err != nil {
		t.Fatalf("seed drift: %v", err)
	}

	// The loop applies the upgrade while the operator is not looking. Its
	// output is discarded, exactly like the daemon's.
	quiet := deps
	quiet.Stdout = io.Discard
	loopRes, err := Update(ctx, quiet, UpdateInput{ConfigDir: cfgDir, Version: "v0.2.214-rc.1", Source: "reconcile"})
	if err != nil {
		t.Fatalf("reconcile Update: %v", err)
	}
	if len(loopRes.StacksDeployed) == 0 && len(loopRes.ConfigsChanged) == 0 {
		t.Fatalf("the seeded drift must produce an apply; got neither stacks nor configs, so this test proves nothing")
	}
	if loopRes.PriorApply != nil {
		t.Fatalf("a run that applied changes must not also report a prior apply")
	}

	// The operator now runs the update and sees nothing of its own to do.
	var out bytes.Buffer
	opDeps := deps
	opDeps.Stdout = &out
	res, err := Update(ctx, opDeps, UpdateInput{ConfigDir: cfgDir, Version: "v0.2.214-rc.1", Source: "update"})
	if err != nil {
		t.Fatalf("operator Update: %v", err)
	}
	if len(res.StacksDeployed) != 0 || len(res.ConfigsChanged) != 0 {
		t.Fatalf("expected the operator run to have nothing to do, got stacks=%v configs=%v",
			res.StacksDeployed, res.ConfigsChanged)
	}
	if res.PriorApply == nil {
		t.Fatalf("an empty run must surface the apply that already happened; the summary cannot contradict the Swarm")
	}
	if res.PriorApply.Source != "reconcile" {
		t.Fatalf("prior apply source = %q, want reconcile", res.PriorApply.Source)
	}
	if res.PriorApply.Version != "v0.2.214-rc.1" {
		t.Fatalf("prior apply version = %q, want v0.2.214-rc.1", res.PriorApply.Version)
	}
	if strings.Contains(out.String(), "no stacks re-deployed and no configs replaced") {
		t.Fatalf("the summary still claims nothing happened while an apply is on record:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "last platform apply:") {
		t.Fatalf("the summary did not name the prior apply:\n%s", out.String())
	}
}

// TestApplyRecord_SurvivesAndStaysEmptyWhenNothingMoved pins the two edges: the
// record round-trips through the store, and a run on a cluster that has never
// applied anything reports no prior apply rather than inventing one.
func TestApplyRecord_SurvivesAndStaysEmptyWhenNothingMoved(t *testing.T) {
	deps, _ := seedUpdateState(t)
	ctx := context.Background()

	if got := LoadApplyRecord(ctx, deps.Store); got != nil {
		t.Fatalf("fresh cluster should have no apply record, got %+v", got)
	}

	want := ApplyRecord{At: time.Now().UTC().Add(-time.Hour), Version: "v0.2.214-rc.1", Source: "reconcile",
		Stacks: []string{"observability"}, Configs: []string{"pmcluster_otel_config"}}
	if err := SaveApplyRecord(ctx, deps.Store, want); err != nil {
		t.Fatalf("SaveApplyRecord: %v", err)
	}
	got := LoadApplyRecord(ctx, deps.Store)
	if got == nil {
		t.Fatal("record did not round-trip")
	}
	if got.Source != want.Source || got.Version != want.Version || !slices.Equal(got.Stacks, want.Stacks) || !slices.Equal(got.Configs, want.Configs) {
		t.Fatalf("round-trip mismatch:\n got %+v\nwant %+v", *got, want)
	}
	if line := got.Line(); !strings.Contains(line, "observability") || !strings.Contains(line, "pmcluster_otel_config") {
		t.Fatalf("the operator-facing line dropped the detail: %q", line)
	}

	// An empty record must not be persisted — "nothing happened" is the absence
	// of a record, not a record saying nothing happened.
	if err := SaveApplyRecord(ctx, deps.Store, ApplyRecord{Source: "update", Version: "x"}); err != nil {
		t.Fatalf("SaveApplyRecord(empty): %v", err)
	}
	if got := LoadApplyRecord(ctx, deps.Store); got == nil || got.Source != "reconcile" {
		t.Fatalf("an empty apply overwrote a real one: %+v", got)
	}
}

// A worker in storage_nodes is not a preference, it is a broken node: it cannot
// read settings or credentials, and its backup agent ships nowhere. Roles change
// out of band (`docker node demote`), so the reconciliation has to catch it.
func TestUpdate_DropsWorkerFromStorageNodes(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), "node-1,node-2"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	f := deps.Docker.(*fakeDocker)
	f.nodes = []runtime.Node{
		{Hostname: "node-1", ID: "n1", Role: "manager", Status: "ready", Availability: "active", IsLeader: true,
			Labels: map[string]string{runtime.LeaderNodeLabel: "true"}},
		{Hostname: "node-2", ID: "n2", Role: "worker", Status: "ready", Availability: "active",
			Labels: map[string]string{runtime.StorageNodeLabel: "true"}},
	}
	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got := deps.Store.SettingDefault(ctx, SettingStorageNodes(), "")
	if strings.Contains(got, "node-2") {
		t.Fatalf("a worker survived in storage_nodes: %q", got)
	}
	if !strings.Contains(got, "node-1") {
		t.Fatalf("the manager was dropped too: %q", got)
	}
	cleared := false
	for _, l := range f.nodeLabels {
		if l == runtime.StorageNodeLabel+"=" {
			cleared = true
		}
	}
	if !cleared {
		t.Errorf("the worker's storage label was not cleared: %v", f.nodeLabels)
	}
	if !strings.Contains(out.String(), "WORKER") {
		t.Errorf("the removal must be reported:\n%s", out.String())
	}
}

// A secret whose swarm mirror went missing must be rebuilt by cluster update.
// The store's ListSecrets omits the ciphertext by design, and reading the
// payload off that projection produced an empty slice: every repair attempt
// decrypted nothing, warned "ciphertext not recoverable", and created nothing.
func TestUpdate_RebuildsAMissingSecretMirror(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()
	f := deps.Docker.(*fakeDocker)

	const name, value = "app_session_secret", "s3cr3t-value"
	payload, err := deps.Cipher.Encrypt([]byte(value))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := deps.Store.CreateSecret(ctx, "service", "adam-world", name, payload, store.SecretHash(value)); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	target := store.SwarmSecretName(name, store.SecretHash(value))
	if _, ok := f.secrets[target]; ok {
		t.Fatalf("fixture already has the mirror %s", target)
	}

	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	spec, ok := f.secrets[target]
	if !ok {
		t.Fatalf("the missing swarm mirror was not rebuilt; update said:\n%s", out.String())
	}
	if got := string(spec.Data); got != value {
		t.Errorf("mirror rebuilt with the wrong value: %q", got)
	}
	if strings.Contains(out.String(), "not recoverable") {
		t.Errorf("a healthy row must not be reported unrecoverable:\n%s", out.String())
	}
}

// A run that changes nothing but degrades something still has to be recorded:
// the reconcile loop is unattended, and "nothing changed" used to mean "nothing
// worth writing down" — which is how four broken secret mirrors stayed invisible
// for five days.
func TestUpdate_RecordsWarningsEvenWhenNothingChanged(t *testing.T) {
	deps, cfgDir := seedUpdateState(t)
	ctx := context.Background()

	// A row whose ciphertext cannot be decrypted: the sweep will warn about it.
	if _, err := deps.Store.CreateSecret(ctx, "service", "adam-world", "broken_secret", []byte("not-ciphertext"), store.SecretHash("x")); err != nil {
		t.Fatalf("create secret: %v", err)
	}

	var out bytes.Buffer
	deps.Stdout = &out

	if _, err := Update(ctx, deps, UpdateInput{ConfigDir: cfgDir, Version: "v0.3.0"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	rec := LoadApplyRecord(ctx, deps.Store)
	if rec == nil {
		t.Fatal("no apply record written for a run that only warned")
	}
	if len(rec.Warnings) == 0 {
		t.Fatalf("warnings were emitted but not recorded; stdout was:\n%s", out.String())
	}
	joined := strings.Join(rec.Warnings, "\n")
	if !strings.Contains(joined, "broken_secret") {
		t.Errorf("the recorded warning should name the row: %#v", rec.Warnings)
	}
}
