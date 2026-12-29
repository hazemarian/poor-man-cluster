// Package stackdrift is the shared drift detector for pmcluster stacks. It
// compares the live Swarm against a freshly rendered compose so a Swarm-side
// change that the stored rendered hash cannot see is still caught and
// re-applied: every service carries a per-service spec-hash container label,
// and the control loop always checks each live service's label against the
// fresh render.
package stackdrift

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
)

// ContentHash returns the lowercase hex sha256 (64 chars) of data. It MUST
// stay byte-identical to store.ConfigHash so the hashes the store records and
// the labels stamped on services remain directly comparable (the store is not
// imported here to avoid an import cycle; check_test.go asserts the equality).
func ContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ReasonRolledBack is InSync's reason when a live service's last rollout was
// rolled back by Swarm (update_config failure_action: rollback). The live spec
// is the PREVIOUS working version, so its spec_hash label will never match the
// render that failed — re-applying that render again would just roll out, fail
// and roll back forever. Callers must not treat this as ordinary drift.
const ReasonRolledBack = "rollout rolled back"

// InSync reports whether the live Swarm matches the freshly rendered compose
// (platform or app stack). It is the drift detector the stored rendered hash
// cannot provide: the DB hash records what pmcluster last INTENDED to deploy,
// so a Swarm-side change (a manual `docker service update`, a half-applied
// deploy, an upgrade that skipped one service) leaves the store reporting
// "nothing to redeploy" forever (a control-plane backup once ran for weeks
// without its offsite/WebDAV destination for exactly this reason).
//
// Two independent signals are checked:
//   - every service the render expects is present in the stack (detects a
//     missing or renamed service), and
//   - a service whose CONTAINER io.pmcluster.spec_hash label differs from the
//     freshly rendered compose's per-service hash was deployed from a
//     DIFFERENT rendered definition (detects a half-applied deploy, a skipped
//     service, an older binary) — the exact class of drift that let that
//     backup run without its offsite destination.
//
// Label drift is reported under two rules:
//   - PARTIAL: some (but not all) services carry the label. The deploy was
//     cut off mid-flight (e.g. the daemon restarted during an install), so it
//     is drift and must be re-applied.
//   - ALL-UNLABELLED: when the fresh compose carries per-service hashes but
//     NO live service carries one. At these call sites InSync is only
//     consulted after the stored rendered hash already matches the fresh
//     render — meaning a labelled render was supposedly applied. Zero labelled
//     live services proves it was NOT actually applied (a failed deploy that
//     left the store's hash stale), so it is drift and must be re-applied.
//     This intentionally supersedes the old rationale ("the stack
//     predates the label"), which only held when the label was first
//     introduced, not when a labelled render was the recorded truth.
//
// A render with no spec-hash label predates the feature, so only the service
// set is compared and no label rule applies.
//
// Extra live services the render no longer produces are deliberately ignored —
// `docker stack deploy` cannot remove them, so flagging them would redeploy
// forever. This also cannot see a hand-edited env on a live service (a manual
// service update does not change labels); it detects SWARM-vs-RENDER drift,
// not render-internal tampering.
//
// A nil client is treated as "in sync" so store-only callers never
// force-redeploy. Any error is returned so the caller can decide to
// assume-in-sync (avoiding a redeploy loop).
func InSync(ctx context.Context, d runtime.Client, stack string, freshCompose []byte) (bool, string, error) {
	if d == nil {
		return true, "", nil
	}
	want, err := composeServiceSpecHashes(freshCompose)
	if err != nil {
		return false, "", err
	}
	services, err := d.ServiceList(ctx)
	if err != nil {
		return false, "", err
	}
	live := map[string]map[string]string{}
	for _, svc := range services {
		if svc.Stack != stack {
			continue
		}
		// A service whose last rollout was rolled back by Swarm (failure_action:
		// rollback) runs the previous spec on purpose. Its spec_hash label
		// cannot match this render; reporting ordinary drift would make the
		// control loop re-apply the failing render forever.
		if strings.Contains(strings.ToLower(svc.UpdateState), "rollback") {
			return false, ReasonRolledBack, nil
		}
		live[strings.TrimPrefix(svc.Name, stack+"_")] = svc.ContainerLabels
	}
	if len(live) == 0 {
		return false, "absent from the swarm", nil
	}
	// Only services the render WANTS are checked. A live service the render no
	// longer produces is ignored on purpose: `docker stack deploy` cannot
	// remove a service absent from the compose (no --prune), so flagging it
	// would re-deploy on every update forever.
	labeled, unlabeled := 0, 0
	wantAnyHash := false
	for name, wantHash := range want {
		gotLabels, ok := live[name]
		if !ok {
			return false, "a required service is missing", nil
		}
		if wantHash == "" {
			continue // render predates the label: only the service set is compared
		}
		wantAnyHash = true
		got := ""
		if gotLabels != nil {
			got = gotLabels[runtime.SpecHashLabel]
		}
		switch {
		case got == "":
			unlabeled++
		case got != wantHash:
			return false, "drifted from the rendered compose", nil
		default:
			labeled++
		}
	}
	// A stack where only SOME services carry the label is a PARTIALLY APPLIED
	// deploy — the deploy was cut off (interrupted mid `stack deploy`, e.g. the
	// daemon restarted during an install) or a service was created by hand — so
	// treat it as drift and re-apply.
	if labeled > 0 && unlabeled > 0 {
		return false, "some services are missing the spec-hash label (partial deploy)", nil
	}
	// A stack where NONE carry the label while the fresh render REQUIRES one
	// proves the labelled render was never actually applied (a failed deploy
	// that left the stored hash matching). This only runs when the render has
	// a label — a render with no label predates the feature and is left in sync.
	if labeled == 0 && wantAnyHash {
		return false, "no live service carries the spec-hash label (the labelled render was not applied)", nil
	}
	return true, "", nil
}

// composeServiceSpecHashes parses a rendered compose file and returns each
// service's io.pmcluster.spec_hash container label ("" when the render
// predates the label, in which case only the service set is compared).
func composeServiceSpecHashes(composeYAML []byte) (map[string]string, error) {
	var doc struct {
		Services map[string]struct {
			Labels map[string]string `json:"labels"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal(composeYAML, &doc); err != nil {
		return nil, fmt.Errorf("parse rendered compose: %w", err)
	}
	out := make(map[string]string, len(doc.Services))
	for n, svc := range doc.Services {
		out[n] = svc.Labels[runtime.SpecHashLabel]
	}
	return out, nil
}
