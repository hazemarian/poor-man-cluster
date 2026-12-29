package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/services"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// Crash-loop quarantine.
//
// Swarm's restart_policy (5 attempts inside a 10m window for app services —
// see the compose writer) bounds a crash-looping container, and a failing
// rollout now rolls back natively (update_config failure_action: rollback).
// What neither covers is a task that is recreated without ever starting (an
// unpullable image, a missing volume dir): those come back as Rejected every
// ~5s and never count against restart_policy. One forgotten stack doing that
// for hours is what took a 2-core node (and its pinned database) down.
//
// The detector counts the service's task history inside a sliding window. When
// a long-running app service has been recreated at least ChurnTaskThreshold
// times in ChurnWindow while under-replicated, the loop scales THAT service to
// 0, records the original replica count, and marks it error in the health
// snapshot (so the stack badge turns red and the operator has a name). It
// never touches the stack or the other services.
//
// The quarantine clears itself on the next deploy: a new revision (the
// operator's fix) scales the service back to the replica count recorded here,
// and a service that is already back at desired replicas just drops the record.

const (
	// QuarantineSettingKey is the cluster_settings key holding the JSON map of
	// quarantined services (mirrored like every other cluster setting).
	QuarantineSettingKey = "quarantined_services"
	// ChurnWindow is the sliding window task-run timestamps are counted over.
	ChurnWindow = 10 * time.Minute
	// ChurnTaskThreshold is the number of task runs inside ChurnWindow that
	// marks a service as crash-looping (a service restarting at Swarm's 5s
	// default delay produces ~120; a normal rolling update produces 2-3).
	ChurnTaskThreshold = 10
)

// QuarantineRecord is one quarantined service.
type QuarantineRecord struct {
	Stack    string `json:"stack"`
	Service  string `json:"service"`
	FullName string `json:"full_name"`
	// Replicas is the desired replica count before quarantine, restored on
	// resume.
	Replicas uint64 `json:"replicas"`
	// Revision is the stack revision current when the service was quarantined.
	// A different CurrentRevision clears the record: the operator deployed a fix.
	Revision int64  `json:"revision"`
	At       int64  `json:"at"`
	Reason   string `json:"reason"`
}

func (r *Reconciler) loadQuarantine(ctx context.Context) map[string]QuarantineRecord {
	out := map[string]QuarantineRecord{}
	raw := r.Store.SettingDefault(ctx, QuarantineSettingKey, "")
	if raw == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		r.Log.Warn().Err(err).Str("key", QuarantineSettingKey).Msg("quarantine — unreadable state; starting empty")
		return map[string]QuarantineRecord{}
	}
	return out
}

func (r *Reconciler) saveQuarantine(ctx context.Context, q map[string]QuarantineRecord) error {
	if len(q) == 0 {
		return r.Store.SetSetting(ctx, QuarantineSettingKey, "")
	}
	b, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return r.Store.SetSetting(ctx, QuarantineSettingKey, string(b))
}

// guardCrashLoops runs one quarantine pass over the stacks: resume records
// whose stack moved to a new revision (or whose service is already back), then
// detect and quarantine newly crash-looping services.
func (r *Reconciler) guardCrashLoops(ctx context.Context, stacks []*store.Stack, log zerolog.Logger) {
	if r.Store == nil || r.Services == nil || r.Docker == nil {
		return
	}
	q := r.loadQuarantine(ctx)
	changed := false
	now := time.Now()
	cutoff := now.Add(-ChurnWindow).Unix()

	for _, st := range stacks {
		svcs, err := r.Services.List(ctx, st.Name)
		if err != nil {
			log.Debug().Err(err).Str("stack", st.Name).Msg("quarantine — service list failed; skipped")
			continue
		}
		live := make(map[string]services.ServiceSummary, len(svcs))
		for _, s := range svcs {
			live[s.Name] = s
		}

		// Resume: a new stack revision is the operator's fix, and a service
		// already back at desired replicas was restored by hand or by a deploy.
		for name, rec := range q {
			if rec.Stack != st.Name {
				continue
			}
			if svc, ok := live[rec.FullName]; ok && svc.Desired > 0 {
				log.Info().Str("stack", rec.Stack).Str("service", rec.FullName).
					Msg("quarantine — cleared (service is back at desired replicas)")
				delete(q, name)
				changed = true
				continue
			}
			if st.CurrentRevision == rec.Revision {
				continue
			}
			if err := r.Docker.ScaleService(ctx, rec.FullName, rec.Replicas); err != nil {
				log.Error().Err(err).Str("stack", rec.Stack).Str("service", rec.FullName).
					Uint64("replicas", rec.Replicas).
					Msg("quarantine — resume failed; will retry next pass")
				continue
			}
			log.Info().Str("stack", rec.Stack).Str("service", rec.FullName).
				Uint64("replicas", rec.Replicas).Int64("revision", st.CurrentRevision).
				Msg("quarantine — resumed after a new revision")
			delete(q, name)
			changed = true
		}

		for _, s := range svcs {
			if s.Platform || s.RunOnce || s.Mode == "global" {
				continue
			}
			if s.Desired == 0 || s.Replicas >= s.Desired {
				continue
			}
			if _, already := q[s.Name]; already {
				continue
			}
			short := strings.TrimPrefix(s.Name, st.Name+"_")
			tasks, err := r.Services.Tasks(ctx, st.Name, short)
			if err != nil {
				log.Debug().Err(err).Str("service", s.Name).Msg("quarantine — task history failed; skipped")
				continue
			}
			churn := 0
			for _, t := range tasks {
				if t.StartedAt >= cutoff {
					churn++
				}
			}
			if churn < ChurnTaskThreshold {
				continue
			}
			if err := r.Docker.ScaleService(ctx, s.Name, 0); err != nil {
				log.Error().Err(err).Str("stack", st.Name).Str("service", s.Name).
					Msg("quarantine — scale to 0 failed")
				continue
			}
			q[s.Name] = QuarantineRecord{
				Stack:    st.Name,
				Service:  short,
				FullName: s.Name,
				Replicas: s.Desired,
				Revision: st.CurrentRevision,
				At:       now.Unix(),
				Reason:   fmt.Sprintf("%d task runs in %s", churn, ChurnWindow),
			}
			changed = true
			log.Warn().Str("stack", st.Name).Str("service", s.Name).
				Int("task_runs", churn).Dur("window", ChurnWindow).Uint64("replicas", s.Desired).
				Msg("quarantine — crash-loop detected: service scaled to 0 (auto-resumes on the next deploy/revision)")
		}
	}

	if changed {
		if err := r.saveQuarantine(ctx, q); err != nil {
			log.Error().Err(err).Msg("quarantine — persist state failed")
		}
	}
}
