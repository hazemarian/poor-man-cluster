package reconcile

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/services"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// scaleCall records one ScaleService invocation.
type scaleCall struct {
	service  string
	replicas uint64
}

// fakeScaleDocker embeds the runtime.Client interface (nil) and only
// implements ScaleService — the one Docker call the quarantine pass makes.
type fakeScaleDocker struct {
	runtime.Client
	calls []scaleCall
	err   error
}

func (f *fakeScaleDocker) ScaleService(_ context.Context, serviceID string, replicas uint64) error {
	f.calls = append(f.calls, scaleCall{serviceID, replicas})
	return f.err
}

func seedStack(t *testing.T, st *store.Store, name string, rev int64) {
	t.Helper()
	r := &store.StackRevision{StackName: name, Revision: rev, SourceYAML: "app: " + name, RenderedYAML: "services: {}"}
	if err := st.RecordDeploy(context.Background(), r, ""); err != nil {
		t.Fatalf("RecordDeploy(%s@%d): %v", name, rev, err)
	}
}

func taskRuns(name string, n int, startedAt int64) []services.TaskRun {
	out := make([]services.TaskRun, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, services.TaskRun{TaskID: name + "-task", State: "failed", StartedAt: startedAt})
	}
	return out
}

func stackRow(t *testing.T, st *store.Store, name string) *store.Stack {
	t.Helper()
	row, err := st.Stack(context.Background(), name)
	if err != nil {
		t.Fatalf("Stack(%s): %v", name, err)
	}
	return row
}

func loadQ(t *testing.T, r *Reconciler) map[string]QuarantineRecord {
	t.Helper()
	q := r.loadQuarantine(context.Background())
	return q
}

// TestServiceStatus_RolledBackIsError: a service whose last rollout Swarm
// rolled back reads error (the previous working spec runs, but the deployed
// intent failed).
func TestServiceStatus_RolledBackIsError(t *testing.T) {
	s := services.ServiceSummary{Desired: 1, Replicas: 1, UpdateState: "rollback_completed"}
	if got := ServiceStatus(s); got != StatusError {
		t.Errorf("ServiceStatus(rollback_completed) = %q, want %q", got, StatusError)
	}
}

// TestQuarantine_ScalesCrashLoopAndMarksError: a service recreated >= threshold
// times in the window while under-replicated is scaled to 0, recorded, and its
// status flips to error in the health snapshot.
func TestQuarantine_ScalesCrashLoopAndMarksError(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedStack(t, st, "demo", 100)

	now := time.Now().Unix()
	fs := &fakeServices{
		svcs: []services.ServiceSummary{{Name: "demo_web", Stack: "demo", Desired: 1, Replicas: 0}},
		tasks: map[string][]services.TaskRun{
			"demo_web": taskRuns("demo_web", ChurnTaskThreshold+2, now-60),
		},
	}
	fd := &fakeScaleDocker{}
	r := &Reconciler{Store: st, Services: fs, Docker: fd, Log: zerolog.Nop()}
	r.guardCrashLoops(ctx, []*store.Stack{stackRow(t, st, "demo")}, zerolog.Nop())

	if len(fd.calls) != 1 || fd.calls[0].service != "demo_web" || fd.calls[0].replicas != 0 {
		t.Fatalf("ScaleService calls = %+v, want one scale of demo_web to 0", fd.calls)
	}
	q := loadQ(t, r)
	rec, ok := q["demo_web"]
	if !ok {
		t.Fatalf("quarantine record missing: %v", q)
	}
	if rec.Replicas != 1 || rec.Revision != 100 || rec.Stack != "demo" {
		t.Errorf("record = %+v, want replicas 1 / revision 100 / stack demo", rec)
	}

	// Snapshot: the quarantined service (now Desired 0, Replicas 0) must still
	// read error so the stack badge is red.
	fs.svcs = []services.ServiceSummary{{Name: "demo_web", Stack: "demo", Desired: 0, Replicas: 0}}
	if err := r.snapshotHealth(ctx, zerolog.Nop()); err != nil {
		t.Fatalf("snapshotHealth: %v", err)
	}
	statuses, err := st.ListStackStatuses(ctx)
	if err != nil {
		t.Fatalf("ListStackStatuses: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusError || statuses[0].Services["demo_web"] != StatusError {
		t.Errorf("stack status = %+v, want error with demo_web error", statuses)
	}
}

// TestQuarantine_BelowThresholdAndPlatformIgnored: a few task runs do not
// quarantine, and platform services are never scaled down by this pass.
func TestQuarantine_BelowThresholdAndPlatformIgnored(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedStack(t, st, "demo", 100)
	now := time.Now().Unix()
	fs := &fakeServices{
		svcs: []services.ServiceSummary{
			{Name: "demo_web", Stack: "demo", Desired: 1, Replicas: 0},
			{Name: "demo_edge", Stack: "demo", Desired: 1, Replicas: 0, Platform: true},
		},
		tasks: map[string][]services.TaskRun{
			"demo_web":  taskRuns("demo_web", 3, now-30),
			"demo_edge": taskRuns("demo_edge", 99, now-30),
		},
	}
	fd := &fakeScaleDocker{}
	r := &Reconciler{Store: st, Services: fs, Docker: fd, Log: zerolog.Nop()}
	r.guardCrashLoops(ctx, []*store.Stack{stackRow(t, st, "demo")}, zerolog.Nop())
	if len(fd.calls) != 0 {
		t.Errorf("ScaleService calls = %+v, want none", fd.calls)
	}
	if q := loadQ(t, r); len(q) != 0 {
		t.Errorf("quarantine records = %v, want empty", q)
	}
}

// TestQuarantine_ResumeOnNewRevision: a new stack revision scales the service
// back to the recorded replica count and clears the record.
func TestQuarantine_ResumeOnNewRevision(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedStack(t, st, "demo", 100)
	seedStack(t, st, "demo", 200) // operator deployed a fix

	r := &Reconciler{Store: st, Services: &fakeServices{}, Docker: &fakeScaleDocker{}, Log: zerolog.Nop()}
	q := map[string]QuarantineRecord{
		"demo_web": {Stack: "demo", Service: "web", FullName: "demo_web", Replicas: 2, Revision: 100},
	}
	if err := r.saveQuarantine(ctx, q); err != nil {
		t.Fatalf("saveQuarantine: %v", err)
	}

	fs := &fakeServices{svcs: []services.ServiceSummary{{Name: "demo_web", Stack: "demo", Desired: 0, Replicas: 0}}}
	fd := &fakeScaleDocker{}
	r.Services, r.Docker = fs, fd
	r.guardCrashLoops(ctx, []*store.Stack{stackRow(t, st, "demo")}, zerolog.Nop())

	if len(fd.calls) != 1 || fd.calls[0].service != "demo_web" || fd.calls[0].replicas != 2 {
		t.Fatalf("ScaleService calls = %+v, want one scale of demo_web back to 2", fd.calls)
	}
	if q := loadQ(t, r); len(q) != 0 {
		t.Errorf("quarantine records after resume = %v, want empty", q)
	}
}

// TestQuarantine_ClearsWhenAlreadyRestored: if the service is already back at
// desired replicas, the stale record is dropped without a Docker call.
func TestQuarantine_ClearsWhenAlreadyRestored(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedStack(t, st, "demo", 100)
	r := &Reconciler{Store: st, Services: &fakeServices{}, Docker: &fakeScaleDocker{}, Log: zerolog.Nop()}
	if err := r.saveQuarantine(ctx, map[string]QuarantineRecord{
		"demo_web": {Stack: "demo", Service: "web", FullName: "demo_web", Replicas: 1, Revision: 100},
	}); err != nil {
		t.Fatalf("saveQuarantine: %v", err)
	}
	fs := &fakeServices{svcs: []services.ServiceSummary{{Name: "demo_web", Stack: "demo", Desired: 1, Replicas: 1}}}
	fd := &fakeScaleDocker{}
	r.Services, r.Docker = fs, fd
	r.guardCrashLoops(ctx, []*store.Stack{stackRow(t, st, "demo")}, zerolog.Nop())
	if len(fd.calls) != 0 {
		t.Errorf("ScaleService calls = %+v, want none", fd.calls)
	}
	if q := loadQ(t, r); len(q) != 0 {
		t.Errorf("records = %v, want empty", q)
	}
}
