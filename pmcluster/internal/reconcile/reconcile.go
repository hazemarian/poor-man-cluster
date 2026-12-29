// Package reconcile implements the control-plane converge loop (L1): the
// daemon periodically re-derives desired state from the store and reports
// actual health, applying ONLY drift (never restarts). It is the counterpart
// to the badge surface — the loop writes stack_status snapshots to the DB and
// the badge endpoint reads them, so badges never touch the Docker daemon.
//
// Three passes per run:
//
//	a) Platform reconcile — re-render the platform configs and compare each
//	   stack's stored rendered_hash against the freshly rendered compose;
//	   redeploy drifted stacks (the same content-aware decision cluster
//	   update makes). Reuses cluster.Update's idempotent machinery (EnsureConfig
//	   reuses by hash, TLS secrets reuse by version) so running it on a
//	   converged cluster is a no-op.
//
//	b) App-stack drift — for every stack in the store, re-translate the latest
//	   source manifest and Sync when the rendered hash differs. Sync already
//	   no-ops on hash match, so a converged app stack is untouched.
//
//	c) Health snapshot — query the swarm for live service state and write a
//	   stack_status row per stack (plus per-service statuses) so the badge
//	   endpoint and the console read converged state from the DB.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/cluster"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/services"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/stacks"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/telemetry"
)

// reconcileTracer is lazily created like the deploy/rollback tracers in
// internal/stacks: no-op until telemetry.Init wires the global provider.
var reconcileTracer trace.Tracer

func tracer() trace.Tracer {
	if reconcileTracer == nil {
		reconcileTracer = otel.Tracer("github.com/hazemarian/poor-man-cluster/pmcluster/internal/reconcile")
	}
	return reconcileTracer
}

// Status values shared with the badge surface (stack + service level).
const (
	StatusHealthy    = "healthy"
	StatusInProgress = "in progress"
	StatusDegraded   = "degraded"
	StatusError      = "error"
	StatusUnknown    = "unknown"
)

// completedRunOnce reports whether a one-shot job has finished: desired>0 but
// 0 running replicas. Its stale UpdateStatus (swarm leaves "paused" behind
// after a run-once task completes) must never drive error/degraded.
func completedRunOnce(s services.ServiceSummary) bool {
	return s.RunOnce && s.Desired > 0 && s.Replicas == 0
}

// ServiceStatus derives the badge status for one service, mirroring the
// derivation the badge endpoint used before it moved to DB snapshots.
func ServiceStatus(s services.ServiceSummary) string {
	switch {
	case strings.Contains(strings.ToLower(s.UpdateState), "rollback"):
		// Swarm rolled the last rollout back (failure_action: rollback). The
		// previous working spec is running, but the deployed intent failed.
		return StatusError
	case s.UpdateState == "updating":
		return StatusInProgress
	case s.UpdateState == "paused" && !completedRunOnce(s):
		return StatusError
	case completedRunOnce(s):
		return StatusHealthy
	case s.Desired > 0 && s.Replicas < s.Desired:
		return StatusDegraded
	default:
		return StatusHealthy
	}
}

// StackStatus derives the aggregate status for a stack: an error outcome on
// the CURRENT revision wins, otherwise the worst live service status wins.
// A stack with no services reads unknown.
func StackStatus(st store.Stack, services []services.ServiceSummary) string {
	for _, e := range store.ParseStackErrors(st.LastError) {
		if e.Error != "" && e.Revision == st.CurrentRevision {
			return StatusError
		}
	}
	if len(services) == 0 {
		return StatusUnknown
	}
	worst := StatusHealthy
	for _, s := range services {
		st := ServiceStatus(s)
		if rank(st) > rank(worst) {
			worst = st
		}
	}
	return worst
}

// rank orders statuses so the aggregate picks the worst.
func rank(s string) int {
	switch s {
	case StatusError:
		return 4
	case StatusDegraded:
		return 3
	case StatusInProgress:
		return 2
	case StatusUnknown:
		return 1
	default:
		return 0
	}
}

// Reconciler is the daemon-side converge loop. Create it, wire the deps, then
// call RunOnce for a manual pass or Loop for the event-driven loop.
type Reconciler struct {
	Store         *store.Store
	Docker        runtime.Client
	DeployService *stacks.Service
	Services      services.Service
	Update        func(ctx context.Context, deps cluster.UpdateDeps, in cluster.UpdateInput) (*cluster.UpdateResult, error)
	UpdateDeps    cluster.UpdateDeps
	UpdateInput   cluster.UpdateInput
	Log           zerolog.Logger
	Interval      time.Duration // safety-net tick; 0 disables the tick

	// FailoverMove, when set, replaces the automatic storage-failover move
	// (normally DeployService.MoveWithOptions). Tests stub it to observe the
	// failover decision without touching Docker.
	FailoverMove func(ctx context.Context, stackName, targetNode string) error

	mu    sync.Mutex
	runID int64

	// Storage failover state: per-stack cooldown so a persistently-down
	// storage node does not re-trigger a move on every pass.
	failoverMu   sync.Mutex
	lastFailover map[string]time.Time

	// Per-stack retry backoff. A stack that fails its sync is retried after a
	// growing delay instead of on every pass: the retry itself costs a two-minute
	// health wait, and one crash-looping service was re-deployed every ~2 minutes
	// for hours (measured: 58 attempts on one revision). Cleared on success and
	// whenever the stack row changes — an operator deploy or `stack sync` is a
	// reason to try immediately, not a reason to keep waiting.
	backoffMu sync.Mutex
	backoff   map[string]retryBackoff

	// Per-stack app-sync error state, so a permanently broken stack (e.g. a
	// manifest written before App.volumes became a map) is logged and recorded
	// ONCE per distinct error string, not every pass.
	syncErrMu    sync.Mutex
	lastSyncErrs map[string]string    // stack -> last logged/recorded error string
	lastSyncWarn map[string]time.Time // stack -> last "still failing" heartbeat WRN
	// Stacks already reported as having no stored revision (a node promoted on a
	// mirror that predates the revision). Per-process, because the condition only
	// changes when the stack is re-deployed.
	noRevSeen map[string]bool

	// Per-stack "storage node down" warning state, throttled the same way as
	// the sync error: log on state change (first time or node changed) plus a
	// once-per-hour heartbeat while the stack stays paused.
	pauseWarnMu   sync.Mutex
	lastPauseNode map[string]string    // stack -> last logged down node
	lastPauseWarn map[string]time.Time // stack -> last heartbeat WRN
}

// failoverCooldown is the minimum interval between automatic storage
// failover moves for the same stack.
const failoverCooldown = 5 * time.Minute

// RunOnce performs one converge pass. Safe to call concurrently (a second
// call while one is running returns nil immediately).
func (r *Reconciler) RunOnce(ctx context.Context) error {
	if !r.mu.TryLock() {
		r.Log.Debug().Msg("reconcile — pass skipped: another pass is in flight")
		return nil
	}
	defer r.mu.Unlock()
	id := atomic.AddInt64(&r.runID, 1)
	log := r.Log.With().Int64("run", id).Logger()

	// One root span per pass, with per-pass child spans for the three
	// sub-passes. With telemetry uninitialized this is a no-op provider.
	ctx, span := tracer().Start(ctx, "pmcluster.reconcile",
		trace.WithAttributes(attribute.Int64("run_id", id)))
	passErr := r.runPass(ctx, id, log)
	if passErr != nil {
		span.RecordError(passErr)
		span.SetStatus(codes.Error, passErr.Error())
	} else {
		span.SetStatus(codes.Ok, "converged")
	}
	span.End()

	log.Info().Msg("reconcile — pass completed")
	return passErr
}

// runPass executes the three reconcile passes; returns the first error (or nil
// when fully converged). Errors are recorded on the pass span but do not stop
// the remaining passes — a failing platform pass still gets health snapshots.
func (r *Reconciler) runPass(ctx context.Context, id int64, log zerolog.Logger) error {
	log.Info().Msg("reconcile — pass started")
	var firstErr error

	// (a) platform reconcile
	if r.Update != nil {
		_, platformSpan := tracer().Start(ctx, "pmcluster.reconcile.platform")
		log.Debug().Msg("reconcile — platform pass: re-rendering platform configs + comparing stored hashes")
		res, err := r.Update(ctx, r.UpdateDeps, r.UpdateInput)
		switch {
		case err != nil:
			log.Error().Err(err).Msg("reconcile — platform pass failed")
			platformSpan.RecordError(err)
			platformSpan.SetStatus(codes.Error, err.Error())
			if firstErr == nil {
				firstErr = err
			}
		case len(res.StacksDeployed) > 0 || len(res.ConfigsChanged) > 0:
			// A replaced rendered config with no stack redeploy is still an
			// apply — it is how the collector config ships. Both axes are
			// logged so this is the record an operator can find afterwards.
			platformSpan.SetAttributes(
				attribute.StringSlice("stacks_redeployed", res.StacksDeployed),
				attribute.StringSlice("configs_replaced", res.ConfigsChanged),
			)
			log.Info().
				Strs("stacks", res.StacksDeployed).
				Strs("configs", res.ConfigsChanged).
				Msg("reconcile — platform pass applied changes")
		default:
			log.Debug().Msg("reconcile — platform pass converged (no stack content changed)")
		}
		platformSpan.End()
	}

	// (b) app-stack drift. When a stack's storage node is down (offline or
	// drained), its sync is PAUSED: applying drift would recreate tasks on a
	// node that cannot serve the data, and the deploy itself could hang
	// waiting for the volume bind. The pause clears automatically when the
	// node returns to the swarm, or when a `stack move` re-pins the stack to
	// a healthy node (the pin changes, so the check passes again).
	stacks, err := r.Store.ListStacks(ctx)
	if err != nil {
		if firstErr == nil {
			firstErr = fmt.Errorf("list stacks for reconcile: %w", err)
		}
		return firstErr
	}
	log.Debug().Int("stacks", len(stacks)).Msg("reconcile — app-stack drift pass: re-translating latest manifests")
	health := r.nodeHealth(ctx, log)
	r.recordStorageNodeHealth(ctx, health)
	for _, st := range stacks {
		if paused, node := r.storagePaused(ctx, st.Name, health); paused {
			r.logStoragePaused(st.Name, node, log)
			r.tryStorageFailover(ctx, st.Name, node, health, log)
			continue
		}
		if waiting, left := r.inBackoff(st, time.Now()); waiting {
			log.Debug().Str("stack", st.Name).Dur("retry_in", left).
				Msg("reconcile — app stack is backing off after a failed sync")
			continue
		}
		res, serr := r.DeployService.Sync(ctx, st.Name)
		switch {
		case errors.Is(serr, store.ErrRevisionNotFound):
			// This node holds the stack LIST but not this stack's revision:
			// either it was deployed after this node's last poll, or the mirror
			// predates the row. There is nothing to
			// re-render, and nothing is broken: do not record a stack error,
			// do not mark the stack errored, and say so once rather than on
			// every pass.
			r.noteNoStoredRevision(st.Name, log)
		case serr != nil:
			r.handleSyncError(ctx, st.Name, st.CurrentRevision, serr, log)
			// Retry later, not in two minutes: the retry costs a health wait, and a
			// crash-looping service should not be re-deployed on every pass.
			if wait := r.scheduleBackoff(st, time.Now()); wait > 0 {
				log.Info().Str("stack", st.Name).Dur("retry_in", wait).
					Msg("reconcile — next attempt for this stack is delayed")
			}
		case res != nil && res.Changed:
			r.clearBackoff(st.Name)
			log.Info().Str("stack", st.Name).Int64("revision", res.Revision).Msg("reconcile — app stack drifted, synced (new revision)")
		default:
			r.clearBackoff(st.Name)
			log.Debug().Str("stack", st.Name).Msg("reconcile — app stack converged (rendered hash unchanged, no-op)")
		}
	}

	// (b2) crash-loop quarantine: a service that keeps recreating tasks while
	// under-replicated is scaled to 0 instead of melting the node. Resumes on
	// the next deploy revision (or when the service is already back).
	r.guardCrashLoops(ctx, stacks, log)

	// (c) health snapshot
	if err := r.snapshotHealth(ctx, log); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// syncErrorHeartbeat is the minimum interval between the per-stack "still
// failing" WRN heartbeat. A permanently broken stack is silent between state
// changes, but a heartbeat every hour keeps it visible without per-pass spam.
const syncErrorHeartbeat = time.Hour

// storagePauseHeartbeat is the minimum interval between the per-stack "still
// down" WRN heartbeat for a paused stack (same cadence as the sync error).
const storagePauseHeartbeat = time.Hour

// retryBackoff is one stack's retry state.
type retryBackoff struct {
	failures int
	until    time.Time
	// revision is the stack's current revision when the failure was scheduled. A NEW
	// revision means a new deploy intent and clears the delay. It is deliberately not
	// updated_at: recording the failure itself bumps that column, so keying on it made
	// every retry look like an operator action and the ladder never grew — measured live,
	// three passes in a row each reporting retry_in=120000.
	revision int64
}

// backoffDelay is the wait after the Nth consecutive failure: 2m, 4m, 8m, 16m, then
// 30m. Bounded on purpose — a stack is broken, not gone, and the operator must not
// have to remember to re-arm it.
func backoffDelay(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	d := 2 * time.Minute
	for i := 1; i < failures; i++ {
		d *= 2
		if d >= 30*time.Minute {
			return 30 * time.Minute
		}
	}
	return d
}

// inBackoff reports whether this stack is waiting out a retry delay. A stack whose
// row changed since the failure was scheduled is due immediately: a new deploy or a
// `stack sync` is an operator's answer to the failure, not more of the same.
func (r *Reconciler) inBackoff(st *store.Stack, now time.Time) (bool, time.Duration) {
	r.backoffMu.Lock()
	defer r.backoffMu.Unlock()
	b, ok := r.backoff[st.Name]
	if !ok {
		return false, 0
	}
	if b.revision != st.CurrentRevision {
		delete(r.backoff, st.Name)
		return false, 0
	}
	if now.Before(b.until) {
		// Sub(now), not time.Until: the caller may pass an injected clock (tests, and any
		// future "what would the next pass do" preview), and the answer must be measured
		// against THAT clock rather than the wall.
		return true, b.until.Sub(now).Round(time.Second)
	}
	return false, 0
}

// scheduleBackoff records a failure and returns the wait it earned.
func (r *Reconciler) scheduleBackoff(st *store.Stack, now time.Time) time.Duration {
	r.backoffMu.Lock()
	defer r.backoffMu.Unlock()
	if r.backoff == nil {
		r.backoff = map[string]retryBackoff{}
	}
	b := r.backoff[st.Name]
	b.failures++
	b.until = now.Add(backoffDelay(b.failures))
	b.revision = st.CurrentRevision
	r.backoff[st.Name] = b
	return backoffDelay(b.failures)
}

// clearBackoff forgets a stack's failures after a successful sync.
func (r *Reconciler) clearBackoff(stackName string) {
	r.backoffMu.Lock()
	defer r.backoffMu.Unlock()
	delete(r.backoff, stackName)
}

// handleSyncError logs and persists an app-sync failure exactly once per
// distinct error string per stack: a permanently broken stack (e.g. a
// manifest written before App.volumes became a map) fails every pass, so
// logging every pass spams the daemon log. The error is logged and recorded
// when it first appears or CHANGES; unchanged repeats are silent except a WRN
// heartbeat once per hour. The stack's status is marked "error" with the
// parse error as its message so the console shows it.
func (r *Reconciler) handleSyncError(ctx context.Context, stackName string, revision int64, err error, log zerolog.Logger) {
	errStr := err.Error()
	r.syncErrMu.Lock()
	if r.lastSyncErrs == nil {
		r.lastSyncErrs = map[string]string{}
	}
	prev, seen := r.lastSyncErrs[stackName]
	changed := !seen || prev != errStr
	if changed {
		r.lastSyncErrs[stackName] = errStr
	}
	r.syncErrMu.Unlock()

	if changed {
		log.Error().Err(err).Str("stack", stackName).Msg("reconcile — app sync failed")
		if r.Store != nil {
			// Record the parse error on the stack so the console shows the
			// message (Deploy cannot: it has no app row when the manifest
			// fails to parse), and mark the stack errored.
			if _, e := r.Store.RecordStackError(ctx, stackName, revision, errStr); e != nil {
				log.Error().Err(e).Str("stack", stackName).Msg("reconcile — record stack error failed")
			}
			if e := r.Store.SetStackStatus(ctx, store.StackStatus{
				StackName: stackName, Status: StatusError,
				Services: map[string]string{}, UpdatedAt: time.Now().Unix(),
			}); e != nil {
				log.Error().Err(e).Str("stack", stackName).Msg("reconcile — store stack status failed")
			}
		}
		return
	}

	// Heartbeat: WRN once per hour max so the operator still sees the stuck
	// stack occasionally without per-pass spam.
	r.syncErrMu.Lock()
	if r.lastSyncWarn == nil {
		r.lastSyncWarn = map[string]time.Time{}
	}
	last, ok := r.lastSyncWarn[stackName]
	if !ok || time.Since(last) >= syncErrorHeartbeat {
		r.lastSyncWarn[stackName] = time.Now()
		r.syncErrMu.Unlock()
		log.Warn().Err(err).Str("stack", stackName).Msg("reconcile — app sync still failing (unchanged error)")
		return
	}
	r.syncErrMu.Unlock()
}

// noteNoStoredRevision reports a stack this node has a row for but no revision
// of. The mirror carries the whole revision history, so a promoted leader
// normally has the row current_revision points at and reconciles normally. It
// remains reachable — a stack deployed after the last poll, or a mirror that
// predates the row — and it must not be treated as damage when it happens.
//
// It is deliberately NOT handleSyncError: there is no failure, so nothing is
// recorded on the stack and its status is left to the health snapshot (which
// reads live Swarm service state). The notice is logged once per stack per
// process, since the condition only changes when an operator re-deploys.
func (r *Reconciler) noteNoStoredRevision(stackName string, log zerolog.Logger) {
	r.syncErrMu.Lock()
	if r.noRevSeen == nil {
		r.noRevSeen = map[string]bool{}
	}
	seen := r.noRevSeen[stackName]
	r.noRevSeen[stackName] = true
	r.syncErrMu.Unlock()

	if seen {
		log.Debug().Str("stack", stackName).Msg("reconcile — still no stored revision on this node; drift check skipped")
		return
	}
	log.Info().Str("stack", stackName).
		Msg("reconcile — no stored revision on this node (the mirror predates it, or the stack was deployed after the last poll): drift check skipped until the stack is re-deployed; the stack row, its configs and secrets are intact")
}

// logStoragePaused logs the "storage node down; pausing app sync" warning the
// same way handleSyncError throttles sync failures: once per distinct down
// node (state change) and then a WRN heartbeat once per hour while the stack
// stays paused. A permanently-down storage node is otherwise silent between
// state changes instead of spamming the daemon log every pass.
func (r *Reconciler) logStoragePaused(stackName, node string, log zerolog.Logger) {
	r.pauseWarnMu.Lock()
	if r.lastPauseNode == nil {
		r.lastPauseNode = map[string]string{}
	}
	prev, seen := r.lastPauseNode[stackName]
	changed := !seen || prev != node
	if changed {
		r.lastPauseNode[stackName] = node
	}
	r.pauseWarnMu.Unlock()

	if changed {
		log.Warn().Str("stack", stackName).Str("node", node).
			Msg("reconcile — storage node down; pausing app sync (clears when the node returns or the stack is moved)")
		return
	}

	r.pauseWarnMu.Lock()
	if r.lastPauseWarn == nil {
		r.lastPauseWarn = map[string]time.Time{}
	}
	last, ok := r.lastPauseWarn[stackName]
	if !ok || time.Since(last) >= storagePauseHeartbeat {
		r.lastPauseWarn[stackName] = time.Now()
		r.pauseWarnMu.Unlock()
		log.Warn().Str("stack", stackName).Str("node", node).
			Msg("reconcile — storage node still down; app sync still paused (unchanged)")
		return
	}
	r.pauseWarnMu.Unlock()
}

// nodeHealth maps each swarm node hostname to whether it is ready to host
// storage: present in the node list, Status "ready" and Availability
// "active". Returns nil when the swarm cannot be queried (standalone/local
// mode or a NodeList failure) — callers then skip the pause logic entirely
// and behave exactly as before.
func (r *Reconciler) nodeHealth(ctx context.Context, log zerolog.Logger) map[string]bool {
	if r.Docker == nil {
		return nil
	}
	nodes, err := r.Docker.NodeList(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("reconcile — node list failed; storage-outage pause disabled this pass")
		return nil
	}
	health := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		health[n.Hostname] = n.Status == "ready" && n.Availability == "active"
	}
	return health
}

// storagePaused reports whether the stack's storage node is currently down.
// A stack is never paused when the swarm is not queryable (nil health), when
// it has no storage pin (stateless, or role-based placement), or when the
// deploy service / resolver is not configured.
func (r *Reconciler) storagePaused(ctx context.Context, stackName string, health map[string]bool) (bool, string) {
	if r.DeployService == nil || len(health) == 0 {
		return false, ""
	}
	pins, err := r.DeployService.StoragePinsForStack(ctx, stackName)
	if err != nil {
		r.Log.Warn().Err(err).Str("stack", stackName).Msg("reconcile — storage-pin resolution failed; not pausing")
		return false, ""
	}
	for _, pin := range pins {
		if !health[pin] {
			return true, pin
		}
	}
	return false, ""
}

// tryStorageFailover attempts an automatic storage failover when a stack's
// storage node is down: pick a healthy alternate storage node (from the
// storage_nodes setting that is currently ready+active) and move the stack
// there, restoring its data from S3 (the down node's local archive is
// unreachable). The move runs in a detached goroutine so it never blocks the
// converge pass, and a per-stack cooldown prevents re-triggering a move every
// pass while the node stays down. Silent when no alternate storage node is
// configured/healthy or when the deploy service is not wired.
func (r *Reconciler) tryStorageFailover(ctx context.Context, stackName, downNode string, health map[string]bool, log zerolog.Logger) {
	if r.DeployService == nil && r.FailoverMove == nil {
		return
	}
	if r.Store == nil {
		return
	}
	if !cluster.LoadStorageFailover(ctx, r.Store) {
		telemetry.RecordStorageFailoverDisabled(ctx, stackName, downNode)
		log.Warn().Str("stack", stackName).Str("node", downNode).
			Msg("reconcile — storage node down but automatic failover is disabled (set storage_failover=true to move stacks automatically)")
		return
	}
	raw := r.Store.SettingDefault(ctx, cluster.SettingStorageNodes(), "")
	candidates := stacks.ParseStorageNodes(raw)
	var target string
	for _, c := range candidates {
		if c == downNode {
			continue
		}
		if health[c] {
			target = c
			break
		}
	}
	if target == "" {
		log.Debug().Str("stack", stackName).Str("node", downNode).Msg("reconcile — storage failover: no healthy alternate storage node; stack stays paused")
		return
	}
	r.failoverMu.Lock()
	if r.lastFailover == nil {
		r.lastFailover = map[string]time.Time{}
	}
	if last, ok := r.lastFailover[stackName]; ok && time.Since(last) < failoverCooldown {
		r.failoverMu.Unlock()
		return
	}
	r.lastFailover[stackName] = time.Now()
	r.failoverMu.Unlock()

	move := r.FailoverMove
	if move == nil {
		move = func(ctx context.Context, name, targetNode string) error {
			return r.DeployService.MoveWithOptions(ctx, name, targetNode, stacks.MoveOptions{FromS3: true})
		}
	}

	log.Warn().Str("stack", stackName).Str("from", downNode).Str("to", target).
		Msg("reconcile — storage failover: moving stack to a healthy storage node (S3 restore)")
	go func() {
		mvCtx := context.WithoutCancel(ctx)
		if err := move(mvCtx, stackName, target); err != nil {
			r.Log.Warn().Err(err).Str("stack", stackName).Str("to", target).Msg("reconcile — storage failover move failed")
			return
		}
		r.Log.Info().Str("stack", stackName).Str("to", target).Msg("reconcile — storage failover move completed")
		telemetry.RecordStorageFailover(mvCtx, stackName, downNode, target)
		if err := r.Store.SetStackFailover(mvCtx, store.StackFailover{
			StackName: stackName, FromNode: downNode, ToNode: target, At: time.Now().Unix(),
		}); err != nil {
			r.Log.Warn().Err(err).Str("stack", stackName).Msg("reconcile — record storage failover marker")
		}
	}()
}

// recordStorageNodeHealth emits the pmcluster.storage.node.down gauge for every
// configured storage node (1 = down, 0 = healthy) so operators can alert on it
// from OpenObserve. No-op when the storage list or health map is unavailable.
func (r *Reconciler) recordStorageNodeHealth(ctx context.Context, health map[string]bool) {
	if r.Store == nil || len(health) == 0 {
		return
	}
	for _, n := range stacks.ParseStorageNodes(r.Store.SettingDefault(ctx, cluster.SettingStorageNodes(), "")) {
		down := 0
		if !health[n] {
			down = 1
		}
		telemetry.RecordStorageNodeDown(ctx, n, down)
	}
}

// snapshotHealth writes a stack_status row per store stack, with per-service
// statuses derived from the live swarm. A stack the swarm no longer knows
// reads unknown. Also clears status rows for stacks removed from the store.
func (r *Reconciler) snapshotHealth(ctx context.Context, log zerolog.Logger) error {
	stackRows, err := r.Store.ListStacks(ctx)
	if err != nil {
		return fmt.Errorf("list stacks for health snapshot: %w", err)
	}
	quarantine := r.loadQuarantine(ctx)
	seen := map[string]bool{}
	for _, st := range stackRows {
		seen[st.Name] = true
		svcs, err := r.Services.List(ctx, st.Name)
		if err != nil {
			log.Error().Err(err).Str("stack", st.Name).Msg("reconcile — service list failed")
			if serr := r.Store.SetStackStatus(ctx, store.StackStatus{StackName: st.Name, Status: StatusUnknown, Services: map[string]string{}, UpdatedAt: time.Now().Unix()}); serr != nil {
				log.Error().Err(serr).Str("stack", st.Name).Msg("reconcile — store stack status failed")
			}
			continue
		}
		svcStatus := map[string]string{}
		for _, s := range svcs {
			svcStatus[s.Name] = ServiceStatus(s)
			log.Debug().Str("stack", st.Name).Str("service", s.Name).
				Str("status", ServiceStatus(s)).Uint64("replicas", s.Replicas).
				Uint64("desired", s.Desired).Str("update_state", s.UpdateState).
				Bool("run_once", s.RunOnce).Msg("reconcile — service status derived")
		}
		status := StackStatus(*st, svcs)
		for _, s := range svcs {
			if rec, ok := quarantine[s.Name]; ok && rec.Stack == st.Name {
				svcStatus[s.Name] = StatusError
				status = StatusError
			}
		}
		log.Debug().Str("stack", st.Name).Str("status", status).Int("services", len(svcs)).
			Msg("reconcile — stack status derived")
		if err := r.Store.SetStackStatus(ctx, store.StackStatus{StackName: st.Name, Status: status, Services: svcStatus, UpdatedAt: time.Now().Unix()}); err != nil {
			log.Error().Err(err).Str("stack", st.Name).Msg("reconcile — store stack status failed")
		}
	}
	// Tidy: remove snapshot rows for stacks no longer in the store.
	rows, err := r.Store.ListStackStatuses(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !seen[row.StackName] {
			// Best-effort cleanup; SetStackStatus would re-add, so use the
			// store's delete path.
			if err := r.Store.DeleteStackStatus(ctx, row.StackName); err != nil && !errors.Is(err, store.ErrNotFound) {
				log.Error().Err(err).Str("stack", row.StackName).Msg("reconcile — prune stale status failed")
			} else {
				log.Debug().Str("stack", row.StackName).Msg("reconcile — pruned stale stack status row")
			}
		}
	}
	log.Debug().Int("stacks", len(seen)).Int("status_rows", len(rows)).Msg("reconcile — health snapshot written")
	return nil
}

// Loop runs reconcile passes until ctx is cancelled. It is event-driven when
// Docker events are available (each swarm event triggers a debounced pass) and
// falls back to the safety-net ticker (Interval). Interval 0 (the default)
// disables the loop entirely — daemons opt into convergence with
// reconcile_interval > 0.
func (r *Reconciler) Loop(ctx context.Context) {
	log := r.Log.With().Str("component", "reconcile").Logger()
	if r.Interval <= 0 {
		log.Info().Msg("reconcile loop — disabled (reconcile_interval 0)")
		return
	}
	var evCh <-chan runtime.Event
	if r.Docker != nil {
		evCh, _ = r.Docker.Events(ctx, time.Now().Add(-time.Minute))
		log.Debug().Msg("reconcile loop — watching Docker swarm events")
	}
	var ticker *time.Ticker
	if r.Interval > 0 {
		ticker = time.NewTicker(r.Interval)
		defer ticker.Stop()
		log.Debug().Dur("interval", r.Interval).Msg("reconcile loop — safety-net ticker armed")
	}
	// Debounce: coalesce bursts of events into one pass.
	var trigger <-chan time.Time
	var timer *time.Timer
	const debounce = 2 * time.Second
	for {
		select {
		case <-ctx.Done():
			log.Info().Msg("reconcile loop stopped")
			return
		case ev, ok := <-evCh:
			if !ok {
				// The event stream closed (the Docker client shut down, or the
				// events watch ended): a closed channel would otherwise yield
				// zero-value events forever and busy-spin this select. Disable
				// the case and fall back to the safety-net ticker.
				evCh = nil
				continue
			}
			log.Debug().Str("type", ev.Type).Str("action", ev.Action).Str("stack", ev.Stack).
				Str("service", ev.Service).Msg("reconcile loop — swarm event received")
			if timer == nil {
				log.Debug().Dur("debounce", debounce).Msg("reconcile loop — debounce timer armed")
				timer = time.NewTimer(debounce)
				trigger = timer.C
			}
		case <-trigger:
			timer.Stop()
			timer = nil
			trigger = nil
			log.Debug().Msg("reconcile loop — debounce elapsed, running pass")
			r.pass(ctx, log)
		case <-tickIf(ticker, ctx):
			log.Debug().Msg("reconcile loop — safety-net tick, running pass")
			r.pass(ctx, log)
		}
	}
}

// pass runs one guarded pass with error capture for the /health surface.
func (r *Reconciler) pass(ctx context.Context, log zerolog.Logger) {
	if err := r.RunOnce(ctx); err != nil {
		log.Error().Err(err).Msg("reconcile pass failed")
	}
}

// tickIf adapts a nil-safe ticker channel for the select.
func tickIf(t *time.Ticker, ctx context.Context) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}
