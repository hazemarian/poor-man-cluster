// Package runners — volume preparation.
//
// pmcluster renders a stack's volumes as local-driver BINDS: the device is a host
// path (by default <volume_root>/<app>/<volume>), so Docker will not create it the
// way it creates a plain named volume. Something has to create it, on the node
// that will mount it.
//
// Until this file existed, two mechanisms tried: the deploy path created the
// directories on the machine running the daemon, and every node ran a repair
// sweep that created them for services LABELLED to itself, filtered to paths
// inside its own volume root. That works only while the daemon and the pinned
// node are the same machine, and only for paths under the node's root — so a
// service pinned elsewhere is rejected at mount and repaired a tick later, and a
// volume root that is not identical on every node is rejected forever.
//
// Now the leader says exactly which directories each node must have, in the
// assignment that node already polls for its runner decision, and the node makes
// them every tick. Idempotent, no privileged task, no second API surface, and no
// guessing from a root filter.
package runners

import (
	"context"
	"os"
	"path/filepath"
	"sort"

	"github.com/rs/zerolog"
	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// composeDoc is the little of a rendered compose document this needs: which node
// each service belongs to, what it mounts, and where those volumes point on the
// host.
type composeDoc struct {
	Services map[string]struct {
		Labels  map[string]string `json:"labels"`
		Volumes []string          `json:"volumes"`
	} `json:"services"`
	Volumes map[string]struct {
		DriverOpts map[string]string `json:"driver_opts"`
	} `json:"volumes"`
}

// VolumeDirsFromCompose returns the host directories a given node must have for
// the services of one rendered stack.
//
// A service belongs to a node through the label the translator stamps on every
// service (runtime.NodeLabel). Anything without the label, or labelled to another
// node, is not this node's business — which is also why this is safe to hand to a
// node: it only ever learns about directories for work it is already assigned.
func VolumeDirsFromCompose(rendered []byte, node string) ([]string, error) {
	if len(rendered) == 0 || node == "" {
		return nil, nil
	}
	var doc composeDoc
	if err := yaml.Unmarshal(rendered, &doc); err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		seen[filepath.Clean(p)] = struct{}{}
	}
	for _, svc := range doc.Services {
		if svc.Labels[runtime.NodeLabel] != node {
			continue
		}
		for _, m := range svc.Volumes {
			src := m
			if i := indexByte(m, ':'); i >= 0 {
				src = m[:i]
			}
			// A named volume: the host path is the top-level device. A raw bind
			// (an absolute source) is its own path.
			if v, ok := doc.Volumes[src]; ok {
				add(v.DriverOpts["device"])
				continue
			}
			add(src)
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// VolumeDirsForNode answers "what must this node have?" from the leader's own
// record of what it deployed: the newest revision of every stack.
//
// Best effort by design. A stack that cannot be read contributes nothing rather
// than failing the node's assignment — its runner decision is what this channel
// is really for, and a node that cannot fetch that because one old revision is
// unreadable is worse than a missing directory.
func VolumeDirsForNode(ctx context.Context, st *store.Store, node string) []string {
	if st == nil || node == "" {
		return nil
	}
	stacks, err := st.ListStacks(ctx)
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	for _, s := range stacks {
		revs, err := st.ListRevisions(ctx, s.Name, 1)
		if err != nil || len(revs) == 0 {
			continue
		}
		dirs, derr := VolumeDirsFromCompose([]byte(revs[0].RenderedYAML), node)
		if derr != nil {
			continue
		}
		for _, d := range dirs {
			seen[d] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// EnsureVolumeDirs creates any of these directories that are missing.
//
// 0755 and nothing else: ownership belongs to the repair sweep, which knows the
// image's user. Creating the directory is the part that has to happen BEFORE the
// task is scheduled; owning it can happen after.
func EnsureVolumeDirs(dirs []string, log zerolog.Logger) (created int) {
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			continue
		}
		if st, err := os.Stat(d); err == nil && st.IsDir() {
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

// indexByte avoids importing strings for one lookup.
func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
