package runners

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
)

// rendered is the shape pmcluster's own translator emits: service volumes as
// "name:target", the host path in the top-level volume's driver_opts.device, and
// the assigned node in a label.
const rendered = `
services:
  api:
    image: app:1
    labels:
      io.pmcluster.node: node-a
    volumes:
      - api_data:/data
  db:
    image: postgres:16
    labels:
      io.pmcluster.node: node-b
    volumes:
      - db_data:/var/lib/postgresql/data
  cache:
    image: redis:7
    labels:
      io.pmcluster.node: node-a
    volumes:
      - /srv/raw:/raw:ro
volumes:
  api_data:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /var/stack/app/api_data
  db_data:
    driver: local
    driver_opts:
      type: none
      o: bind
      device: /var/stack/app/db_data
`

// TestVolumeDirsFromCompose_OnlyThisNodesServices is the property that makes this
// safe to hand to a node: it learns about directories for its OWN work, and a
// service assigned elsewhere contributes nothing.
func TestVolumeDirsFromCompose_OnlyThisNodesServices(t *testing.T) {
	got, err := VolumeDirsFromCompose([]byte(rendered), "node-a")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{"/srv/raw", "/var/stack/app/api_data"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("node-a dirs = %v, want %v", got, want)
	}
	// The other node's database volume must not be listed.
	for _, d := range got {
		if d == "/var/stack/app/db_data" {
			t.Errorf("node-a was told about node-b's volume")
		}
	}

	other, err := VolumeDirsFromCompose([]byte(rendered), "node-b")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(other) != 1 || other[0] != "/var/stack/app/db_data" {
		t.Fatalf("node-b dirs = %v, want the db volume only", other)
	}
}

// TestVolumeDirsFromCompose_EmptyInputs — an unlabelled stack (nothing assigned
// here) and an empty document are not errors, they are nothing to do.
func TestVolumeDirsFromCompose_EmptyInputs(t *testing.T) {
	for _, tc := range []struct{ name, doc, node string }{
		{"no node", rendered, ""},
		{"empty doc", "", "node-a"},
		{"unknown node", rendered, "node-z"},
	} {
		got, err := VolumeDirsFromCompose([]byte(tc.doc), tc.node)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if len(got) != 0 {
			t.Errorf("%s: got %v, want none", tc.name, got)
		}
	}
}

// TestEnsureVolumeDirs_CreatesMissingAndKeepsExisting — the point is that the
// directory exists BEFORE the task is scheduled, so this must be idempotent: a
// steady state where every fire creates nothing.
func TestEnsureVolumeDirs_CreatesMissingAndKeepsExisting(t *testing.T) {
	root := t.TempDir()
	present := filepath.Join(root, "already")
	if err := os.MkdirAll(present, 0o755); err != nil {
		t.Fatalf("seed: %v", err)
	}
	missing := filepath.Join(root, "deep", "nested", "missing")

	log := zerolog.Nop()
	if created := EnsureVolumeDirs([]string{present, missing}, log); created != 1 {
		t.Fatalf("created = %d, want 1 (only the missing one)", created)
	}
	if st, err := os.Stat(missing); err != nil || !st.IsDir() {
		t.Fatalf("missing dir was not created: %v", err)
	}
	if created := EnsureVolumeDirs([]string{present, missing}, log); created != 0 {
		t.Fatalf("second pass created %d, want 0 (idempotent)", created)
	}

	// A relative path is refused rather than created next to the process.
	if created := EnsureVolumeDirs([]string{"relative/path"}, log); created != 0 {
		t.Errorf("relative path was created")
	}
}
