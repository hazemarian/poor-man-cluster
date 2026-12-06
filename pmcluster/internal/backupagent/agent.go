// Package backupagent is the node-local half of the backup pipeline.
//
// It runs as a privileged one-shot (systemd timer → `pmcluster backup-agent
// run`) rather than as a Swarm service, because the only way to take a
// consistent image of a live volume without stopping anything is a
// freeze-and-snapshot on the host: fsfreeze + LVM thin snapshot. A Swarm task
// cannot do that — it is rescheduled, it cannot hold a lock across the run,
// and it has no reliable ordering with the agent's own lifecycle.
//
// The agent is deliberately engine-agnostic: it never reads a database. It
// captures whatever files the stack owns, one artifact per stack, and records
// how the image was obtained.
//
// # Deliberately not implemented: Postgres PITR
//
// The snapshot restores to the instant it was taken, so RPO is the hourly
// interval and the finest undo is an hour. Point-in-time recovery would make
// both arbitrary — a base image plus a continuous WAL stream replayed to a
// timestamp. It is a FUTURE PLAN, not a gap somebody forgot:
//
//   - base: the snapshot taken here is already a valid base (crash-consistent,
//     and Postgres replays its own tail on start);
//   - stream: pg_receivewal inside the stack's Postgres container, writing into
//     <stack>/_wal over the container's local trust socket with its own
//     POSTGRES_USER — no password, no new role, no pg_hba change, which is the
//     only reason it is viable on a platform that does not hold database
//     credentials;
//   - prerequisite, not follow-up: max_slot_wal_keep_size is -1 (unlimited) on
//     our instances today. A receiver that dies while a slot exists makes
//     Postgres retain WAL forever and fill the disk, so the cap and the
//     pg_replication_slots.wal_status alert must land BEFORE the slot exists;
//   - restore: extract the base, point restore_command at the shipped WAL, write
//     recovery.signal, set recovery_target_time, start once.
//
// Limits to state before anyone builds it: WAL replays only into the same major
// version, PITR rewinds a whole instance rather than a table, and MySQL/MariaDB
// need their own binlog equivalent. See docs/storage-and-databases.md,
// "Future plan: Postgres point-in-time recovery".
package backupagent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/backups"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// Prefix is the member prefix inside every artifact.
//
// It is NOT cosmetic: the archives the offen agents produced carried
// "/backup/data/<stack>/..." members, and internal/backups/browse.go strips
// exactly that prefix on browse and restore. Writing the same prefix keeps
// browse, restore, prune-to-snapshot, the console and the CLI working with no
// changes at all — the artifact is narrower (one stack), the wire format is
// identical.
const Prefix = "backup/data"

// lockPath is the one run lock, taken by the agent itself.
//
// It used to live in the systemd unit's ExecStart, which meant anything that did
// not go through the unit — a forced run, a single-stack run, an operator in a
// shell — ran concurrently with the hourly job. Two concurrent runs freeze the
// same filesystem and tar the same stacks; on production that produced a frozen
// node, a 33-minute orphan run and a dashboard full of failures. The lock belongs
// to the work, not to the launcher.
const lockPath = "/run/pmcluster-backup.lock"

// ErrAlreadyRunning is returned when another run holds the lock.
var ErrAlreadyRunning = errors.New("another backup run is in progress")

// lockRuns takes the run lock, trying the lock file's home first and the archive
// directory second.
func (a *Agent) lockRuns() (func(), error) {
	candidates := []string{a.LockPath}
	if a.LockPath == "" {
		candidates = []string{lockPath}
	}
	// TempDir, not the archive directory: the lock must never appear as an
	// artifact, and prune/discovery count what is in there.
	candidates = append(candidates, filepath.Join(os.TempDir(), "pmcluster-backup.lock"))
	var lastErr error
	for _, c := range candidates {
		release, err := acquireLock(c)
		if err == nil {
			return release, nil
		}
		// "Held by someone else" is an answer, not a reason to try the next
		// path: falling through would defeat the lock entirely, which is exactly
		// how two runs ended up freezing the same filesystem.
		if errors.Is(err, ErrAlreadyRunning) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

// acquireLock takes the run lock or reports that someone else has it.
func acquireLock(path string) (release func(), err error) {
	if path == "" {
		path = lockPath
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open run lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// tracer emits one span per run, per phase and per stack.
//
// A run that froze a production node for seventeen minutes left nothing behind
// but one opaque duration: the number said a phase was slow, not which one,
// and the only way to tell was to reproduce it. Spans answer that question from
// the trace: freeze, lvcreate, tar, verify and ship are separate spans with their
// own durations, so the slow one names itself.
func tracer() trace.Tracer { return otel.Tracer("pmcluster/backupagent") }

// PoolAbortPercent is the thin-pool data percentage at which a run aborts.
// A thin snapshot that fills its pool is invalidated by the kernel and cannot
// be read back, so stopping early with a loud failure beats shipping an image
// that silently went away mid-copy.
const PoolAbortPercent = 80.0

// StackPlan is one stack the node is responsible for.
type StackPlan struct {
	// Name is the stack (and its directory under the volume root).
	Name string `json:"name"`
	// Volumes narrows what is captured, as paths relative to the stack
	// directory. Empty means the whole stack directory.
	Volumes []string `json:"volumes,omitempty"`
}

// Plan is the leader's instruction set for one node. It is cached on the node
// so a run never depends on the leader being reachable: the agent prefers the
// cached copy, asks the leader for a refresh, and proceeds either way.
type Plan struct {
	Node        string      `json:"node"`
	Stacks      []StackPlan `json:"stacks"`
	GeneratedAt int64       `json:"generated_at,omitempty"`
	// VolumeRoot is the host directory the plan's stacks live under.
	VolumeRoot string `json:"volume_root,omitempty"`
	// Orphans names directories under VolumeRoot that belong to no deployed
	// stack — the leftovers of a removed stack, or a `stack move` that
	// deliberately leaves the source subtree behind. They are listed rather than
	// merely absent so the agent can report them instead of discovering them by
	// accident, and so an operator can see what is being kept and why.
	Orphans []string `json:"orphans,omitempty"`
}

// StackNames returns the planned stack names, for diffing against disk.
func (p Plan) StackNames() []string {
	out := make([]string, 0, len(p.Stacks))
	for _, s := range p.Stacks {
		out = append(out, s.Name)
	}
	sort.Strings(out)
	return out
}

// Stack is one stack's outcome.
type Stack struct {
	Stack  string `json:"stack"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
	// Archive is the filename (leaf) written into the archive dir.
	Archive string `json:"archive,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
	Files   int    `json:"files,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	// Verified is true only when the archive was reopened and its databases
	// answered an integrity question.
	Verified bool   `json:"verified"`
	Engine   string `json:"engine,omitempty"`
	Detail   string `json:"detail,omitempty"`
	// Empty marks a stack that had nothing to archive: the snapshot subtree held
	// no regular files. The stack is not a failure — an app that never wrote data
	// is not broken — but it did not produce an artifact, and saying so is the
	// difference between "backed up" and "backed up nothing".
	Empty bool `json:"empty,omitempty"`
	// Where lists every place this artifact can be restored from: the node's
	// own archive directory always, plus the store and/or the offsite bucket
	// when those are configured. A run record that says only "succeeded" is not
	// enough once backups may live in one of three places — the operator has to
	// be able to answer "where is the copy of THIS stack" without guessing.
	Where []string `json:"where,omitempty"`
}

// Result is what the run reports back. It is written to disk first and posted
// to the leader best-effort: the artifact is the record, the report is
// enrichment.
type Result struct {
	// Pruned is what retention removed after the run.
	Pruned  backups.PruneResult `json:"pruned,omitempty"`
	Node    string              `json:"node"`
	Started int64               `json:"started_at"`
	Ended   int64               `json:"ended_at"`
	Stacks  []Stack             `json:"stacks"`
	// Error is set when the run as a whole failed (no snapshot, pool abort).
	Error string `json:"error,omitempty"`
	// Snapshot records how consistency was obtained for this run.
	Snapshot backups.SnapshotFacts `json:"snapshot"`
	// Warnings name conditions that make an artifact less useful than it looks —
	// a stack split across filesystems, so its snapshot holds half of it.
	Warnings []string `json:"warnings,omitempty"`
}

// Succeeded reports whether every planned stack that HAD something to archive
// produced a verified artifact.
//
// A stack with an empty subtree is not a failure: an app that has written nothing
// yet is not broken, and a stack whose volume lives on another node is a
// placement question, not a backup error. Both are reported (Empty, plus a run
// warning) so nobody mistakes "no artifact" for "archived", but neither turns the
// hourly run red — a check that fails on a healthy empty stack is a check that
// gets ignored, which is how a real failure hides.
func (r Result) Succeeded() bool {
	if r.Error != "" {
		return false
	}
	for _, s := range r.Stacks {
		if s.Empty {
			continue
		}
		if !s.OK {
			return false
		}
	}
	return true
}

// PlanFromDisk derives a plan from the volume root itself: one stack per
// directory, which is exactly the layout the platform's bind mounts create
// (/var/stack/data/<stack>/<volume>/…).
//
// It exists so an hourly run does not depend on the control plane publishing a
// plan. The leader's plan stays authoritative when it is available — it carries
// attribution the filesystem cannot know, such as which volumes belong to a
// stack that was moved — but a backup that stops because a leader is down is not
// a backup. lost+found is skipped: it belongs to no stack.
func PlanFromDisk(root string) (Plan, error) {
	plan := Plan{VolumeRoot: root}
	entries, err := os.ReadDir(root)
	if err != nil {
		return plan, fmt.Errorf("read %s: %w", root, err)
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "lost+found" {
			continue
		}
		plan.Stacks = append(plan.Stacks, StackPlan{Name: e.Name()})
	}
	return plan, nil
}

// PlanFromStacks builds a plan from what is actually deployed, cross-checked
// against what is on disk. `deployed` is the set of stack names the swarm knows.
//
// This is what stops a deleted stack's volumes from being archived forever: the
// directory cannot know it is an orphan, but the control plane can. Directories
// with no deployed stack land in Orphans — reported, not silently dropped, because
// "your backup stopped covering this" is a fact an operator must see.
func PlanFromStacks(root string, deployed map[string]bool) (Plan, error) {
	plan, err := PlanFromDisk(root)
	if err != nil {
		return plan, err
	}
	plan.GeneratedAt = time.Now().UTC().Unix()
	kept := plan.Stacks[:0]
	for _, s := range plan.Stacks {
		if deployed[s.Name] {
			kept = append(kept, s)
			continue
		}
		plan.Orphans = append(plan.Orphans, s.Name)
	}
	plan.Stacks = kept
	sort.Strings(plan.Orphans)
	return plan, nil
}

// OrphanDirs lists the directories under root that the plan does not cover.
func OrphanDirs(root string, plan Plan) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, s := range plan.Stacks {
		known[s.Name] = true
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "lost+found" || known[e.Name()] {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out, nil
}

// NewestMtime reports the most recent modification anywhere under dir.
//
// It is how the agent decides whether a directory the plan calls an orphan is
// still being written to: a stack deployed after the plan was generated starts
// writing into its volume immediately, and that mtime is newer than the plan.
// Without that check a stale plan would quietly stop backing up a live stack.
func NewestMtime(dir string) int64 {
	var newest int64
	_ = filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if t := fi.ModTime().Unix(); t > newest {
			newest = t
		}
		return nil
	})
	return newest
}

// Verifier is the optional pre-flight a snapshotter may implement. Run calls it
// before freezing anything: a node that cannot prove its volume root is the
// volume it is configured to snapshot must fail loudly, not archive the wrong
// tree.
type Verifier interface {
	Verify(ctx context.Context, root string) error
}

// Snapshotter turns the live volume root into a tree nothing writes to.
// Production is LVMSnapshotter; NoSnapshot exists for tests and --dry-run.
type Snapshotter interface {
	// Freeze blocks writes on the filesystem holding root. The window must be
	// milliseconds: everything on the node stalls inside it.
	Freeze(ctx context.Context, root string) error
	// Thaw releases the freeze. It must run even when Freeze failed half-way.
	Thaw(ctx context.Context, root string) error
	// Snapshot captures root and returns a readable directory plus a token
	// Drop later accepts.
	Snapshot(ctx context.Context, root string, at time.Time) (dir, token string, err error)
	// Usage reports thin-pool data percentage, or -1 when not applicable.
	Usage(ctx context.Context) (float64, error)
	// Drop releases the snapshot.
	Drop(ctx context.Context, token string) error
	// Kind labels the mechanism in the manifest ("lvm", "none").
	Kind() string
}

// Agent performs one run.
type Agent struct {
	// Node is the swarm node id. It must be the id, not the hostname: the
	// legacy archiveNodeID parser in internal/stacks splits the name on the
	// first '-' and swarm ids contain none.
	Node       string
	VolumeRoot string
	// ArchiveDir is where artifacts and their sidecars land (the host's
	// /var/stack/backup today, so discovery needs no change).
	ArchiveDir string
	Snapshot   Snapshotter
	// LockPath overrides the run lock; empty means /run/pmcluster-backup.lock.
	LockPath string
	// RunDir holds previous run records; the last freeze duration is read from
	// the newest one before this run decides to freeze.
	RunDir string
	// MountsFile overrides /proc/self/mounts; tests only.
	MountsFile string
	// Now is overridable in tests.
	Now func() time.Time
	// Logf receives progress lines.
	Logf func(format string, args ...any)
	// Ship, when set, is called per artifact after it is written and
	// verified: the node uploads its own archives.
	Ship func(ctx context.Context, archivePath string) ([]string, error)

	// Report tells the control plane that a stack is archived: the artifact, its
	// size, its hash and where the copies live. Called per stack, AFTER the last
	// destination confirmed the object, so a record never claims a backup that did
	// not land. Nil-safe: a node that cannot reach the leader still backs up, and
	// the sidecar beside the artifact remains the fallback record.
	Report func(ctx context.Context, rec store.ArtifactRecord) error
	// Verify inspects one artifact. Nil means VerifyArchive with the default
	// rules.
	Verify func(archivePath, stack string) (engine, detail string, err error)
	// Retention, when set, prunes the archive directory after a run. Zero value
	// means "leave the archives alone" — a test or a one-off run must not delete
	// history just because it happened to execute.
	Retention *backups.Retention
	// KeepLocalMode is how much this node keeps on its own disk:
	//
	//	"dense"   (default) the whole retention window
	//	"minimal" one artifact per stack — the newest, kept so the weekly drill
	//	          and a local restore still have a source
	//	"none"    nothing: the artifact and its sidecar are removed as soon as
	//	          every configured destination has confirmed the object
	//
	// Empty means dense. "none" leaves the node with no local artifact at all,
	// which is deliberate — the copies are in the store and the bucket — but it
	// also means the weekly drill has nothing to extract: that is the trade the
	// operator is making, and doctor reports it.
	KeepLocalMode string
	// DryRun walks the plan and reports what it would do without freezing,
	// snapshotting or writing anything.
	DryRun bool
	// snapLV is the snapshot token for the run in progress, recorded in each
	// artifact's manifest.
	snapLV string
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

func (a *Agent) logf(format string, args ...any) {
	if a.Logf != nil {
		a.Logf(format, args...)
	}
}

// UnplannedDirs lists directories under the volume root that the plan does not
// mention. They are never archived implicitly — a decommissioned stack's
// leftover directory must not quietly enter the backup set — but they are
// reported so an operator can delete them or add the stack back.
func UnplannedDirs(volumeRoot string, plan Plan) []string {
	return UnplannedDirsFor(volumeRoot, plan.StackNames())
}

// UnplannedDirsFor is UnplannedDirs against an explicit set of planned names.
//
// A narrowed run (`--only-stack`) must not report the plan's OTHER stacks as
// "not in the plan and not archived": they are in the plan, they were simply not
// asked for this time, and a warning that lists twelve live stacks trains the
// operator to ignore the warning that matters.
func UnplannedDirsFor(volumeRoot string, plannedNames []string) []string {
	entries, err := os.ReadDir(volumeRoot)
	if err != nil {
		return nil
	}
	planned := make(map[string]bool, len(plannedNames))
	for _, name := range plannedNames {
		planned[name] = true
	}
	var out []string
	for _, e := range entries {
		// lost+found exists on every freshly mkfs'd volume and belongs to no
		// stack: warning about it on a brand-new node would train the operator
		// to ignore the warning that matters.
		if !e.IsDir() || planned[e.Name()] || e.Name() == "lost+found" {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// Run executes the plan: one freeze, one snapshot, one artifact per stack.
func (a *Agent) Run(ctx context.Context, plan Plan) (Result, error) {
	res := Result{Node: a.Node, Started: a.now().Unix()}
	if a.Node == "" {
		return res, errors.New("backup-agent: node id is required")
	}
	if a.VolumeRoot == "" || a.ArchiveDir == "" {
		return res, errors.New("backup-agent: volume root and archive dir are required")
	}
	if a.Snapshot == nil {
		return res, errors.New("backup-agent: no snapshotter configured")
	}
	// One run per node, whichever way it was started. A dry run takes no lock:
	// it touches nothing and an operator diagnosing a stuck node should not be
	// turned away by the run they are diagnosing.
	if !a.DryRun {
		// /run is the right place, but a container-ish or unusual host may not
		// have it writable. Falling back beats failing: a run without a lock is
		// worse than one with, and both are better than no backup at all.
		release, err := a.lockRuns()
		if errors.Is(err, ErrAlreadyRunning) {
			return res, err
		}
		if err != nil {
			a.logf("backup-agent: warning: running without a lock: %v", err)
		} else {
			defer release()
		}
	}
	ctx, runSpan := tracer().Start(ctx, "backup.run",
		trace.WithAttributes(
			attribute.String("backup.node", a.Node),
			attribute.String("backup.volume_root", a.VolumeRoot),
			attribute.Int("backup.stacks_planned", len(plan.Stacks)),
			attribute.String("backup.snapshot_kind", a.Snapshot.Kind()),
		))
	defer func() {
		runSpan.SetAttributes(attribute.Int("backup.stacks_ok", len(res.Stacks)))
		if res.Error != "" {
			runSpan.SetStatus(codes.Error, res.Error)
		}
		runSpan.End()
	}()
	if len(plan.Stacks) == 0 {
		a.logf("backup-agent: plan holds no stacks for node %s — nothing to do", a.Node)
		return res, nil
	}
	res.Snapshot.Kind = a.Snapshot.Kind()
	if a.Snapshot.Kind() == "" {
		res.Snapshot.Kind = "unknown"
	}

	if a.DryRun {
		for _, s := range plan.Stacks {
			res.Stacks = append(res.Stacks, a.dryRunStack(s))
		}
		res.Ended = a.now().Unix()
		return res, nil
	}

	if v, ok := a.Snapshot.(Verifier); ok {
		if err := v.Verify(ctx, a.VolumeRoot); err != nil {
			res.Error = err.Error()
			res.Ended = a.now().Unix()
			return res, fmt.Errorf("backup-agent: %w", err)
		}
	}

	if err := os.MkdirAll(a.ArchiveDir, 0o755); err != nil {
		return res, fmt.Errorf("backup-agent: archive dir: %w", err)
	}

	// Drop snapshots a previous run could not remove. Deliberately before the
	// freeze: a stale snapshot holds pool blocks and its mount point would
	// collide with this run's.
	if cleaner, ok := a.Snapshot.(interface {
		RemoveStale(context.Context) ([]string, error)
	}); ok {
		if gone, serr := cleaner.RemoveStale(ctx); serr != nil {
			a.logf("backup-agent: warning: stale snapshot cleanup: %v", serr)
		} else if len(gone) > 0 {
			a.logf("backup-agent: removed %d snapshot(s) left by an interrupted run: %s", len(gone), strings.Join(gone, ", "))
		}
	}

	// A snapshot only holds one filesystem. A stack that mounts a second volume
	// gets half a backup, and the missing half is the redo a database needs — so
	// say it in the record rather than shipping it silently.
	if split := SplitStacks(mountsFor(a.MountsFile), a.VolumeRoot); len(split) > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"stack(s) %s mount a filesystem outside %s: the snapshot holds only part of that stack",
			strings.Join(split, ", "), a.VolumeRoot))
	}

	// Freeze, snapshot, thaw. The thaw is deferred so a snapshot failure can
	// never leave the node's filesystem frozen — that would stall every stack
	// on the node, which is far worse than a missed backup.
	// Phase timings are logged separately because "wrote blocked for 17m" was
	// once reported with no way to tell WHICH step held the freeze: the fsfreeze
	// call itself (flush), or lvcreate. One production run took seventeen minutes
	// and the number alone could not say why.
	freezeStarted := a.now()
	freezeCtx, freezeSpan := tracer().Start(ctx, "backup.freeze")
	if err := a.Snapshot.Freeze(freezeCtx, a.VolumeRoot); err != nil {
		freezeSpan.RecordError(err)
		freezeSpan.SetStatus(codes.Error, err.Error())
		freezeSpan.End()
		res.Error = fmt.Sprintf("freeze failed: %v", err)
		res.Ended = a.now().Unix()
		return res, fmt.Errorf("backup-agent: freeze %s: %w", a.VolumeRoot, err)
	}
	freezeSpan.End()
	res.Snapshot.FrozenAt = a.now().UnixNano()
	// Measured only so a future implementation of Freeze cannot silently go slow:
	// today it returns immediately.
	_ = a.now().Sub(freezeStarted)
	at := a.now()

	snapDir := ""
	token := ""
	snapErr := error(nil)
	func() {
		defer func() {
			if terr := a.Snapshot.Thaw(ctx, a.VolumeRoot); terr != nil {
				// Not fatal to the artifacts, but it must be visible.
				a.logf("backup-agent: error: THAW FAILED (%v) — the node may still be frozen", terr)
			}
			res.Snapshot.ThawedAt = a.now().UnixNano()
		}()
		snapDir, token, snapErr = a.Snapshot.Snapshot(ctx, a.VolumeRoot, at)
	}()
	snapCost := a.now().Sub(at)
	if snapErr != nil {
		freezeSpan.RecordError(snapErr)
	}
	// Freeze is a no-op by design (see LVMSnapshotter.Freeze: fsfreeze hung a node
	// for 19 minutes), so the only phase that can be slow is the snapshot itself.
	// Naming a freeze here would send an operator looking for a stall that cannot
	// happen and away from the one that can.
	if snapCost > 2*time.Second {
		a.logf("backup-agent: warning: SLOW SNAPSHOT — lvcreate+mount took %s (freeze is a no-op; the window is the snapshot)",
			snapCost.Round(time.Millisecond))
	}
	if snapErr != nil {
		// Deliberately no fallback to tarring the live tree: that is exactly
		// the bug this agent exists to remove.
		res.Error = fmt.Sprintf("snapshot failed: %v", snapErr)
		res.Ended = a.now().Unix()
		return res, fmt.Errorf("backup-agent: snapshot: %w", snapErr)
	}
	res.Snapshot.LV = token
	a.snapLV = token
	defer func() {
		if err := a.Snapshot.Drop(context.WithoutCancel(ctx), token); err != nil {
			a.logf("backup-agent: warning: drop snapshot %s: %v", token, err)
		}
	}()

	for _, s := range plan.Stacks {
		stackCtx, stackSpan := tracer().Start(ctx, "backup.stack",
			trace.WithAttributes(attribute.String("backup.stack", s.Name)))
		st := a.archiveStack(stackCtx, snapDir, s, at)
		res.Stacks = append(res.Stacks, st)
		if st.Empty {
			// Visible at run level too: a stack that produced no artifact is the
			// one thing an operator scanning an hourly log must not miss.
			res.Warnings = append(res.Warnings, fmt.Sprintf("stack %s produced no artifact: %s", st.Stack, st.Detail))
		}
		if st.Archive != "" {
			st.Where = []string{"node:" + st.Archive}
			if a.Ship != nil {
				p := filepath.Join(a.ArchiveDir, st.Archive)
				shipCtx, shipSpan := tracer().Start(ctx, "backup.ship",
					trace.WithAttributes(attribute.String("backup.stack", st.Stack)))
				where, err := a.Ship(shipCtx, p)
				shipSpan.SetAttributes(attribute.StringSlice("backup.where", where))
				if err != nil {
					shipSpan.RecordError(err)
					shipSpan.SetStatus(codes.Error, err.Error())
				}
				shipSpan.End()
				if err != nil {
					st.OK = false
					st.Reason = fmt.Sprintf("ship: %v", err)
				} else {
					st.Where = append(st.Where, where...)
					// Only after every destination CONFIRMED the object (the
					// ship function verifies each leg) may the older local copies
					// of this stack go. Deliberately per-stack and after the
					// fact: deleting before the ship is how a node ends up
					// holding neither a local copy nor a remote one.
					if (a.KeepLocalMode == "minimal" || a.KeepLocalMode == "none") && len(where) > 0 {
						if removed, derr := a.pruneLocalToNewestOfStack(st.Stack, st.Archive); derr != nil {
							res.Warnings = append(res.Warnings,
								fmt.Sprintf("stack %s: could not remove older local artifacts: %v", st.Stack, derr))
						} else if removed > 0 {
							st.Where = append(st.Where, fmt.Sprintf("node:kept-newest (%d older removed)", removed))
						}
						// "none" also removes the artifact just written: the
						// ship above confirmed every leg, so the node is no
						// longer a copy of anything.
						if a.KeepLocalMode == "none" {
							if rerr := os.Remove(p); rerr != nil && !os.IsNotExist(rerr) {
								res.Warnings = append(res.Warnings, fmt.Sprintf("stack %s: could not remove the local artifact: %v", st.Stack, rerr))
							} else {
								_ = os.Remove(p + ".json")
								_ = os.Remove(backups.ManifestName(p))
								st.Where = append(st.Where, "node:removed")
							}
						}
					}
				}
			}
			// Tell the control plane now, not when somebody next opens the
			// backups page: the artifact is on every destination we intended, the
			// local copies are pruned as configured, and this is the only moment
			// that knows all of it.
			if a.Report != nil {
				rec := store.ArtifactRecord{
					Stack: st.Stack, Node: a.Node, Archive: st.Archive,
					Status: "succeeded", Files: st.Files, Bytes: st.Bytes,
					SHA256: st.SHA256, CreatedAt: at.Unix(),
				}
				if !st.OK {
					rec.Status = "failed"
					rec.Note = st.Reason
				} else if st.Verified && st.Engine != "" {
					rec.Note = fmt.Sprintf("verified (%s): %s", st.Engine, st.Detail)
				}
				if rerr := a.Report(ctx, rec); rerr != nil {
					res.Warnings = append(res.Warnings,
						fmt.Sprintf("stack %s: shipped but the record did not reach the leader: %v", st.Stack, rerr))
				}
			}
			res.Stacks[len(res.Stacks)-1] = st
		}
		stackSpan.SetAttributes(
			attribute.Bool("backup.ok", st.OK),
			attribute.String("backup.archive", st.Archive),
			attribute.Int64("backup.bytes", st.Bytes),
			attribute.Int("backup.files", st.Files),
			attribute.String("backup.engine", st.Engine),
			attribute.Bool("backup.verified", st.Verified),
			attribute.StringSlice("backup.where", st.Where),
		)
		if !st.OK {
			stackSpan.SetStatus(codes.Error, st.Reason)
		}
		stackSpan.End()
	}

	// Pool guard: a thin snapshot approaching its pool limit is invalidated by
	// the kernel, so the artifacts above cannot be trusted even though they
	// were written. Report the run as failed and let retention keep them; the
	// operator sees a failed run with a reason instead of a silent gap.
	if pct, err := a.Snapshot.Usage(ctx); err == nil && pct >= 0 {
		res.Snapshot.PoolPercent = pct
		if pct >= PoolAbortPercent {
			res.Error = fmt.Sprintf("thin pool at %.1f%% (limit %.0f%%) — snapshot may have been invalidated", pct, PoolAbortPercent)
			a.logf("backup-agent: error: %s", res.Error)
		}
	}
	res.Ended = a.now().Unix()

	// Retention runs on the way out, after the artifacts are written and after
	// the pool guard has judged the run: pruning first would delete a good
	// artifact to make room for a bad one.
	if a.Retention != nil {
		_, retentionSpan := tracer().Start(ctx, "backup.retention")
		pruned, perr := backups.PruneArtifacts(a.ArchiveDir, *a.Retention, a.now(), false)
		res.Pruned = pruned
		if perr != nil {
			// Retention failing must not fail a run that produced good artifacts.
			a.logf("backup-agent: warning: retention: %v", perr)
		} else if len(pruned.Deleted) > 0 {
			a.logf("backup-agent: retention removed %d artifact(s), freed %s", len(pruned.Deleted), humanBytes(pruned.FreedBytes))
		}
		retentionSpan.SetAttributes(attribute.Int("backup.pruned", len(pruned.Deleted)))
		retentionSpan.End()
	}

	if res.Error != "" {
		return res, errors.New(res.Error)
	}
	return res, nil
}

func (a *Agent) dryRunStack(s StackPlan) Stack {
	dir := filepath.Join(a.VolumeRoot, s.Name)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return Stack{Stack: s.Name, OK: false, Reason: "not present on this node"}
	}
	// A dry run that promises an artifact the real run will refuse to write is
	// worse than no dry run: it reads as "this stack is covered". Check for one
	// regular file, which is exactly the condition the real run uses.
	if !hasRegularFile(dir, s.Volumes) {
		return Stack{
			Stack:  s.Name,
			OK:     true,
			Empty:  true,
			Detail: fmt.Sprintf("no files under %s — the volume is empty on this node", dir),
		}
	}
	return Stack{
		Stack:  s.Name,
		OK:     true,
		Detail: fmt.Sprintf("would archive %s → %s", dir, backups.ArtifactName(s.Name, a.Node, a.now())),
	}
}

// hasRegularFile reports whether dir (or, when volumes are named, any of those
// subtree) holds at least one regular file. It stops at the first one: a stack
// tree can be millions of entries, and the only question is empty or not.
func hasRegularFile(dir string, volumes []string) bool {
	roots := []string{dir}
	if len(volumes) > 0 {
		roots = nil
		for _, v := range volumes {
			roots = append(roots, filepath.Join(dir, v))
		}
	}
	found := errors.New("found")
	for _, root := range roots {
		err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable: not our answer to give
			}
			if d.Type().IsRegular() {
				return found
			}
			return nil
		})
		if errors.Is(err, found) {
			return true
		}
	}
	return false
}

// archiveStack writes one stack's artifact plus its sidecar manifest.
func (a *Agent) archiveStack(ctx context.Context, snapDir string, s StackPlan, at time.Time) Stack {
	out := Stack{Stack: s.Name}
	src := filepath.Join(snapDir, s.Name)
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		out.Reason = "not present in the snapshot (moved away or never deployed on this node)"
		return out
	}
	name := backups.ArtifactName(s.Name, a.Node, at)
	dst := filepath.Join(a.ArchiveDir, name)
	// member is the archive-relative base; addTree appends the path relative to
	// the stack's PARENT, so the stack name appears exactly once.
	files, bytes, sha, err := writeTarGz(ctx, src, Prefix, dst, s.Volumes)
	if err != nil {
		_ = os.Remove(dst)
		out.Reason = err.Error()
		return out
	}
	// A subtree with no regular files is not a backup of anything.
	//
	// This is the shape a moved volume leaves behind: the stack's directory
	// stays on the old node, emptied, and the hourly run kept writing a
	// "succeeded" artifact that held only directory entries. It restores zero
	// files, so an operator restoring it concludes the backup is broken — and
	// the real answer, that this node has not held that stack's data since it
	// moved, is nowhere in the record. Write no artifact, upload nothing, and
	// say so per stack instead of inventing a green run for it.
	if files == 0 {
		_ = os.Remove(dst)
		where := src
		if len(s.Volumes) > 0 {
			where = src + " (" + strings.Join(s.Volumes, ", ") + ")"
		}
		out.OK = true
		out.Empty = true
		out.Detail = fmt.Sprintf("no files under %s — the stack's volume is empty on this node", where)
		return out
	}
	out.Archive, out.Files, out.Bytes, out.SHA256 = name, files, bytes, sha
	out.OK = true
	// SizeBytes describes the artifact on disk (compressed), while Bytes is
	// the payload that went in. Conflating them makes an integrity check on
	// the archive compare a tarball against a database.
	size := bytes
	if st, serr := os.Stat(dst); serr == nil {
		size = st.Size()
	}

	engine, detail, verr := "", "", error(nil)
	verify := a.Verify
	if verify == nil {
		verify = VerifyArchive
	}
	if verify != nil {
		engine, detail, verr = verify(dst, s.Name)
	}
	m := backups.Manifest{
		Stack:      s.Name,
		Node:       a.Node,
		CreatedAt:  at.Unix(),
		Archive:    name,
		SizeBytes:  size,
		SHA256:     sha,
		VolumeRoot: a.VolumeRoot,
		Prefix:     Prefix,
		Files:      files,
		Bytes:      bytes,
		Snapshot:   backups.SnapshotFacts{Kind: a.Snapshot.Kind(), LV: a.snapLV},
		Verify:     backups.VerifyFacts{Verified: verr == nil, Engine: engine, Detail: detail},
	}
	if verr != nil {
		// The artifact stays on disk — a failed verification is a reason to
		// investigate, not to delete the only copy — but the run is NOT green.
		// "Succeeded" is a claim about restorability, not about file size.
		m.Verify.Error = verr.Error()
		out.Verified = false
		out.OK = false
		out.Reason = fmt.Sprintf("verify: %v", verr)
	} else {
		out.Verified = true
	}
	out.Engine, out.Detail = engine, detail
	if err := backups.WriteManifest(dst, m); err != nil {
		// The artifact is usable; the sidecar is what makes it auditable.
		out.OK = false
		out.Reason = fmt.Sprintf("manifest: %v", err)
	}
	return out
}

// writeTarGz writes src into dst as a gzip'd tar whose members are
// "<member>/<rel>". It returns file count, byte count and the archive's
// SHA-256.
func writeTarGz(ctx context.Context, src, member, dst string, only []string) (files int, n int64, sha string, err error) {
	f, err := os.Create(dst)
	if err != nil {
		return 0, 0, "", fmt.Errorf("create %s: %w", filepath.Base(dst), err)
	}
	// The successful path closes the file explicitly (its error is the one
	// that matters); this deferred close is the cleanup for every early
	// return, so a double close must not be reported as the run's error.
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil && !errors.Is(cerr, os.ErrClosed) {
			err = cerr
		}
	}()
	h := sha256.New()
	mw := io.MultiWriter(f, h)
	gz := gzip.NewWriter(mw)
	tw := tar.NewWriter(gz)

	roots := []string{src}
	if len(only) > 0 {
		roots = nil
		for _, v := range only {
			roots = append(roots, filepath.Join(src, v))
		}
	}
	// base is the stack's PARENT directory: relative paths are computed from
	// there, which is what puts "<stack>/<volume>/…" after the member prefix
	// exactly once. Computing it from each root instead duplicated the stack
	// name ("backup/data/<stack>/<stack>/…") and would have restored every app
	// one directory too deep.
	base := filepath.Dir(src)
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return files, n, "", err
		}
		c, b, werr := addTree(ctx, tw, root, base, member)
		files += c
		n += b
		if werr != nil {
			return files, n, "", werr
		}
	}
	if err := tw.Close(); err != nil {
		return files, n, "", fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return files, n, "", fmt.Errorf("close gzip: %w", err)
	}
	if err := f.Close(); err != nil {
		return files, n, "", fmt.Errorf("close archive: %w", err)
	}
	return files, n, hex.EncodeToString(h.Sum(nil)), nil
}

// addTree walks root and writes it under member, with each member name computed
// relative to base. base is the stack's parent, so a member reads
// "backup/data/<stack>/<volume>/file" — the same shape the offen archives use,
// which is what browse, restore, --volume anchoring and prune-to-snapshot all
// expect.
func addTree(ctx context.Context, tw *tar.Writer, root, base, member string) (files int, n int64, err error) {
	return files, n, filepath.Walk(root, func(p string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			return rerr
		}
		name := path.Join(member, filepath.ToSlash(rel))

		var link string
		if info.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		hdr, herr := tar.FileInfoHeader(info, link)
		if herr != nil {
			return herr
		}
		hdr.Name = name
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("header %s: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, oerr := os.Open(p)
		if oerr != nil {
			return oerr
		}
		defer file.Close()
		// archive/tar refuses to write past the size in the header, so a file
		// that grows mid-read fails the run instead of silently corrupting the
		// stream. That is the behaviour we want.
		written, cerr := io.Copy(tw, file)
		if cerr != nil {
			return fmt.Errorf("copy %s: %w", name, cerr)
		}
		files++
		n += written
		return nil
	})
}

// WritePlan and LoadPlan are the cached-plan pair the node uses so a run never
// blocks on the leader.
func WritePlan(p string, plan Plan) error {
	b, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	// The cache's directory is this package's to create: nothing else owns it, and
	// a fresh node has no /var/lib/pmcluster-backup yet. Without this the first run
	// on a new host logs "backup plan not published" and falls back to listing the
	// volume root - correct data, silently degraded behaviour.
	if dir := filepath.Dir(p); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// LoadPlan reads a cached plan.
func LoadPlan(p string) (Plan, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return Plan{}, err
	}
	var plan Plan
	if err := json.Unmarshal(b, &plan); err != nil {
		return Plan{}, fmt.Errorf("parse plan %s: %w", p, err)
	}
	return plan, nil
}

// WriteResult persists a run report so a failure to reach the leader can never
// lose the outcome. Files are kept newest-first by the caller's retention.
func WriteResult(dir string, res Result) (string, error) {
	if dir == "" {
		return "", nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, fmt.Sprintf("run-%d-%s.json", res.Started, sanitise(res.Node)))
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		return "", err
	}
	return p, nil
}

func sanitise(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s)
}

// humanBytes formats a byte count for a log line.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// pruneLocalToNewestOfStack removes this node's older artifacts of one stack,
// keeping the newest (the one just written) and its sidecar.
//
// The archive dir is shared with other nodes' artifacts and with the
// control-plane tarballs, so it filters by parseable (node, stack) rather than
// by prefix — a name that does not parse is somebody else's and is left alone.
func (a *Agent) pruneLocalToNewestOfStack(stack, keepArchive string) (int, error) {
	entries, err := os.ReadDir(a.ArchiveDir)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == keepArchive || name == keepArchive+".json" {
			continue
		}
		// Sidecars are removed with their archive; counting them separately
		// would report two removals per artifact.
		if strings.HasSuffix(name, ".json") {
			continue
		}
		art, ok := backups.ParseArtifact(name)
		if !ok || art.Node != a.Node || art.Stack != stack {
			continue
		}
		// The sidecar goes with its archive, always.
		full := filepath.Join(a.ArchiveDir, name)
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			return removed, fmt.Errorf("remove %s: %w", name, err)
		}
		if !strings.HasSuffix(name, ".json") {
			_ = os.Remove(full + ".json")
		}
		removed++
	}
	return removed, nil
}
