package cluster

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/credentials"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// newUpDeps returns a fully-wired UpDeps for unit tests.
// It uses a real store + cipher (temp files) and the fake docker + recording deployer.
func newUpDeps(t *testing.T) (UpDeps, *fakeDocker, *recordingDeployer) {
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

	s, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	c, err := credentials.Open(filepath.Join(dir, ".encryption_key"))
	if err != nil {
		t.Fatalf("credentials.Open: %v", err)
	}

	f := newFakeDocker()
	f.info = goodSwarmInfo()

	for _, name := range bundledServices {
		f.services[name] = runtime.Service{Name: name, Replicas: 1, Desired: 1}
	}
	deployer := &recordingDeployer{}

	return UpDeps{
		Store:    s,
		Cipher:   c,
		Docker:   f,
		Deployer: deployer,
		Stdout:   io.Discard,
	}, f, deployer
}

// writeTempFile creates a small file with the given content and returns the path.
func writeTempFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", name, err)
	}
	return path
}

func TestUp_DeploysInCorrectOrder(t *testing.T) {
	dir := t.TempDir()
	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	deps, _, deployer := newUpDeps(t)
	in := UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
	}

	res, err := Up(context.Background(), deps, in)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}

	wantOrder := []string{"infra", "edge", "observability", "backup"}
	if len(deployer.deployedStacks) != len(wantOrder) {
		t.Fatalf("deployed %d stacks, want %d: %v",
			len(deployer.deployedStacks), len(wantOrder), deployer.deployedStacks)
	}
	for i, want := range wantOrder {
		if deployer.deployedStacks[i].Name != want {
			t.Errorf("stack[%d] = %q, want %q", i, deployer.deployedStacks[i].Name, want)
		}
		if deployer.deployedStacks[i].YAMLLen == 0 {
			t.Errorf("stack[%d] %q: YAML length is 0", i, want)
		}
	}
	_ = res
}

func TestUp_IncludesCertKeyAndCredentialSecrets(t *testing.T) {
	dir := t.TempDir()
	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	deps, _, _ := newUpDeps(t)
	in := UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
	}

	res, err := Up(context.Background(), deps, in)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}

	// cert/key are content-addressed now (cert_<sha8>, key_<sha8>) — assert
	// the base names appear with a hash suffix rather than a fixed name.
	hasCert, hasKey := false, false
	for _, s := range res.NewSecrets {
		if strings.HasPrefix(s, "cert_") {
			hasCert = true
		}
		if strings.HasPrefix(s, "key_") {
			hasKey = true
		}
	}
	if !hasCert {
		t.Errorf("NewSecrets missing cert_<hash>; got %v", res.NewSecrets)
	}
	if !hasKey {
		t.Errorf("NewSecrets missing key_<hash>; got %v", res.NewSecrets)
	}
	wantSecrets := map[string]bool{
		"admin_credentials":            false,
		"observability_admin_password": false,
	}
	for _, s := range res.NewSecrets {
		if _, ok := wantSecrets[s]; ok {
			wantSecrets[s] = true
		}
	}
	for name, seen := range wantSecrets {
		if !seen {
			t.Errorf("NewSecrets missing %q; got %v", name, res.NewSecrets)
		}
	}
}

func TestUp_ValidationError_MissingDomain(t *testing.T) {
	deps, f, deployer := newUpDeps(t)
	in := UpInput{
		Domain:                  "",
		CertPath:                "/some/cert",
		KeyPath:                 "/some/key",
		ObservabilityAdminEmail: "ops@example.com",
	}

	_, err := Up(context.Background(), deps, in)
	if err == nil {
		t.Fatal("Up: expected error for missing domain, got nil")
	}

	if len(f.networks) > 0 || len(f.secrets) > 0 || len(deployer.deployedStacks) > 0 {
		t.Error("Up touched docker resources despite validation failure")
	}
}

func TestUp_ValidationError_MissingCert(t *testing.T) {
	deps, _, _ := newUpDeps(t)
	_, err := Up(context.Background(), deps, UpInput{
		Domain:                  "x.com",
		CertPath:                "",
		KeyPath:                 "/key",
		ObservabilityAdminEmail: "ops@x.com",
	})
	if err == nil {
		t.Fatal("expected error for missing CertPath")
	}
}

func TestUp_ValidationError_MissingKey(t *testing.T) {
	deps, _, _ := newUpDeps(t)
	_, err := Up(context.Background(), deps, UpInput{
		Domain:                  "x.com",
		CertPath:                "/cert",
		KeyPath:                 "",
		ObservabilityAdminEmail: "ops@x.com",
	})
	if err == nil {
		t.Fatal("expected error for missing KeyPath")
	}
}

func TestUp_ValidationError_MissingOpenObserveEmail(t *testing.T) {
	deps, _, _ := newUpDeps(t)
	_, err := Up(context.Background(), deps, UpInput{
		Domain:                  "x.com",
		CertPath:                "/cert",
		KeyPath:                 "/key",
		ObservabilityAdminEmail: "",
	})
	if err == nil {
		t.Fatal("expected error for missing ObservabilityAdminEmail")
	}
}

func TestUp_PreflightFailure_TouchesNothing(t *testing.T) {
	dir := t.TempDir()
	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	deps, f, deployer := newUpDeps(t)

	f.pingErr = errSentinel

	_, err := Up(context.Background(), deps, UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
	})
	if err == nil {
		t.Fatal("Up: expected preflight error, got nil")
	}

	if len(f.networks) > 0 {
		t.Errorf("networks created despite preflight failure: %v", f.networks)
	}
	if len(f.secrets) > 0 {
		t.Errorf("secrets created despite preflight failure: %v", f.secrets)
	}
	if len(deployer.deployedStacks) > 0 {
		t.Errorf("stacks deployed despite preflight failure: %v", deployer.deployedStacks)
	}
}

// TestUp_DefaultStorageNodeIsLeader asserts cluster up records the leader's
// hostname as the default storage_nodes value when none is configured — the
// main node is the storage node by default.
func TestUp_DefaultStorageNodeIsLeader(t *testing.T) {
	dir := t.TempDir()
	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	deps, f, _ := newUpDeps(t)
	f.nodes = []runtime.Node{
		{Hostname: "node-1", Role: "manager", IsLeader: true, Status: "ready", Availability: "active"},
		{Hostname: "node-2", Role: "worker", Status: "ready", Availability: "active"},
	}

	if _, err := Up(context.Background(), deps, UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
	}); err != nil {
		t.Fatalf("Up: %v", err)
	}

	got := deps.Store.SettingDefault(context.Background(), SettingStorageNodes(), "")
	if got != "node-1" {
		t.Errorf("default storage_nodes = %q, want the leader hostname node-1", got)
	}
	// `cluster up` no longer stamps pmcluster.leader: the collector is placed by the
	// leader's NAME at render time, so the label had no reader left. The storage label
	// is still written because placement of storage is a label by design.
	if len(f.nodeLabels) != 1 ||
		f.nodeLabels[0] != runtime.StorageNodeLabel+"=true" {
		t.Errorf("expected only the default storage node labelled %s=true, got %v",
			runtime.StorageNodeLabel, f.nodeLabels)
	}

}

// TestUp_BackupRendersGlobalWhenStorageNodeDefaulted asserts the storage node
// is defaulted BEFORE platform stacks are rendered, so backup_volume-backup is
// deployed global from the first bring-up. Regression for the swarm-e2e
// failure "service mode change is not allowed": defaulting storage_nodes in
// persistInstallState (after deploy) made the first cluster update switch the
// backup agent replicated→global — a mode change Docker rejects in place.
// The backup stack no longer ships the per-volume archiver, so it has no global
// mode and no storage-node constraint to assert at up time. What still matters is
// that the store renders and that nothing in the stack pretends to read stack
// data on every node.
// The backup stack no longer ships the per-volume archiver, so it has no global
// mode and no storage-node constraint to assert at up time. What still matters:
// the store renders, and nothing in this stack claims to read stack data.
func TestUp_BackupStackRendersWithoutFleetWideAgent(t *testing.T) {
	deps, _, deployer := newUpDeps(t)
	if _, err := Up(context.Background(), deps, UpInput{Domain: "example.com", ACMEEmail: "a@example.com", ObservabilityAdminEmail: "admin@example.com", VolumeRoot: "/var/stack/data"}); err != nil {
		t.Fatalf("Up: %v", err)
	}
	// The deployed bytes are what matter, not the persisted hash.
	var body string
	for _, rec := range deployer.deployedStacks {
		if rec.Name == "backup-stack" || strings.HasSuffix(rec.Name, "backup") {
			body = rec.YAML
		}
	}
	if body == "" {
		t.Fatal("backup stack was not deployed")
	}
	if strings.Contains(body, "  volume-backup:") {
		t.Fatalf("the per-volume archiver came back:\n%s", body)
	}
	if strings.Contains(body, "node.labels.pmcluster.storage == true") {
		t.Fatalf("a service in the backup stack still pins to storage nodes:\n%s", body)
	}
}

func TestUp_StorageNodesPreserved(t *testing.T) {
	dir := t.TempDir()
	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	deps, f, _ := newUpDeps(t)
	f.nodes = []runtime.Node{
		{Hostname: "node-1", Role: "manager", IsLeader: true, Status: "ready", Availability: "active"},
		{Hostname: "node-2", Role: "worker", Status: "ready", Availability: "active"},
	}
	if err := deps.Store.SetSetting(context.Background(), SettingStorageNodes(), "node-a,node-b"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}

	if _, err := Up(context.Background(), deps, UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
	}); err != nil {
		t.Fatalf("Up: %v", err)
	}

	got := deps.Store.SettingDefault(context.Background(), SettingStorageNodes(), "")
	if got != "node-a,node-b" {
		t.Errorf("storage_nodes clobbered by cluster up: %q, want node-a,node-b", got)
	}
}

// TestUp_PersistsSwarmID verifies cluster up records the live Swarm cluster ID.
// Without this the first `cluster update` reads an empty stored ID, misreads the
// mismatch as a "wiped + re-initialised Swarm", and force-redeploys every
// platform stack on what should be a content-aware no-op.
func TestUp_PersistsSwarmID(t *testing.T) {
	dir := t.TempDir()
	certPath := writeTempFile(t, dir, "cert.pem", []byte("CERT"))
	keyPath := writeTempFile(t, dir, "key.pem", []byte("KEY"))

	deps, f, _ := newUpDeps(t)
	f.swarmID = "swarm-abcd1234"

	if _, err := Up(context.Background(), deps, UpInput{
		Domain:                  "test.example.com",
		CertPath:                certPath,
		KeyPath:                 keyPath,
		ObservabilityAdminEmail: "ops@example.com",
	}); err != nil {
		t.Fatalf("Up: %v", err)
	}

	if got := deps.Store.SettingDefault(context.Background(), settingSwarmID, ""); got != "swarm-abcd1234" {
		t.Errorf("swarm_id = %q, want swarm-abcd1234 persisted at cluster up", got)
	}
}
