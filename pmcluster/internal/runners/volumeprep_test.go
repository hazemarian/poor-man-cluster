package runners

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
)

// TestDirsForNode_OnlyThisNodesWork is the property that makes the list safe to
// hand to a node: it learns about directories for its OWN work, and a service
// placed elsewhere contributes nothing.
func TestDirsForNode_OnlyThisNodesWork(t *testing.T) {
	placements := map[string][]VolumeMountRef{
		"node-a": {
			{Type: "volume", Source: "api_data", Device: "/var/stack/app/api_data"},
			{Type: "bind", Source: "/srv/raw"},
			{Type: "bind", Source: "relative/path"}, // not a host path: ignored
		},
		"node-b": {
			{Type: "volume", Source: "db_data", Device: "/var/stack/app/db_data"},
		},
	}
	got := DirsForNode(placements, "node-a")
	want := []string{"/srv/raw", "/var/stack/app/api_data"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("node-a dirs = %v, want %v", got, want)
	}
	for _, d := range got {
		if d == "/var/stack/app/db_data" {
			t.Errorf("node-a was told about node-b's volume")
		}
	}

	other := DirsForNode(placements, "node-b")
	if len(other) != 1 || other[0] != "/var/stack/app/db_data" {
		t.Fatalf("node-b dirs = %v, want the db volume only", other)
	}

	if got := DirsForNode(placements, ""); got != nil {
		t.Errorf("empty node = %v, want nil", got)
	}
	if got := DirsForNode(placements, "node-z"); len(got) != 0 {
		t.Errorf("unknown node = %v, want none", got)
	}
}

// TestDirsForNode_VolumeWithoutADevice — a named volume that is NOT a pmcluster
// bind (no device) needs nothing prepared; inventing a path would create a
// directory for something Docker manages itself.
func TestDirsForNode_VolumeWithoutADevice(t *testing.T) {
	placements := map[string][]VolumeMountRef{
		"node-a": {{Type: "volume", Source: "docker_managed"}},
	}
	if got := DirsForNode(placements, "node-a"); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}

// TestEnsureVolumeDirs_CreatesTheFreshAndRefusesTheLost — the two outcomes that
// matter: a directory that never existed is created before the task is scheduled,
// and one that disappeared from under an existing stack is NOT recreated, because
// that would boot the app on an empty database.
func TestEnsureVolumeDirs_CreatesTheFreshAndRefusesTheLost(t *testing.T) {
	root := t.TempDir()
	log := zerolog.Nop()

	// Fresh stack: nothing under the root yet, so this cannot be lost data.
	fresh := filepath.Join(root, "fresh-app", "data")
	if created := EnsureVolumeDirs([]string{fresh}, log); created != 1 {
		t.Fatalf("created = %d, want 1", created)
	}
	if st, err := os.Stat(fresh); err != nil || !st.IsDir() {
		t.Fatalf("fresh directory not created: %v", err)
	}

	// Steady state: idempotent.
	if created := EnsureVolumeDirs([]string{fresh}, log); created != 0 {
		t.Fatalf("second pass created %d, want 0", created)
	}

	// Data gone: the stack directory exists, the volume directory does not.
	stackDir := filepath.Join(root, "lost-app")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatalf("seed: %v", err)
	}
	lost := filepath.Join(stackDir, "data")
	if created := EnsureVolumeDirs([]string{lost}, log); created != 0 {
		t.Fatalf("created %d for a disappeared directory, want 0 (refuse)", created)
	}
	if _, err := os.Stat(lost); err == nil {
		t.Fatalf("a disappeared data directory was recreated")
	}

	// Relative paths are refused rather than created next to the process.
	if created := EnsureVolumeDirs([]string{"relative/path"}, log); created != 0 {
		t.Errorf("relative path was created")
	}
}
