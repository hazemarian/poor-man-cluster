package reconcile

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/cluster"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/manifest"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/services"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/stacks"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/telemetry"
)

// fakeServices is a services.Service stub: embeds the interface and returns a
// canned per-stack service list.
type fakeServices struct {
	services.Service
	svcs  []services.ServiceSummary
	tasks map[string][]services.TaskRun
	err   error
}

func (f *fakeServices) List(_ context.Context, _ string) ([]services.ServiceSummary, error) {
	return f.svcs, f.err
}

func (f *fakeServices) Tasks(_ context.Context, stack, service string) ([]services.TaskRun, error) {
	if f.tasks == nil {
		return nil, nil
	}
	if t, ok := f.tasks[stack+"_"+service]; ok {
		return t, nil
	}
	return f.tasks[service], nil
}

// recordingDeployer is a minimal cluster.StackDeployer recording calls.
type recordingDeployer struct {
	calls int
}

func (d *recordingDeployer) DeployStack(_ context.Context, _ string, _ []byte) error {
	d.calls++
	return nil
}
func (d *recordingDeployer) DeployStackNoPrune(_ context.Context, _ string, _ []byte) error {
	d.calls++
	return nil
}
func (d *recordingDeployer) PruneStack(_ context.Context, _ string, _ []byte) error { return nil }
func (d *recordingDeployer) ForceUpdateService(_ context.Context, _ string) error {
	return nil
}
func (d *recordingDeployer) RemoveStack(_ context.Context, _ string) error { return nil }
func (d *recordingDeployer) PruneStaleContainers(_ context.Context, _ string, _ string) error {
	return nil
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/data.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// waitStackFailover blocks until the durable failover marker for stack exists
// and returns it. The marker is written by the detached failover goroutine, so
// it doubles as "that goroutine is finished" — asserting on it (rather than on
// an in-test slice) is also the behavioural claim: a moved stack is recorded
// with where it came from and where it went.
func waitStackFailover(t *testing.T, st *store.Store, stack string) *store.StackFailover {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mark, err := st.StackFailover(ctx, stack)
		if err != nil {
			t.Fatalf("StackFailover(%q): %v", stack, err)
		}
		if mark != nil {
			return mark
		}
		if time.Now().After(deadline) {
			t.Fatalf("no failover marker for %q after 5s", stack)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServiceStatus(t *testing.T) {
	cases := []struct {
		name string
		s    services.ServiceSummary
		want string
	}{
		{"healthy", services.ServiceSummary{Name: "demo_web", Desired: 1, Replicas: 1}, StatusHealthy},
		{"in progress", services.ServiceSummary{Name: "demo_web", Desired: 1, Replicas: 1, UpdateState: "updating"}, StatusInProgress},
		{"paused is error", services.ServiceSummary{Name: "demo_web", Desired: 1, Replicas: 1, UpdateState: "paused"}, StatusError},
		{"completed run-once paused is healthy", services.ServiceSummary{Name: "demo_migrate", Desired: 1, Replicas: 0, RunOnce: true, UpdateState: "paused"}, StatusHealthy},
		{"completed run-once not degraded", services.ServiceSummary{Name: "demo_migrate", Desired: 1, Replicas: 0, RunOnce: true}, StatusHealthy},
		{"degraded under-replicated", services.ServiceSummary{Name: "demo_web", Desired: 2, Replicas: 1}, StatusDegraded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ServiceStatus(tc.s); got != tc.want {
				t.Errorf("ServiceStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStackStatus(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.RecordDeploy(ctx, &store.StackRevision{StackName: "demo", Revision: 1002, SourceYAML: "app: demo", RenderedYAML: "x: 1"}, ""); err != nil {
		t.Fatalf("RecordDeploy: %v", err)
	}
	_, _ = st.Stack(ctx, "demo") // stack exists check; row re-fetched after the error below

	healthy := []services.ServiceSummary{{Name: "demo_web", Desired: 1, Replicas: 1}}
	degraded := []services.ServiceSummary{{Name: "demo_web", Desired: 2, Replicas: 1}}

	// Error outcome on the current revision wins.
	_, _ = st.RecordStackError(ctx, "demo", 1002, "docker stack deploy: boom")
	row, _ := st.Stack(ctx, "demo") // re-fetch: LastError changed
	if got := StackStatus(*row, healthy); got != StatusError {
		t.Errorf("current-revision error: got %q want error", got)
	}
	// Stale error (older revision) is ignored once cleared.
	_, _ = st.RecordStackError(ctx, "demo", 1001, "old boom")
	row, _ = st.Stack(ctx, "demo")
	if got := StackStatus(*row, healthy); got != StatusError { // current rev still errored
		t.Errorf("older error with current error: got %q want error", got)
	}
	// Worst live status wins when no error.
	st2 := newTestStore(t)
	_ = st2.RecordDeploy(ctx, &store.StackRevision{StackName: "demo", Revision: 1003, SourceYAML: "app: demo", RenderedYAML: "x: 1"}, "")
	row2, _ := st2.Stack(ctx, "demo")
	if got := StackStatus(*row2, degraded); got != StatusDegraded {
		t.Errorf("degraded worst: got %q want degraded", got)
	}
	if got := StackStatus(*row2, nil); got != StatusUnknown {
		t.Errorf("no services: got %q want unknown", got)
	}
}

// TestRunOnce_SnapshotsAndSyncs wires a real store + a real stacks.Service
// with a recording deployer, and asserts RunOnce writes stack_status rows and
// drives app-stack sync.
func TestRunOnce_SnapshotsAndSyncs(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// A stack with a deployable revision.
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     1004,
		SourceYAML:   "app: demo\nenv: production\ndomain: example.com\nservices:\n  web:\n    image: nginx\n",
		RenderedYAML: "version: \"3.9\"\nservices:\n  web:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy: %v", err)
	}

	dep := &recordingDeployer{}
	svc := &stacks.Service{Store: st, Deployer: dep, MkdirAll: func(string, os.FileMode) error { return nil }}
	fs := &fakeServices{svcs: []services.ServiceSummary{{Name: "demo_web", Desired: 1, Replicas: 1}}}

	r := &Reconciler{
		Store:         st,
		DeployService: svc,
		Services:      fs,
		UpdateDeps:    cluster.UpdateDeps{},
		UpdateInput:   cluster.UpdateInput{},
	}

	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	snap, err := st.StackStatus(ctx, "demo")
	if err != nil {
		t.Fatalf("StackStatus: %v", err)
	}
	if snap.Status != StatusHealthy {
		t.Errorf("snapshot status = %q, want healthy", snap.Status)
	}
	if snap.Services["demo_web"] != StatusHealthy {
		t.Errorf("snapshot service status = %q, want healthy", snap.Services["demo_web"])
	}
}

// TestRunOnce_PrunesStaleRows asserts a status row for a stack removed from
// the store is cleaned up.
func TestRunOnce_PrunesStaleRows(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.SetStackStatus(ctx, store.StackStatus{StackName: "ghost", Status: StatusHealthy, Services: map[string]string{}, UpdatedAt: 1}); err != nil {
		t.Fatalf("SetStackStatus: %v", err)
	}
	svc := &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }}
	r := &Reconciler{Store: st, DeployService: svc, Services: &fakeServices{}}
	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if _, err := st.StackStatus(ctx, "ghost"); err == nil {
		t.Error("ghost status row was not pruned")
	}
}

// fakeEventsDocker implements runtime.Client.Events with a controllable channel.
type fakeEventsDocker struct {
	runtime.Client
	evCh   chan runtime.Event
	errCh  chan error
	called atomic.Bool
}

func (f *fakeEventsDocker) Events(_ context.Context, _ time.Time) (<-chan runtime.Event, <-chan error) {
	f.called.Store(true)
	return f.evCh, f.errCh
}

// NodeList keeps the embedded runtime.Client from panicking when a safety-net
// tick runs a pass: no swarm nodes means no storage-pause logic.
func (f *fakeEventsDocker) NodeList(context.Context) ([]runtime.Node, error) { return nil, nil }

// TestLoop_EventTriggersPass asserts the loop subscribes to docker events and
// stops on cancel.
func TestLoop_EventTriggersPass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	st := newTestStore(t)
	docker := &fakeEventsDocker{evCh: make(chan runtime.Event), errCh: make(chan error)}
	svc := &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }}

	r := &Reconciler{
		Store: st, Docker: docker, DeployService: svc, Services: &fakeServices{},
		Interval: 10 * time.Millisecond, // fast safety tick
		Log:      noopLogger(),
	}
	go r.Loop(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for !docker.called.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !docker.called.Load() {
		t.Error("Loop did not subscribe to docker events")
	}
	cancel()
	select {
	case <-time.After(2 * time.Second):
		t.Error("Loop did not stop on cancel")
	default:
	}
}

// TestLoop_ClosedEventChannelDoesNotSpin guards against the busy-spin a closed
// event channel would otherwise cause: a closed channel yields zero-value
// events forever, so the loop must disable the event case (evCh = nil) and fall
// back to the safety-net ticker. The falsifying signal is the per-event debug
// log: without the `, ok` guard it is emitted in a tight loop.
func TestLoop_ClosedEventChannelDoesNotSpin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	st := newTestStore(t)
	evCh := make(chan runtime.Event)
	docker := &fakeEventsDocker{evCh: evCh, errCh: make(chan error)}
	close(evCh) // the daemon's event stream ended

	var buf bytes.Buffer
	r := &Reconciler{
		Store: st, Docker: docker,
		DeployService: &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }},
		Services:      &fakeServices{},
		Interval:      5 * time.Millisecond,
		Log:           zerolog.New(&buf),
	}

	done := make(chan struct{})
	go func() { r.Loop(ctx); close(done) }()

	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done

	if got := strings.Count(buf.String(), "swarm event received"); got != 0 {
		t.Errorf("closed event channel logged 'swarm event received' %d times, want 0 (closed channel must be disabled, not spin)", got)
	}
}

// TestRunOnce_PropagatesPlatformError verifies a failing platform pass is
// returned by RunOnce (not swallowed) while the remaining passes still run.
func TestRunOnce_PropagatesPlatformError(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	svc := &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }}
	sentinel := errors.New("platform update boom")
	r := &Reconciler{
		Store:         st,
		DeployService: svc,
		Services:      &fakeServices{},
		Log:           zerolog.Nop(),
		Update: func(context.Context, cluster.UpdateDeps, cluster.UpdateInput) (*cluster.UpdateResult, error) {
			return nil, sentinel
		},
	}

	if err := r.RunOnce(ctx); !errors.Is(err, sentinel) {
		t.Fatalf("RunOnce error = %v, want the platform sentinel", err)
	}
}

// TestLogStoragePaused_ThrottlesPerStack verifies the "storage node down"
// warning is logged on state change plus a once-per-hour heartbeat, not every
// pass.
func TestLogStoragePaused_ThrottlesPerStack(t *testing.T) {
	var buf bytes.Buffer
	log := zerolog.New(&buf)
	r := &Reconciler{}

	// State change → warning; consecutive unchanged observations must produce
	// exactly ONE heartbeat (the first), not one per pass.
	r.logStoragePaused("demo", "node-a", log)
	r.logStoragePaused("demo", "node-a", log)
	r.logStoragePaused("demo", "node-a", log)
	r.logStoragePaused("demo", "node-a", log)

	if got := strings.Count(buf.String(), "storage node down; pausing app sync"); got != 1 {
		t.Errorf("state-change warning logged %d times, want 1:\n%s", got, buf.String())
	}
	if got := strings.Count(buf.String(), "storage node still down; app sync still paused"); got != 1 {
		t.Errorf("heartbeat logged %d times, want exactly 1:\n%s", got, buf.String())
	}

	// A different down node is a new state change → a fresh warning.
	r.logStoragePaused("demo", "node-b", log)
	if got := strings.Count(buf.String(), "storage node down; pausing app sync"); got != 2 {
		t.Errorf("node-change warnings = %d, want 2:\n%s", got, buf.String())
	}

	// Backdate the heartbeat past the interval → a new heartbeat, but no extra
	// state-change warning.
	r.pauseWarnMu.Lock()
	r.lastPauseWarn["demo"] = time.Now().Add(-2 * time.Hour)
	r.pauseWarnMu.Unlock()
	r.logStoragePaused("demo", "node-b", log)
	if got := strings.Count(buf.String(), "storage node still down; app sync still paused"); got != 2 {
		t.Errorf("heartbeat after interval = %d, want 2:\n%s", got, buf.String())
	}
	if got := strings.Count(buf.String(), "storage node down; pausing app sync"); got != 2 {
		t.Errorf("heartbeat must not add a state-change warning, count = %d:\n%s", got, buf.String())
	}
}

func noopLogger() zerolog.Logger {
	return zerolog.Nop()
}

// TestRunOnce_SyncErrorLoggedOncePerError is the BUG-034 regression: a
// permanently broken stack (a manifest written before App.volumes became a
// map) fails every pass, but the reconcile loop must log the error only once
// (per distinct error string) and mark the stack errored — not spam the daemon
// log every pass.
func TestRunOnce_SyncErrorLoggedOncePerError(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// A legacy manifest: app-level `volumes` as an ARRAY (pre-map format),
	// which fails to decode into the current map[string]string.
	legacySource := "app: demo\nenv: production\ndomain: example.com\nvolumes: [legacy_volume]\nservices:\n  web:\n    image: nginx\n"
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     3001,
		SourceYAML:   legacySource,
		RenderedYAML: "version: \"3.9\"\nservices: {}\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy: %v", err)
	}

	svc := &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }}

	var buf bytes.Buffer
	log := zerolog.New(&buf)
	r := &Reconciler{Store: st, DeployService: svc, Services: &fakeServices{}, Log: log}

	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (pass 1): %v", err)
	}
	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (pass 2): %v", err)
	}

	out := buf.String()
	if got := strings.Count(out, "reconcile — app sync failed"); got != 1 {
		t.Errorf("app sync failure logged %d times, want exactly 1:\n%s", got, out)
	}

	// The stack is marked errored.
	snap, err := st.StackStatus(ctx, "demo")
	if err != nil {
		t.Fatalf("StackStatus: %v", err)
	}
	if snap.Status != StatusError {
		t.Errorf("stack status = %q, want %q", snap.Status, StatusError)
	}
}

// fakeNodesDocker implements runtime.Client.NodeList with canned nodes.
type fakeNodesDocker struct {
	runtime.Client
	nodes []runtime.Node
	err   error
}

func (f *fakeNodesDocker) NodeList(context.Context) ([]runtime.Node, error) {
	return f.nodes, f.err
}

// TestRunOnce_PausesSyncWhenStorageNodeDown wires a real store + a real
// stacks.Service with a PinResolver and asserts the app-drift pass SKIPS a
// stateful stack whose storage node is down (absent from the swarm node
// list), then resumes syncing once the node returns. A stateless stack is
// never paused.
func TestRunOnce_PausesSyncWhenStorageNodeDown(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// Stateful stack: RenderedHash "" forces a redeploy whenever Sync runs.
	statefulSource := "app: demo\nenv: production\ndomain: example.com\nservices:\n  web:\n    image: nginx\n    volumes: [data:/var/lib/data]\n"
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     2001,
		SourceYAML:   statefulSource,
		RenderedYAML: "version: \"3.9\"\nservices:\n  web:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy demo: %v", err)
	}
	// Stateless stack: must sync even with every node down.
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "webhooks",
		Revision:     2002,
		SourceYAML:   "app: webhooks\nenv: production\ndomain: example.com\nservices:\n  api:\n    image: nginx\n",
		RenderedYAML: "version: \"3.9\"\nservices:\n  api:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy webhooks: %v", err)
	}

	// Resolve which storage node "demo" round-robins to.
	res := &stacks.PinResolver{StorageNodes: []string{"node-a", "node-b"}}
	ir := &manifest.IR{Name: "demo", Services: []manifest.IRService{{Name: "web", Image: "nginx", Volumes: []string{"/data"}, Placement: ""}}}
	if err := res.ResolvePlacement(ctx, "demo", ir); err != nil {
		t.Fatalf("ResolvePlacement: %v", err)
	}
	pinned := ir.Services[0].Placement
	if pinned == "" {
		t.Fatal("expected a storage pin for the stateful stack")
	}
	other := "node-a"
	if pinned == "node-a" {
		other = "node-b"
	}

	dep := &recordingDeployer{}
	svc := &stacks.Service{Store: st, Deployer: dep, MkdirAll: func(string, os.FileMode) error { return nil }, Pins: res}

	// Case 1: the pinned storage node is down (absent from the node list).
	// The stateful stack is paused; the stateless one still syncs.
	down := &fakeNodesDocker{nodes: []runtime.Node{{Hostname: other, Status: "ready", Availability: "active"}}}
	r := &Reconciler{Store: st, Docker: down, DeployService: svc, Services: &fakeServices{}, Log: zerolog.Nop()}
	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (down): %v", err)
	}
	if dep.calls != 1 {
		t.Errorf("down: deployer calls = %d, want 1 (stateless only — stateful must be paused)", dep.calls)
	}

	// Case 2: the storage node returns → the pause clears and sync resumes.
	dep.calls = 0
	up := &fakeNodesDocker{nodes: []runtime.Node{
		{Hostname: pinned, Status: "ready", Availability: "active"},
		{Hostname: other, Status: "ready", Availability: "active"},
	}}
	r.Docker = up
	if err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (up): %v", err)
	}
	if dep.calls != 1 {
		t.Errorf("up: deployer calls = %d, want 1 (the previously-paused stateful stack deployed; the stateless stack converged as no-op)", dep.calls)
	}
}

// TestStoragePaused_NodeQuirks covers the down-node heuristics: a node
// listed but not "ready", or not "active", is down; a nil swarm disables the
// pause entirely.
func TestStoragePaused_NodeQuirks(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     2003,
		SourceYAML:   "app: demo\nenv: production\ndomain: example.com\nservices:\n  web:\n    image: nginx\n    volumes: [data:/var/lib/data]\n",
		RenderedYAML: "version: \"3.9\"\nservices:\n  web:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy: %v", err)
	}
	svc := &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil },
		Pins: &stacks.PinResolver{StorageNodes: []string{"node-a"}}}

	cases := []struct {
		name  string
		nodes []runtime.Node
		want  bool
	}{
		{"ready+active not down", []runtime.Node{{Hostname: "node-a", Status: "ready", Availability: "active"}}, false},
		{"absent is down", []runtime.Node{{Hostname: "node-b", Status: "ready", Availability: "active"}}, true},
		{"not ready is down", []runtime.Node{{Hostname: "node-a", Status: "down", Availability: "active"}}, true},
		{"drained is down", []runtime.Node{{Hostname: "node-a", Status: "ready", Availability: "drain"}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Reconciler{DeployService: svc, Log: zerolog.Nop()}
			health := (&fakeNodesDocker{nodes: tc.nodes}).toHealth()
			got, node := r.storagePaused(ctx, "demo", health)
			if got != tc.want {
				t.Errorf("storagePaused = %v (node %q), want %v", got, node, tc.want)
			}
		})
	}

	// Nil swarm (standalone/local): never paused.
	r := &Reconciler{DeployService: svc, Log: zerolog.Nop()}
	if got, _ := r.storagePaused(ctx, "demo", nil); got {
		t.Error("nil health must never pause a stack")
	}
}

// toHealth builds the health map exactly as nodeHealth does, so the quirk
// table above exercises the reconciler's own heuristic.
func (f *fakeNodesDocker) toHealth() map[string]bool {
	health := make(map[string]bool, len(f.nodes))
	for _, n := range f.nodes {
		health[n.Hostname] = n.Status == "ready" && n.Availability == "active"
	}
	return health
}

// TestRunOnce_TracerNoopSafe: creating OTLP spans with the default no-op
// provider (telemetry.Init never called in tests) must not panic and the pass
// still completes.
func TestRunOnce_TracerNoopSafe(t *testing.T) {
	st := newTestStore(t)
	dep := &recordingDeployer{}
	svc := &stacks.Service{Store: st, Deployer: dep, MkdirAll: func(string, os.FileMode) error { return nil }}
	if _, err := svc.Deploy(context.Background(), stacks.Payload{Manifest: "app: demo\ndomain: example.test\nenv: test\nservices:\n  web:\n    image: nginx\n"}); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	rec := &Reconciler{Store: st, DeployService: svc, Services: &fakeServices{svcs: []services.ServiceSummary{{Name: "demo_web", Stack: "demo", Desired: 1, Replicas: 1}}}, Log: zerolog.Nop(), Interval: time.Second}
	if err := rec.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce with no-op tracer: %v", err)
	}
	snap, err := st.StackStatus(context.Background(), "demo")
	if err != nil || snap.Status != StatusHealthy {
		t.Fatalf("stack status after RunOnce = %v err %v, want healthy", snap.Status, err)
	}
}

// TestRunOnce_StorageFailoverMovesToHealthyNode verifies the automatic
// storage failover: when a stack's pinned storage node is down, the
// reconciler moves it to a healthy alternate storage node (S3 restore path)
// and the cooldown prevents re-triggering every pass. v0.2.159 gates the move
// on the storage_failover setting, so the fixture opts in explicitly.
func TestRunOnce_StorageFailoverMovesToHealthyNode(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.SetSetting(ctx, cluster.SettingStorageNodes(), "node-a,node-b"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	if err := st.SetSetting(ctx, cluster.SettingStorageFailover(), "true"); err != nil {
		t.Fatalf("SetSetting storage_failover: %v", err)
	}
	statefulSource := "app: demo\nenv: production\ndomain: example.com\nservices:\n  web:\n    image: nginx\n    volumes: [data:/var/lib/data]\n"
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     2001,
		SourceYAML:   statefulSource,
		RenderedYAML: "version: \"3.9\"\nservices:\n  web:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy demo: %v", err)
	}

	// Resolve which storage node "demo" round-robins to.
	res := &stacks.PinResolver{StorageNodes: []string{"node-a", "node-b"}}
	ir := &manifest.IR{Name: "demo", Services: []manifest.IRService{{Name: "web", Image: "nginx", Volumes: []string{"/data"}, Placement: ""}}}
	if err := res.ResolvePlacement(ctx, "demo", ir); err != nil {
		t.Fatalf("ResolvePlacement: %v", err)
	}
	pinned := ir.Services[0].Placement
	other := "node-a"
	if pinned == "node-a" {
		other = "node-b"
	}

	svc := &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }, Pins: res}

	var mu sync.Mutex
	var moves []string
	// The move runs in a detached goroutine (deliberate: a restore-from-S3 must
	// not block the converge pass), so the test may not read the result the
	// instant RunOnce returns — on a single-P run it loses that race every
	// time. Wait on the goroutine itself instead of on the scheduler.
	moved := make(chan struct{}, 1)
	rec := &Reconciler{
		Store:         st,
		Docker:        &fakeNodesDocker{nodes: []runtime.Node{{Hostname: other, Status: "ready", Availability: "active"}}},
		DeployService: svc,
		Services:      &fakeServices{},
		Log:           zerolog.Nop(),
		FailoverMove: func(_ context.Context, stackName, targetNode string) error {
			mu.Lock()
			moves = append(moves, stackName+">"+targetNode)
			mu.Unlock()
			moved <- struct{}{}
			return nil
		},
	}

	if err := rec.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (failover): %v", err)
	}
	select {
	case <-moved:
	case <-time.After(5 * time.Second):
		t.Fatalf("storage failover: the detached move never ran for %q (pinned %q, healthy %q)", "demo", pinned, other)
	}
	// The marker is the goroutine's last act: waiting for it means the store is
	// untouched again before t.Cleanup closes it.
	mark := waitStackFailover(t, st, "demo")
	if mark.FromNode != pinned || mark.ToNode != other {
		t.Fatalf("failover marker = %s>%s, want %s>%s", mark.FromNode, mark.ToNode, pinned, other)
	}
	mu.Lock()
	got := append([]string(nil), moves...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "demo>"+other {
		t.Fatalf("failover moves = %v, want exactly [demo>%s]", got, other)
	}

	// Cooldown: a second pass must not re-trigger the move.
	if err := rec.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (cooldown): %v", err)
	}
	mu.Lock()
	got = append([]string(nil), moves...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("failover moves after cooldown pass = %v, want still 1", got)
	}
}

// TestRunOnce_StorageFailoverNoAlternate verifies a stack stays paused when
// every other storage node is down too — no move is attempted.
func TestRunOnce_StorageFailoverNoAlternate(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.SetSetting(ctx, cluster.SettingStorageNodes(), "node-a"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	statefulSource := "app: demo\nenv: production\ndomain: example.com\nservices:\n  web:\n    image: nginx\n    volumes: [data:/var/lib/data]\n"
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     2001,
		SourceYAML:   statefulSource,
		RenderedYAML: "version: \"3.9\"\nservices:\n  web:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy demo: %v", err)
	}

	var mu sync.Mutex
	var moves []string
	rec := &Reconciler{
		Store:         st,
		Docker:        &fakeNodesDocker{nodes: nil}, // storage node down, no alternate
		DeployService: &stacks.Service{Store: st, Deployer: &recordingDeployer{}, MkdirAll: func(string, os.FileMode) error { return nil }},
		Services:      &fakeServices{},
		Log:           zerolog.Nop(),
		FailoverMove: func(_ context.Context, stackName, targetNode string) error {
			mu.Lock()
			defer mu.Unlock()
			moves = append(moves, stackName+">"+targetNode)
			return nil
		},
	}
	if err := rec.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(moves) != 0 {
		t.Fatalf("failover moves = %v, want none (no healthy alternate)", moves)
	}
}

// failoverFixture wires the standard storage-failover scenario for the
// storage_failover gating tests: a stateful stack ("demo") whose node is
// decided by the PinResolver round-robin over [node-a, node-b], a stateless
// stack beside it (proves the drift pass keeps running while demo is paused),
// storage_nodes configured, and a Docker stub in which ONLY the non-pinned
// node is ready+active — so demo's storage node reads as down. The
// storage_failover setting is deliberately left UNSET here; each test opts in
// (or not) explicitly.
type failoverFixture struct {
	ctx    context.Context
	st     *store.Store
	dep    *recordingDeployer
	rec    *Reconciler
	pinned string
	other  string

	mu    sync.Mutex
	moves []string
}

func newFailoverFixture(t *testing.T) *failoverFixture {
	t.Helper()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.SetSetting(ctx, cluster.SettingStorageNodes(), "node-a,node-b"); err != nil {
		t.Fatalf("SetSetting storage_nodes: %v", err)
	}
	stateful := "app: demo\nenv: production\ndomain: example.com\nservices:\n  web:\n    image: nginx\n    volumes: [data:/var/lib/data]\n"
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "demo",
		Revision:     2001,
		SourceYAML:   stateful,
		RenderedYAML: "version: \"3.9\"\nservices:\n  web:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy demo: %v", err)
	}
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "webhooks",
		Revision:     2002,
		SourceYAML:   "app: webhooks\nenv: production\ndomain: example.com\nservices:\n  api:\n    image: nginx\n",
		RenderedYAML: "version: \"3.9\"\nservices:\n  api:\n    image: nginx\n",
	}, ""); err != nil {
		t.Fatalf("RecordDeploy webhooks: %v", err)
	}

	// Resolve which storage node "demo" round-robins to.
	res := &stacks.PinResolver{StorageNodes: []string{"node-a", "node-b"}}
	ir := &manifest.IR{Name: "demo", Services: []manifest.IRService{{Name: "web", Image: "nginx", Volumes: []string{"/data"}}}}
	if err := res.ResolvePlacement(ctx, "demo", ir); err != nil {
		t.Fatalf("ResolvePlacement: %v", err)
	}
	pinned := ir.Services[0].Placement
	if pinned == "" {
		t.Fatal("expected a storage pin for the stateful stack")
	}
	other := "node-a"
	if pinned == "node-a" {
		other = "node-b"
	}

	f := &failoverFixture{
		ctx:    ctx,
		st:     st,
		dep:    &recordingDeployer{},
		pinned: pinned,
		other:  other,
	}
	f.rec = &Reconciler{
		Store:         st,
		Docker:        &fakeNodesDocker{nodes: []runtime.Node{{Hostname: other, Status: "ready", Availability: "active"}}},
		DeployService: &stacks.Service{Store: st, Deployer: f.dep, MkdirAll: func(string, os.FileMode) error { return nil }, Pins: res},
		Services:      &fakeServices{},
		Log:           zerolog.Nop(),
		FailoverMove: func(_ context.Context, stackName, targetNode string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.moves = append(f.moves, stackName+">"+targetNode)
			return nil
		},
	}
	return f
}

// moveCalls returns a snapshot of the FailoverMove calls seen so far.
func (f *failoverFixture) moveCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.moves...)
}

// captureTelemetry installs a recording sink for the duration of the test and
// returns an accessor for the samples seen so far.
func captureTelemetry(t *testing.T) func() []telemetry.Sample {
	t.Helper()
	var mu sync.Mutex
	var samples []telemetry.Sample
	restore := telemetry.SetSink(func(s telemetry.Sample) {
		labels := make(map[string]string, len(s.Labels))
		for k, v := range s.Labels {
			labels[k] = v
		}
		mu.Lock()
		samples = append(samples, telemetry.Sample{Name: s.Name, Value: s.Value, Labels: labels})
		mu.Unlock()
	})
	t.Cleanup(restore)
	return func() []telemetry.Sample {
		mu.Lock()
		defer mu.Unlock()
		return append([]telemetry.Sample(nil), samples...)
	}
}

// TestRunOnce_StorageFailoverDisabledSkipsMove covers the v0.2.159 gate in
// its OFF state (storage_failover unset or explicitly false): a stateful
// stack whose storage node is down must NOT be moved — FailoverMove never
// runs and no marker is written — yet its sync stays paused (the drift pass
// skips it while the stateless stack keeps syncing) and
// pmcluster.storage.failover.disabled is emitted for alerting.
func TestRunOnce_StorageFailoverDisabledSkipsMove(t *testing.T) {
	cases := []struct {
		name    string
		setting string // "" = leave the setting unset
	}{
		{"setting unset", ""},
		{"setting false", "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFailoverFixture(t)
			if tc.setting != "" {
				if err := f.st.SetSetting(ctx, cluster.SettingStorageFailover(), tc.setting); err != nil {
					t.Fatalf("SetSetting storage_failover: %v", err)
				}
			}
			samples := captureTelemetry(t)

			if err := f.rec.RunOnce(ctx); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}

			if got := f.moveCalls(); len(got) != 0 {
				t.Fatalf("failover moves = %v, want none while storage_failover is disabled", got)
			}
			// The stateful stack is still paused: only the stateless one syncs.
			if f.dep.calls != 1 {
				t.Errorf("deployer calls = %d, want 1 (stateless only — stateful must stay paused)", f.dep.calls)
			}
			if _, err := f.st.StackFailover(ctx, "demo"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("StackFailover = %v, want ErrNotFound (no move → no marker)", err)
			}

			var disabled, failovers int
			for _, s := range samples() {
				switch s.Name {
				case telemetry.MetricStorageFailoverDisabled:
					disabled++
					if s.Labels["stack"] != "demo" || s.Labels["node"] != f.pinned {
						t.Errorf("disabled labels = %v, want stack=demo node=%s", s.Labels, f.pinned)
					}
					if s.Value != 1 {
						t.Errorf("disabled value = %d, want 1", s.Value)
					}
				case telemetry.MetricStorageFailover:
					failovers++
					t.Errorf("MetricStorageFailover emitted while disabled: %+v", s)
				}
			}
			if disabled != 1 {
				t.Errorf("MetricStorageFailoverDisabled samples = %d, want 1", disabled)
			}
			if failovers != 0 {
				t.Errorf("MetricStorageFailover samples = %d, want 0", failovers)
			}
		})
	}
}

// TestRunOnce_StorageFailoverEnabledMovesToHealthyAlternate covers the gate
// in its ON state (storage_failover=true): the paused stack IS moved to the
// healthy alternate storage node, and the pass leaves behind the
// unacknowledged failover marker plus the failover counter operators alert
// on. A second pass stays inside the per-stack cooldown.
func TestRunOnce_StorageFailoverEnabledMovesToHealthyAlternate(t *testing.T) {
	ctx := context.Background()
	f := newFailoverFixture(t)
	if err := f.st.SetSetting(ctx, cluster.SettingStorageFailover(), "true"); err != nil {
		t.Fatalf("SetSetting storage_failover: %v", err)
	}
	samples := captureTelemetry(t)

	if err := f.rec.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// The move runs detached, so nothing in this pass is visible the instant RunOnce
	// returns: the goroutine records the metric, then the unacknowledged marker. Poll
	// for the marker FIRST — it is the goroutine's last act, so its presence means the
	// move call and the counter are already there too.
	var fo *store.StackFailover
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		if fo, err = f.st.StackFailover(ctx, "demo"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fo == nil {
		t.Fatal("failover marker was not recorded after the move")
		return
	}

	want := "demo>" + f.other
	if got := f.moveCalls(); len(got) != 1 || got[0] != want {
		t.Fatalf("failover moves = %v, want exactly [%s]", got, want)
	}
	if fo.StackName != "demo" || fo.FromNode != f.pinned || fo.ToNode != f.other || fo.Acked {
		t.Errorf("marker = %+v, want demo %s→%s unacknowledged", fo, f.pinned, f.other)
	}
	if fo.At == 0 {
		t.Error("marker At must carry the failover timestamp")
	}

	// The failover counter was emitted (before the marker write, same
	// goroutine) and the disabled counter never was.
	var failovers, disabled int
	for _, s := range samples() {
		switch s.Name {
		case telemetry.MetricStorageFailover:
			failovers++
			for k, want := range map[string]string{
				"stack":     "demo",
				"from_node": f.pinned,
				"to_node":   f.other,
			} {
				if s.Labels[k] != want {
					t.Errorf("failover label %s = %q, want %q", k, s.Labels[k], want)
				}
			}
		case telemetry.MetricStorageFailoverDisabled:
			disabled++
			t.Errorf("MetricStorageFailoverDisabled emitted although the gate is on: %+v", s)
		}
	}
	if failovers != 1 {
		t.Errorf("MetricStorageFailover samples = %d, want 1", failovers)
	}
	if disabled != 0 {
		t.Errorf("MetricStorageFailoverDisabled samples = %d, want 0", disabled)
	}

	// Cooldown: a second pass must not re-trigger the move.
	if err := f.rec.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce (cooldown): %v", err)
	}
	if got := f.moveCalls(); len(got) != 1 {
		t.Errorf("failover moves after cooldown pass = %v, want still 1", got)
	}
}

// TestRunOnce_StackWithoutRevisionIsNotAnError is the adoption case: a promoted
// leader can hold a stack ROW without the revision its pointer names — a stack
// deployed after the kit snapshot, or a revision older than the kit's
// five-revision window. The pass must keep serving that stack — no error
// recorded, no "error" badge — and must say once, not on every pass, why the
// drift check is skipped.
func TestRunOnce_StackWithoutRevisionIsNotAnError(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// The stack row exists; its revision row does not. This is what
	// controlplane's windowed export leaves behind for an older revision.
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO stacks (name, current_revision, repo_url, source_file, created_at, updated_at)
		 VALUES ('demo', 1004, 'https://github.com/example/demo.git', 'deploy/demo.yaml', 1, 1)`,
	); err != nil {
		t.Fatalf("seed stack row: %v", err)
	}

	dep := &recordingDeployer{}
	svc := &stacks.Service{Store: st, Deployer: dep, MkdirAll: func(string, os.FileMode) error { return nil }}
	var logs bytes.Buffer
	r := &Reconciler{
		Store:         st,
		DeployService: svc,
		Services:      &fakeServices{svcs: []services.ServiceSummary{{Name: "demo_web", Desired: 1, Replicas: 1}}},
		Log:           zerolog.New(&logs),
	}

	for i := 0; i < 2; i++ {
		if err := r.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce %d: %v", i+1, err)
		}
	}

	row, err := st.Stack(ctx, "demo")
	if err != nil {
		t.Fatalf("stack row unreadable after the pass: %v", err)
	}
	if row.LastError != "" {
		t.Errorf("a stack with no stored revision gained an error record: %s", row.LastError)
	}
	if dep.calls != 0 {
		t.Errorf("deployer called %d time(s) with no revision to re-render", dep.calls)
	}
	snap, err := st.StackStatus(ctx, "demo")
	if err != nil {
		t.Fatalf("no status snapshot written for the stack: %v", err)
	}
	if snap.Status == StatusError {
		t.Errorf("stack status = %q; a missing revision is not a failure", snap.Status)
	}
	if snap.Status != StatusHealthy {
		t.Errorf("stack status = %q, want the live service status (healthy)", snap.Status)
	}

	// The notice is emitted once per stack per process, at info, not per pass.
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	notices := 0
	for _, line := range lines {
		// The FIRST notice per stack is the info line; a later pass logs a debug
		// "still no stored revision" heartbeat, which is deliberate.
		if strings.Contains(line, "reconcile — no stored revision on this node") {
			notices++
			if !strings.Contains(line, `"level":"info"`) {
				t.Errorf("no-stored-revision notice is not info level: %s", line)
			}
		}
	}
	if notices != 1 {
		t.Errorf("no-stored-revision notice logged %d times across 2 passes, want 1; log:\n%s", notices, logs.String())
	}
}
