// Package runners — volume preparation.
//
// pmcluster renders a stack's volumes as local-driver BINDS: the device is a host
// path (<volume_root>/<app>/<volume>), so Docker will not create it the way it
// creates a plain named volume. Something has to create it, on the node that will
// mount it.
//
// Until this file existed, two mechanisms tried. The deploy path created the
// directories on the machine running the daemon, and every node ran a repair sweep
// that created them for services LABELLED to itself, filtered to paths inside its
// own volume root. That works only while the daemon and the pinned node are the
// same machine, and only for paths under the node's own root — so a service pinned
// elsewhere is rejected at mount and repaired a tick later, and a volume root that
// is not identical on every node is never repaired at all.
//
// Now the leader reads the live swarm spec, works out which host directories each
// node must have, and puts that list in the assignment the node already polls for
// its runner decision. The node creates what is missing. No privileged task, no
// second API surface, no guessing from a root filter.
package runners

import (
	"context"
	"os"
	"path/filepath"
	"sort"

	"github.com/rs/zerolog"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
)

// VolumeMountRef is one mount of one placed service, reduced to what matters here:
// where its data lives on the host. Device is filled for a pmcluster volume (whose
// mount source is only the volume name); Source is the host path for a raw bind.
type VolumeMountRef struct {
	Type   string
	Source string
	Device string
}

// HostPath is the host directory this mount needs, or "" when it needs none.
func (m VolumeMountRef) HostPath() string {
	switch m.Type {
	case "bind":
		if filepath.IsAbs(m.Source) {
			return filepath.Clean(m.Source)
		}
	case "volume":
		if filepath.IsAbs(m.Device) {
			return filepath.Clean(m.Device)
		}
	}
	return ""
}

// DirsForNode reduces placed services to the directories ONE node must have.
//
// The filter is what makes this safe to hand to a node: it only ever learns about
// directories for work already assigned to it, so a foreign service contributes
// nothing. Pure, so the decision is testable without a cluster.
func DirsForNode(placements map[string][]VolumeMountRef, node string) []string {
	if node == "" {
		return nil
	}
	seen := map[string]struct{}{}
	for placed, mounts := range placements {
		if placed != node {
			continue
		}
		for _, m := range mounts {
			if p := m.HostPath(); p != "" {
				seen[p] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// VolumeDirsForNode answers "what must this node have?" from the LIVE swarm spec.
//
// Not from the stored rendered YAML: the node label is stamped on a service when it
// is placed, so an older revision carries it and the newest one may not — a probe
// against a real cluster resolved zero directories for exactly that reason. The live
// spec is also the only source that reflects a service moved after its last deploy.
//
// Best effort by design: a service that cannot be inspected contributes nothing
// rather than failing the node's assignment, whose primary job is the runner
// decision.
func VolumeDirsForNode(ctx context.Context, dc runtime.Client, node string) []string {
	if dc == nil || node == "" {
		return nil
	}
	svcs, err := dc.ServiceList(ctx)
	if err != nil {
		return nil
	}
	placements := map[string][]VolumeMountRef{}
	for _, svc := range svcs {
		// svc.Node is the label the daemon stamped at placement.
		if svc.Node == "" {
			continue
		}
		ins, ierr := dc.ServiceInspect(ctx, svc.ID)
		if ierr != nil {
			continue
		}
		for _, m := range ins.Mounts {
			ref := VolumeMountRef{Type: m.Type, Source: m.Source}
			if m.Type == "volume" {
				// A pmcluster volume is a local-driver bind: the host path is the
				// volume's device, the mount source only its name.
				if vol, verr := dc.VolumeInspect(ctx, m.Source); verr == nil && vol.Bind {
					ref.Device = vol.Device
				}
			}
			placements[svc.Node] = append(placements[svc.Node], ref)
		}
	}
	return DirsForNode(placements, node)
}

// EnsureVolumeDirs creates the directories this node is missing — but only the ones
// that have never existed.
//
// That distinction is the difference between a first deploy and data loss. If
// `<volume_root>/<app>` already exists and the volume directory under it does not,
// something removed it: creating it would let the app boot on an empty database and
// serve it as if nothing happened. The repair sweep refuses the same case by asking
// whether the service ran here before; this reaches the same conclusion from the
// filesystem alone, which is all a node needs. Refusing loudly leaves the decision
// with the operator.
//
// 0755 and nothing else: ownership belongs to the repair sweep, which knows the
// image's user. Creating the directory is what has to happen BEFORE the task is
// scheduled; owning it can happen after.
func EnsureVolumeDirs(dirs []string, log zerolog.Logger) (created int) {
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			continue
		}
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Dir(d)); err == nil {
			log.Error().Str("path", d).
				Msg("volume prepare — refusing to recreate a data directory that has disappeared: its stack directory exists, so data lived here; create it yourself if its absence is intended")
			continue
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Warn().Err(err).Str("path", d).Msg("volume prepare — could not create the directory; the task will be rejected until it exists")
			continue
		}
		created++
		log.Info().Str("path", d).Msg("volume prepare — created a host directory this node's tasks mount")
	}
	return created
}
