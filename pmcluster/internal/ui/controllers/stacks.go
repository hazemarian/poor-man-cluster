package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/pmapi"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/ui/views"
)

// Stacks lists stacks, inspects one stack, and performs the stack-level writes
// the console offers (redeploy, roll back, delete).
//
// Three answers are kept apart everywhere in here: a value we read, "unknown"
// (the API did not answer), and "empty" (the API answered with nothing). The
// v1 page collapsed the first two into an empty table, which is why Known,
// ServicesKnown and the ErrKey fields exist.
//
// Every handler answers with the whole index, inspector included, and no
// handler pushes the POST URL into history: the operator keeps the list and
// the open stack across an action, and a refresh lands on /stacks/{name}.
type Stacks struct{ *Controller }

// stackInfo identifies a stack in the table and in the inspector.
type stackInfo struct {
	Name            string
	CurrentRevision int64
	RepoURL         string
	CreatedAt       int64
	UpdatedAt       int64
	SourceFile      string
	// LastErrors is the deploy/apply outcome history (newest first) surfaced
	// from the stack record — fire-and-forget deploys apply in the background
	// so failures appear here instead of in the response.
	LastErrors []pmapi.StackError
	// LastError is the newest FAILED outcome's message ("" when the latest
	// apply succeeded) — what the banner and list pill display.
	LastError string
	// Failover is the open storage-failover marker (nil when the stack has not
	// been failed over, or the marker was acknowledged/cleared). Drives the
	// failover warning banner on the detail page.
	Failover *pmapi.StackFailover
}

// stackRow is one line of the stacks table. The replica counts come from the
// swarm (GET /api/services), never from the stack record: a stack whose
// services were removed by hand still has a revision but runs nothing.
type stackRow struct {
	stackInfo
	Services int
	Running  int64
	Desired  int64
}

// State classifies a row by whether the swarm runs what the stack asks for.
// Callers must check ServicesKnown first: an unread service list is not the
// same answer as zero services.
func (r stackRow) State() string {
	switch {
	case r.Services == 0:
		return "none"
	case r.Desired == 0:
		return "running"
	case r.Running >= r.Desired:
		return "running"
	default:
		return "degraded"
	}
}

// stackData is the stacks index plus the optional open inspector.
type stackData struct {
	Stacks []stackRow

	// Count is the number of rows shown, Total the number that exist: a
	// filtered view must not claim the cluster has fewer stacks than it has.
	Count         int
	Total         int
	RepoCount     int
	TotalServices int
	TotalRunning  int64
	TotalDesired  int64
	LastUpdated   int64

	// Query is the operator's filter, Filtered whether it is in force.
	Query    string
	Filtered bool

	// Known is false when ListStacks failed; ServicesKnown is false when the
	// swarm was not read, so every replica cell stays "unavailable".
	Known         bool
	ServicesKnown bool

	ErrKey string
	ErrRaw string

	MsgKey  string
	MsgArg0 string
	MsgArg1 string
	MsgArg2 string
}

// stackDetail is one stack's read-only detail: what the inspector shows.
type stackDetail struct {
	Stack      stackInfo
	Revisions  []revRow
	LastBackup *backupInfo
}

// revRow is one entry of the revision history.
type revRow struct {
	Revision  int64
	CreatedAt int64
	Current   bool
	// Error is this deployment execution's outcome (joined from the stack's
	// error history by revision): "" = applied cleanly, else the failure.
	Error string
	// Attempts counts identical consecutive retries collapsed into Error (1 for
	// older rows), FailedAt is when the last one happened. Together they let the
	// page say "failed at 23:06, 7 attempts" instead of listing twenty identical
	// failures as if they were twenty deploys.
	Attempts int
	FailedAt int64
}

// backupInfo is the last backup of a stack, with the pill tone resolved here
// so the template carries no status vocabulary.
type backupInfo struct {
	Status       string
	Tone         string
	StartedAt    int64
	FinishedAt   int64
	Revision     int64
	ErrorMessage string
}

// stackDetailData is the standalone stack page: what it is, its services with
// replica health, its last backup and its revisions. It carries the stack name
// even when the read failed, so the failed state can still say which stack it
// is about.
type stackDetailData struct {
	Name   string
	Detail *stackDetail

	// Badge is the public status-badge markdown for this stack (ready to
	// paste into a GitHub README). Empty when the console has no cluster
	// domain configured (no PMCLUSTER_DOMAIN).
	Badge string

	// BadgeServices is the combined status-badge markdown: stack main health
	// followed by one segment per service.
	BadgeServices string

	// Services are this stack's swarm services with replica health, read from
	// the daemon's service list. ServicesKnown separates "the read failed"
	// from "the stack has no services".
	Services      []serviceRow
	ServicesKnown bool

	// MoveTargets are the nodes a move can go to. Empty when the node list could
	// not be read; the page then asks for a hostname instead.
	MoveTargets []string

	ErrKey  string
	ErrRaw  string
	MsgKey  string
	MsgArg0 string
	MsgArg1 string
	MsgArg2 string
}

// revisionData is one revision's manifests, rendered in the modal.
type revisionData struct {
	Stack    string
	Revision int64
	Created  int64
	Source   string
	Rendered string
	// Error is this deployment execution's outcome ("" = applied cleanly).
	Error string

	ErrKey string
	ErrRaw string
	// Steps are the pipeline stages the daemon recorded for this revision. A
	// revision written before step recording carries none, and the page then
	// names the canonical stages rather than drawing an empty row.
	Steps []string
}

// List renders the stacks table.
func (c Stacks) List(g *gin.Context) {
	d := c.stacksData(g.Request.Context(), g.Query("q"))
	c.renderIndex(g, d)
}

// Show serves /stacks/{name} as its own page: the stack's info, its services
// with replica health, its last backup and its revision history.
func (c Stacks) Show(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")
	d := c.loadStack(ctx, name)
	c.Views.Fragment(g, "stack", d)
}

// Remove deletes a stack and re-renders the list it was deleted from. When the
// delete fails the stack is still there, so the stack page is re-rendered
// instead of bouncing the operator to a list that still contains it.
func (c Stacks) Remove(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")

	msgKey, msgArg, errKey, errRaw := "", "", "", ""
	if _, _, configured := c.loadParams(ctx); !configured {
		errKey = "err.api_not_configured"
	} else if err := c.API.DeleteStack(ctx, name); err != nil {
		errKey, errRaw = "err.stack_remove", err.Error()
	} else {
		msgKey, msgArg = "stacks.msg_removed", name
	}

	if errKey != "" {
		// The delete failed, so the stack is still there: leave the operator
		// on the page he acted from.
		d := c.loadStack(ctx, name)
		d.ErrKey, d.ErrRaw = errKey, errRaw
		c.Views.Fragment(g, "stack", d)
		return
	}

	// The table is re-read either way: after a delete the row must be gone.
	d := c.stacksData(ctx, g.Query("q"))
	d.MsgKey, d.MsgArg0 = msgKey, msgArg
	c.renderIndex(g, d)
}

// Sync (re)deploys a stack from its newest stored manifest.
func (c Stacks) Sync(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")
	d := c.loadStack(ctx, name)

	if _, _, configured := c.loadParams(ctx); !configured {
		d.ErrKey = "err.api_not_configured"
	} else if res, err := c.API.SyncStack(ctx, name); err != nil {
		d.ErrKey, d.ErrRaw = "err.stack_sync", err.Error()
	} else if res != nil && res.Changed {
		d.MsgKey, d.MsgArg0 = "stack.msg_synced", name
		d.MsgArg1 = strconv.FormatInt(res.Revision, 10)
	} else {
		d.MsgKey, d.MsgArg0 = "stack.msg_synced_same", name
	}
	c.Views.Fragment(g, "stack", d)
}

// Move relocates a stateful stack's storage to another node (backup →
// restore → pin → new revision). The target node hostname comes from the
// form field "target"; the stack detail page offers this action for stateful
// stacks.
func (c Stacks) Move(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")
	d := c.loadStack(ctx, name)

	target := strings.TrimSpace(g.PostForm("target"))
	switch {
	case target == "":
		d.ErrKey = "stack.err_move_target"
	case func() bool { _, _, ok := c.loadParams(ctx); return !ok }():
		d.ErrKey = "err.api_not_configured"
	default:
		if err := c.API.MoveStack(ctx, name, target); err != nil {
			d.ErrKey, d.ErrRaw = "err.stack_move", err.Error()
		} else {
			d.MsgKey = "stack.msg_moved"
			d.MsgArg0 = name
			d.MsgArg1 = target
		}
	}
	c.Views.Fragment(g, "stack", d)
}

// AckFailover acknowledges an open storage-failover marker: the operator
// accepts the stack now runs on the failover target and the banner/badge
// return to normal health (no move-back).
func (c Stacks) AckFailover(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")
	d := c.loadStack(ctx, name)

	if _, _, ok := c.loadParams(ctx); !ok {
		d.ErrKey = "err.api_not_configured"
	} else if err := c.API.AckStackFailover(ctx, name); err != nil {
		d.ErrKey, d.ErrRaw = "err.stack_ack", err.Error()
	} else {
		d.MsgKey = "stack.msg_acknowledged"
		d.MsgArg0 = name
	}
	c.Views.Fragment(g, "stack", d)
}

// Rollback redeploys a stack from an older revision's manifest. The API writes
// the result as a new revision, so the message reports both numbers rather
// than implying the old revision is live again.
func (c Stacks) Rollback(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")
	d := c.loadStack(ctx, name)

	rev, err := strconv.ParseInt(strings.TrimSpace(g.PostForm("revision")), 10, 64)
	switch {
	case err != nil || rev <= 0:
		d.ErrKey = "stack.err_bad_revision"
	case func() bool { _, _, ok := c.loadParams(ctx); return !ok }():
		d.ErrKey = "err.api_not_configured"
	default:
		res, err := c.API.Rollback(ctx, name, rev)
		if err != nil {
			d.ErrKey, d.ErrRaw = "err.stack_rollback", err.Error()
		} else {
			to, now := rev, rev
			if res != nil {
				to, now = res.RolledBackTo, res.NewRevision
			}
			d.MsgKey = "stack.msg_rolled_back"
			d.MsgArg0 = name
			d.MsgArg1 = strconv.FormatInt(to, 10)
			d.MsgArg2 = strconv.FormatInt(now, 10)
		}
	}
	c.Views.Fragment(g, "stack", d)
}

// ShowRevision renders one revision's source and rendered manifests. It is
// loaded into the modal body, and is also reachable standalone at
// /stacks/{name}/revisions/{rev}.
func (c Stacks) ShowRevision(g *gin.Context) {
	ctx := g.Request.Context()
	name := g.Param("name")
	d := revisionData{Stack: name}

	if _, _, configured := c.loadParams(ctx); !configured {
		d.ErrKey = "err.api_not_configured"
		c.Views.Fragment(g, "revision", d)
		return
	}

	rev, err := strconv.ParseInt(strings.TrimSpace(g.Param("rev")), 10, 64)
	if err != nil || rev <= 0 {
		d.ErrKey = "revision.err_number"
		c.Views.Fragment(g, "revision", d)
		return
	}
	d.Revision = rev

	rv, err := c.API.Revision(ctx, name, rev)
	if err != nil {
		d.ErrKey, d.ErrRaw = "err.revision", err.Error()
		c.Views.Fragment(g, "revision", d)
		return
	}
	d.Stack, d.Revision = rv.Stack, rv.Revision
	d.Created = rv.CreatedAt
	d.Source, d.Rendered = rv.SourceYAML, rv.RenderedYAML
	d.Error = rv.Error
	d.Steps = revisionSteps(g, rv.Payload)
	c.Views.Fragment(g, "revision", d)
}

// canonicalPipelineKeys are the deploy stages the daemon always runs, in order.
// They are dictionary keys because they are UI copy: the names a recorded
// revision carries are raw pipeline data and are printed as they are.
var canonicalPipelineKeys = []string{
	"deploy.step_parse", "deploy.step_interp", "deploy.step_translate",
	"deploy.step_record", "deploy.step_apply",
}

// revisionSteps reads the stage names a revision recorded (the stored payload
// is {"payload":{…},"steps":[…]}). Legacy payloads carry no steps and fall back
// to the canonical stage names, translated for the request's language.
func revisionSteps(g *gin.Context, payload string) []string {
	var env struct {
		Steps []string `json:"steps"`
	}
	if err := json.Unmarshal([]byte(payload), &env); err == nil && len(env.Steps) > 0 {
		return env.Steps
	}
	l := views.Localize(g)
	out := make([]string, 0, len(canonicalPipelineKeys))
	for _, k := range canonicalPipelineKeys {
		out = append(out, l.T(k))
	}
	return out
}

// renderIndex draws the stacks page.
func (c Stacks) renderIndex(g *gin.Context, d stackData) {
	c.Views.Fragment(g, "stacks", d)
}

// stacksData builds the index: the stack list, the swarm's replica counts, and
// the optional name/revision/repository filter.
func (c Stacks) stacksData(ctx context.Context, q string) stackData {
	q = strings.TrimSpace(q)
	d := stackData{Query: q, Filtered: q != ""}

	if _, _, configured := c.loadParams(ctx); !configured {
		d.ErrKey = "err.api_not_configured"
		return d
	}

	// The stack list and the swarm service list are independent reads, and both
	// are needed before a replica cell can be drawn. Serially they cost two
	// round trips (measured 0.5-0.65s against a live cluster); together, one.
	var (
		stacks    []pmapi.Stack
		stacksErr error
		svcs      []pmapi.Service
		svcsErr   error
	)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); stacks, stacksErr = c.API.ListStacks(ctx) }()
	go func() { defer wg.Done(); svcs, svcsErr = c.API.ListServices(ctx, "") }()
	wg.Wait()

	if stacksErr != nil {
		d.ErrKey, d.ErrRaw = "err.stacks", stacksErr.Error()
		return d
	}
	d.Known = true

	rows := make([]stackRow, 0, len(stacks))
	for _, s := range stacks {
		rows = append(rows, stackRow{stackInfo: stackInfo{
			Name:            s.Name,
			CurrentRevision: s.CurrentRevision,
			RepoURL:         s.RepoURL,
			SourceFile:      s.SourceFile,
			LastErrors:      s.LastError,
			LastError:       newestStackError(s.LastError, s.CurrentRevision),
			CreatedAt:       s.CreatedAt,
			UpdatedAt:       s.UpdatedAt,
		}})
	}
	byName := make(map[string]*stackRow, len(rows))
	for i := range rows {
		byName[rows[i].Name] = &rows[i]
		if rows[i].RepoURL != "" {
			d.RepoCount++
		}
		if rows[i].UpdatedAt > d.LastUpdated {
			d.LastUpdated = rows[i].UpdatedAt
		}
	}

	// One request covers every stack. If it fails the replica cells stay
	// "unavailable" instead of claiming 0/0.
	if svcsErr == nil {
		d.ServicesKnown = true
		for _, s := range svcs {
			// Platform services are not customer stacks: they never contribute to
			// the stacks index counts (a stack's replica health, the totals).
			if s.Platform {
				continue
			}
			d.TotalServices++
			if r, ok := byName[s.Stack]; ok {
				r.Services++
			}
			// A completed one-shot job (run_once, 0 running of 1 desired)
			// is a finished migration — it must not drag the stack state
			// to "degraded". Count the service, skip its desired/running.
			if s.RunOnce && s.Desired > 0 && s.Replicas == 0 {
				continue
			}
			d.TotalRunning += int64(s.Replicas)
			d.TotalDesired += int64(s.Desired)
			if r, ok := byName[s.Stack]; ok {
				r.Running += int64(s.Replicas)
				r.Desired += int64(s.Desired)
			}
		}
	}

	d.Total = len(rows)
	if !d.Filtered {
		d.Stacks = rows
		d.Count = len(rows)
		return d
	}

	needle := strings.ToLower(d.Query)
	for _, r := range rows {
		// The revision column is a prefix match, so "1" finds 1, 10 and 12.
		if strings.Contains(strings.ToLower(r.Name), needle) ||
			strings.Contains(strings.ToLower(r.RepoURL), needle) ||
			strings.HasPrefix(strconv.FormatInt(r.CurrentRevision, 10), needle) {
			d.Stacks = append(d.Stacks, r)
		}
	}
	d.Count = len(d.Stacks)
	return d
}

// loadStack reads one stack's revisions, its last backup, and its services
// (with replica health) for the stack page.
func (c Stacks) loadStack(ctx context.Context, name string) stackDetailData {
	d := stackDetailData{Name: name}

	if c.Domain != "" {
		d.Badge = fmt.Sprintf("![%s status](https://pmcluster.%s/api/public/badge/%s)", name, c.Domain, name)
		d.BadgeServices = fmt.Sprintf("![%s services](https://pmcluster.%s/api/public/badge/%s/services)", name, c.Domain, name)
	}

	if _, _, configured := c.loadParams(ctx); !configured {
		d.ErrKey = "err.api_not_configured"
		return d
	}

	det, err := c.API.Stack(ctx, name)
	if err != nil {
		d.ErrKey, d.ErrRaw = "err.stack", err.Error()
		return d
	}

	sd := &stackDetail{Stack: stackInfo{
		Name:            det.Stack.Name,
		CurrentRevision: det.Stack.CurrentRevision,
		RepoURL:         det.Stack.RepoURL,
		SourceFile:      det.Stack.SourceFile,
		LastErrors:      det.Stack.LastError,
		LastError:       newestStackError(det.Stack.LastError, det.Stack.CurrentRevision),
		Failover:        det.Stack.Failover,
		CreatedAt:       det.Stack.CreatedAt,
		UpdatedAt:       det.Stack.UpdatedAt,
	}}
	if sd.Stack.Name == "" {
		sd.Stack.Name = name
	}
	sd.Revisions = revisionRows(det)
	if b := det.LastBackup; b != nil {
		sd.LastBackup = &backupInfo{
			Status:       b.Status,
			Tone:         backupTone(b.Status),
			StartedAt:    b.StartedAt,
			FinishedAt:   b.FinishedAt,
			Revision:     b.Revision,
			ErrorMessage: b.ErrorMessage,
		}
	}
	d.Detail = sd

	var nodes []pmapi.Node
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); nodes, _ = c.API.Nodes(ctx) }()

	// The stack's services, straight from the swarm. A read failure is not a
	// page error: the detail above still stands, so the services panel renders
	// as unknown instead of claiming an empty stack.
	if svcs, err := c.API.ListServices(ctx, name); err == nil {
		d.ServicesKnown = true
		for _, s := range svcs {
			// A stack page stays app-focused: platform services (edge/traefik/
			// observability/backup/sso) belong to the platform surface, not here.
			if s.Platform {
				continue
			}
			d.Services = append(d.Services, newServiceRow(s))
		}
		// A stack can deploy "successfully" and still have no containers: the
		// swarm apply runs after the revision is recorded, so an unpullable image
		// or a bad command shows up as a rejected task, not as a deploy error.
		// Without this the page reads 0/1 and nothing else.
		d.Services = c.attachTaskErrors(ctx, d.Services)
	}
	wg.Wait()
	d.MoveTargets = moveTargets(nodes, d.Services)
	return d
}

// moveTargets lists the nodes the daemon would accept: ready and active, and not
// the one node the stack is already pinned to.
func moveTargets(nodes []pmapi.Node, svcs []serviceRow) []string {
	pins := map[string]bool{}
	for _, s := range svcs {
		if s.Node != "" {
			pins[s.Node] = true
		}
	}
	var out []string
	for _, n := range nodes {
		if n.Status != "ready" || n.Availability != "active" || (len(pins) == 1 && pins[n.Hostname]) {
			continue
		}
		out = append(out, n.Hostname)
	}
	return out
}

// backupTone maps the statuses the daemon reports onto the pill tones that
// exist in the stylesheet. The status word itself is rendered verbatim: it is
// the daemon's own vocabulary, not console copy.
func backupTone(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "succeeded", "success", "completed", "done", "ok":
		return "good"
	case "failed", "error":
		return "bad"
	case "running", "started", "pending", "queued", "in_progress":
		return "warn"
	default:
		return "plain"
	}
}

// ShowBackups answers the per-stack backups route. The backups page and its
// fragment belong to the backups worker, and this controller must not build
// another page's model or reach into its helpers: the route hands the operator
// to the backups page, which owns listing and filtering them.
func (c Stacks) ShowBackups(g *gin.Context) {
	g.Redirect(http.StatusFound, WebBase+"/backups")
}

// revisionRows maps the daemon's revision list into what the page renders, filling
// in the fields older daemons do not send: Attempts defaults to 1 when a failure
// carries no count, and FailedAt falls back to the revision's own timestamp.
func revisionRows(det *pmapi.StackDetail) []revRow {
	if det == nil {
		return nil
	}
	out := make([]revRow, 0, len(det.Revisions))
	for _, r := range det.Revisions {
		attempts := r.Attempts
		if attempts == 0 && r.Error != "" {
			attempts = 1
		}
		failedAt := r.FailedAt
		if failedAt == 0 {
			failedAt = r.CreatedAt
		}
		out = append(out, revRow{
			Revision:  r.Revision,
			CreatedAt: r.CreatedAt,
			Current:   r.Revision == det.Stack.CurrentRevision,
			Error:     r.Error,
			Attempts:  attempts,
			FailedAt:  failedAt,
		})
	}
	return out
}

// newestStackError returns the newest FAILED outcome's message for the
// CURRENT revision, "" when the latest apply succeeded (only failures are
// recorded, so a clean latest deploy has no history entry and clears the
// banner). Older failures stay in the full history for the detail panel.
func newestStackError(errors []pmapi.StackError, currentRevision int64) string {
	for _, e := range errors {
		if e.Error != "" {
			if e.Revision == currentRevision {
				return e.Error
			}
			// The newest failure is for an older revision — the latest
			// deploy succeeded, so the banner stays clear.
			return ""
		}
	}
	return ""
}
