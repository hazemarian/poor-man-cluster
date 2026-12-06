package clustersnapshot

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
)

// prepTable builds one positional mirrored table, the shape the document carries.
func prepTable(cols []string, rows ...[]any) store.TableData {
	return store.TableData{Columns: cols, Types: make([]string, len(cols)), Rows: rows}
}

// prepDocument builds the three tables the projection reads.
func prepDocument(stacks, revisions, settings [][]any) map[string]store.TableData {
	return map[string]store.TableData{
		"stacks":           prepTable([]string{"name", "current_revision"}, stacks...),
		"stack_revisions":  prepTable([]string{"stack_name", "revision", "rendered_yaml"}, revisions...),
		"cluster_settings": prepTable([]string{"key", "value"}, settings...),
	}
}

const alphaRendered = `
version: "3.9"
services:
  db:
    image: postgres:16
    volumes:
      - dbdata:/var/lib/postgresql/data
  cache:
    image: redis:7
    volumes:
      - cachedata:/data
  intake:
    image: busybox
    volumes:
      - /srv/intake:/intake
    deploy:
      placement:
        constraints:
          - node.hostname == node-b
volumes:
  dbdata:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /var/stack/data/alpha/dbdata
  cachedata:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /var/stack/data/alpha/cachedata
`

const betaRendered = `
services:
  files:
    image: nginx:1
    volumes:
      - filedata:/usr/share/nginx/html
volumes:
  filedata:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /var/stack/data/beta/filedata
`

// TestVolumePrep_TwoNodes is the projection's primary case: stateful services
// placed on two different machines, each getting only its own paths.
func TestVolumePrep_TwoNodes(t *testing.T) {
	doc := prepDocument(
		[][]any{{"alpha", int64(7)}, {"beta", int64(3)}},
		[][]any{
			{"alpha", int64(7), alphaRendered},
			{"beta", int64(3), betaRendered},
		},
		[][]any{
			{"stack_pin_alpha", "node-a"},
			{"stack_pin_beta", "node-b"},
		},
	)

	got := VolumePrep(doc)
	want := []VolumePrepEntry{
		{Node: "node-a", Paths: []string{"/var/stack/data/alpha/cachedata", "/var/stack/data/alpha/dbdata"}},
		{Node: "node-b", Paths: []string{"/srv/intake", "/var/stack/data/beta/filedata"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("VolumePrep =\n%+v\nwant\n%+v", got, want)
	}

	// The explicit node.hostname constraint on alpha/intake must beat alpha's pin:
	// a service the operator placed elsewhere needs its disk elsewhere.
	for _, e := range got {
		if e.Node == "node-a" && contains(e.Paths, "/srv/intake") {
			t.Fatalf("intake (explicitly pinned to node-b) leaked onto node-a: %+v", e)
		}
	}
}

// TestVolumePrep_RoleOrUnresolvedPlacement tests that a placement naming a node
// CLASS, and a placement with no answer at all, contribute nothing: there is no
// single machine to name.
func TestVolumePrep_RoleOrUnresolvedPlacement(t *testing.T) {
	rendered := `
services:
  byrole:
    image: a
    volumes:
      - byrole:/data
    deploy:
      placement:
        constraints:
          - node.role == manager
  unplaced:
    image: b
    volumes:
      - unplaced:/data
  byworker:
    image: c
    volumes:
      - byworker:/data
    deploy:
      placement:
        constraints:
          - node.role == worker
volumes:
  byrole:
    driver_opts:
      device: /var/stack/data/roles/byrole
  unplaced:
    driver_opts:
      device: /var/stack/data/roles/unplaced
  byworker:
    driver_opts:
      device: /var/stack/data/roles/byworker
`
	doc := prepDocument(
		[][]any{{"roles", int64(1)}},
		[][]any{{"roles", int64(1), rendered}},
		// "manager" is a role spelling some paths accept as a placement value; it
		// must still never be treated as a hostname.
		[][]any{{"stack_pin_roles", "manager"}},
	)

	if got := VolumePrep(doc); len(got) != 0 {
		t.Fatalf("role/unresolved placement produced entries: %+v", got)
	}

	// ...and the wire shape omits the key entirely, so an older follower that
	// decodes Body is unaffected and a current one sees "nothing to do".
	raw, err := json.Marshal(Body{Version: 1})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	if strings.Contains(string(raw), "volume_prep") {
		t.Fatalf("empty projection is not omitted: %s", raw)
	}
}

// TestVolumePrep_SortedDedupedDeterministic pins the ordering contract: nodes
// sorted, paths sorted and deduplicated, and the same document content in a
// different row order produces byte-identical output.
func TestVolumePrep_SortedDedupedDeterministic(t *testing.T) {
	rendered := `
services:
  a:
    image: a
    volumes:
      - zzz:/z
      - /srv/shared:/shared
  b:
    image: b
    volumes:
      - aaa:/a
      - /srv/shared:/shared-too
volumes:
  zzz:
    driver_opts:
      device: /var/stack/data/sorted/zzz
  aaa:
    driver_opts:
      device: /var/stack/data/sorted/aaa
`
	settings := [][]any{{"stack_pin_sorted", "node-a"}}
	stackRow := []any{"sorted", int64(5)}
	revRow := []any{"sorted", int64(5), rendered}

	first := VolumePrep(prepDocument(
		[][]any{stackRow},
		[][]any{revRow},
		settings,
	))
	want := []VolumePrepEntry{{
		Node: "node-a",
		Paths: []string{
			"/srv/shared",
			"/var/stack/data/sorted/aaa",
			"/var/stack/data/sorted/zzz",
		},
	}}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("VolumePrep =\n%+v\nwant\n%+v", first, want)
	}

	// Same content, rows in the opposite order (and a second stack to prove node
	// grouping does not depend on stack order).
	second := VolumePrep(prepDocument(
		[][]any{{"other", int64(1)}, stackRow},
		[][]any{{"other", int64(1), betaRendered}, revRow},
		append([][]any{{"stack_pin_other", "node-b"}}, settings...),
	))
	if len(second) != 2 || second[0].Node != "node-a" || second[1].Node != "node-b" {
		t.Fatalf("nodes not sorted: %+v", second)
	}
	if !reflect.DeepEqual(second[0], first[0]) {
		t.Fatalf("same stack projected differently when row order changed: %+v vs %+v", second, first)
	}
}

// TestVolumePrep_ServedByLeader wires the projection through the handler, so the
// document a follower actually receives carries it.
func TestVolumePrep_ServedByLeader(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	if err := st.RecordDeploy(ctx, &store.StackRevision{
		StackName:    "alpha",
		Revision:     7,
		SourceYAML:   "name: alpha",
		RenderedYAML: alphaRendered,
	}, ""); err != nil {
		t.Fatalf("record deploy: %v", err)
	}
	if err := st.SetSetting(ctx, "stack_pin_alpha", "node-b"); err != nil {
		t.Fatalf("pin stack: %v", err)
	}

	rec := get(t, newService(t, st), "manager", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var body struct {
		VolumePrep []VolumePrepEntry `json:"volume_prep"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	// alpha's pin is node-b, so its unconstrained services land there; intake's
	// explicit node-b constraint agrees. One node, three paths.
	want := []VolumePrepEntry{
		{Node: "node-b", Paths: []string{
			"/srv/intake",
			"/var/stack/data/alpha/cachedata",
			"/var/stack/data/alpha/dbdata",
		}},
	}
	if !reflect.DeepEqual(body.VolumePrep, want) {
		t.Fatalf("served volume_prep =\n%+v\nwant\n%+v", body.VolumePrep, want)
	}
}

// A 304 carries no body at all, so the projection costs nothing on a quiet poll.

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
