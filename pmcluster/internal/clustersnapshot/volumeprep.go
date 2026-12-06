package clustersnapshot

import (
	"encoding/json"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"

	"sigs.k8s.io/yaml"
)

// VolumePrepEntry is the set of host directories ONE node must have before the
// volumes placed on it can be mounted.
//
// It is a projection and nothing more: it gates no deploy, it is not read back
// by this package, and a follower mirroring it changes nothing. What it is for
// is the one question a leader can answer and a node cannot: "which host
// directories does each machine need?" The leader knows the stacks, their
// rendered volumes and their placement; a node knows only its own disk.
type VolumePrepEntry struct {
	Node  string   `json:"node"`
	Paths []string `json:"paths"`
}

// stackPinPrefix is the cluster_settings key prefix holding a stack's placement
// pin (stacks.StackPinKey). Kept as a literal, the way internal/settings does, so
// this package does not depend on the stacks package to spell a setting key.
const stackPinPrefix = "stack_pin_"

// prepCompose is the slice of a rendered compose document this projection reads:
// each service's volume mounts, its placement constraints, and the top-level
// volume declarations that turn a volume NAME into a host device.
type prepCompose struct {
	Services map[string]prepService `json:"services"`
	Volumes  map[string]prepVolume  `json:"volumes"`
}

type prepService struct {
	Volumes []string `json:"volumes"`
	Deploy  *struct {
		Placement *struct {
			Constraints []string `json:"constraints"`
		} `json:"placement"`
	} `json:"deploy"`
}

type prepVolume struct {
	DriverOpts map[string]string `json:"driver_opts"`
}

// VolumePrep builds the per-node projection from the snapshot's own document.
//
// The inputs are all data the leader already mirrors:
//
//   - `stacks`, for the known stacks and each one's current revision;
//   - `stack_revisions`, for that revision's RENDERED compose — the device of a
//     pmcluster volume is the bind driver_opts the writer emitted, so the host
//     path is read rather than re-derived (a stack rendered under an older
//     volume_root still mounts the root it was deployed with);
//   - `cluster_settings`, for the per-stack placement pin.
//
// Placement is resolved per service, never from the io.pmcluster.node label: the
// label is stamped when the RENDER ran, so a stored revision can carry none (or
// a stale one) for work that has since been placed. An explicit node.hostname
// constraint in the rendered spec is the service's own choice and wins; with no
// constraint the stack pin answers, because the renderer auto-pins stateful
// services to it. A role constraint ("node.role == manager"/"worker") or no
// answer at all leaves the service out: it has no single node whose disk can be
// named.
//
// Only the node -> path relation crosses the wire. Service names and stack names
// do not: the receiver's question is "what must this machine create", and a
// service name would invite it to reason about work it was not assigned.
//
// Output is grouped by node, nodes sorted, paths sorted and deduplicated, so the
// same snapshot always produces the same projection. Empty when nothing is
// placed on a hostname, and nil (not an empty slice) so the JSON key is omitted.
func VolumePrep(document map[string]store.TableData) []VolumePrepEntry {
	stacks, ok := document["stacks"]
	if !ok || len(stacks.Rows) == 0 {
		return nil
	}
	pins := stackPins(document["cluster_settings"])
	revisions := renderedRevisions(document["stack_revisions"])

	byNode := map[string]map[string]struct{}{}
	nameCol := columnIndex(stacks.Columns, "name")
	revCol := columnIndex(stacks.Columns, "current_revision")
	for _, row := range stacks.Rows {
		stack := cellString(row, nameCol)
		if stack == "" {
			continue
		}
		rendered, ok := revisions[revisionKey{stack: stack, revision: cellInt(row, revCol)}]
		if !ok || strings.TrimSpace(rendered) == "" {
			continue
		}
		var doc prepCompose
		// A revision this binary cannot decode contributes nothing rather than
		// failing the whole snapshot: this is inert metadata, and a leader that
		// refused to answer because one stack's YAML was odd would take the
		// mirror down with it.
		if err := yaml.Unmarshal([]byte(rendered), &doc); err != nil {
			continue
		}
		for _, svc := range doc.Services {
			if len(svc.Volumes) == 0 {
				continue
			}
			node := placementNode(svc)
			if node == "" {
				node = pins[stack]
			}
			if node == "" || isRoleName(node) {
				continue
			}
			for _, mount := range svc.Volumes {
				device := volumeDevice(doc.Volumes, mount)
				if device == "" {
					continue
				}
				if byNode[node] == nil {
					byNode[node] = map[string]struct{}{}
				}
				byNode[node][device] = struct{}{}
			}
		}
	}
	if len(byNode) == 0 {
		return nil
	}

	nodes := make([]string, 0, len(byNode))
	for node := range byNode {
		nodes = append(nodes, node)
	}
	sort.Strings(nodes)

	out := make([]VolumePrepEntry, 0, len(nodes))
	for _, node := range nodes {
		paths := make([]string, 0, len(byNode[node]))
		for p := range byNode[node] {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		out = append(out, VolumePrepEntry{Node: node, Paths: paths})
	}
	return out
}

// placementNode returns the hostname the rendered service is pinned to, or "".
// A role constraint is deliberately not a node: it says "any machine of this
// class", and naming one of them would prepare a disk the service may never use.
func placementNode(svc prepService) string {
	if svc.Deploy == nil || svc.Deploy.Placement == nil {
		return ""
	}
	for _, c := range svc.Deploy.Placement.Constraints {
		key, value, ok := strings.Cut(c, "==")
		if !ok {
			continue
		}
		if strings.TrimSpace(key) == "node.hostname" {
			if v := strings.TrimSpace(value); v != "" {
				return v
			}
		}
	}
	return ""
}

// isRoleName reports whether a placement value names a node class rather than a
// machine. The renderer/placement resolver accept exactly these two spellings.
func isRoleName(node string) bool {
	return node == "manager" || node == "worker"
}

// volumeDevice turns one service volume mount into the host path it needs, or ""
// when it needs none.
//
// This is the relocateVolumes rule as the writer LEFT it: a named volume's host
// path is its declaration's bind device (<volume_root>/<app>/<name>), and an
// absolute mount source is a raw host bind, already the path itself. A volume
// declared without a device (a plain external/named volume) has no host
// directory to create, so it contributes nothing.
func volumeDevice(declared map[string]prepVolume, mount string) string {
	src, _, _ := strings.Cut(mount, ":")
	if src == "" {
		return ""
	}
	if path.IsAbs(src) {
		return path.Clean(src)
	}
	vol, ok := declared[src]
	if !ok {
		return ""
	}
	if device := vol.DriverOpts["device"]; path.IsAbs(device) {
		return path.Clean(device)
	}
	return ""
}

// revisionKey identifies one stack revision. Revision ids are per stack: the
// same number names different rows on different stacks.
type revisionKey struct {
	stack    string
	revision int64
}

// renderedRevisions indexes stack_revisions by (stack, revision) -> rendered YAML.
func renderedRevisions(t store.TableData) map[revisionKey]string {
	out := map[revisionKey]string{}
	if len(t.Rows) == 0 {
		return out
	}
	name := columnIndex(t.Columns, "stack_name")
	rev := columnIndex(t.Columns, "revision")
	yamlCol := columnIndex(t.Columns, "rendered_yaml")
	for _, row := range t.Rows {
		stack := cellString(row, name)
		if stack == "" {
			continue
		}
		out[revisionKey{stack: stack, revision: cellInt(row, rev)}] = cellString(row, yamlCol)
	}
	return out
}

// stackPins reads `stack_pin_<stack>` out of cluster_settings.
func stackPins(t store.TableData) map[string]string {
	out := map[string]string{}
	if len(t.Rows) == 0 {
		return out
	}
	k := columnIndex(t.Columns, "key")
	v := columnIndex(t.Columns, "value")
	for _, row := range t.Rows {
		key := cellString(row, k)
		if !strings.HasPrefix(key, stackPinPrefix) {
			continue
		}
		if pin := strings.TrimSpace(cellString(row, v)); pin != "" {
			out[strings.TrimPrefix(key, stackPinPrefix)] = pin
		}
	}
	return out
}

// The cell helpers below are the read side of a positional mirrored row. They
// mirror store's unexported helpers deliberately: the document arrives either
// straight from SQLite (int64) or from the follower's UseNumber decode
// (json.Number), and a typed Scan is not available for a row whose column order
// came over the wire.

func columnIndex(cols []string, name string) int {
	for i, c := range cols {
		if c == name {
			return i
		}
	}
	return -1
}

func cellString(row []any, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	switch v := row[idx].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

func cellInt(row []any, idx int) int64 {
	if idx < 0 || idx >= len(row) {
		return 0
	}
	switch v := row[idx].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	}
	return 0
}
