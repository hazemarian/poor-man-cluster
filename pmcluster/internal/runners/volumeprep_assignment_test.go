package runners

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
)

// TestAssignmentCarriesVolumeDirs — the carrier matters as much as the content:
// the directories must arrive on the node that will mount them, whether or not
// that node runs a runner, and they must survive the early returns in resolve()
// (a node that is not a runner still needs its console's directory).
func TestAssignmentCarriesVolumeDirs(t *testing.T) {
	cases := []struct {
		name      string
		runnerCfg Config
	}{
		{"node is not a runner", Config{Enabled: false, Org: "acme", Group: "grp", Nodes: []string{"node-a"}}},
		{"node is a runner", Config{Enabled: true, Org: "acme", Group: "grp", Nodes: []string{"node-a"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &AssignmentService{
				Config: func(context.Context) Config { return tc.runnerCfg },
				Nodes:  fakeNodes{nodes: nil},
				GitHub: newFakeGitHub(),
				VolumeDirs: func(_ context.Context, node string) []string {
					if node != "node-a" {
						t.Errorf("asked for node %q, want node-a", node)
					}
					return []string{"/var/stack/app/data"}
				},
				Log: zerolog.Nop(),
			}
			got, err := svc.resolve(context.Background(), "node-a")
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if len(got.VolumeDirs) != 1 || got.VolumeDirs[0] != "/var/stack/app/data" {
				t.Fatalf("VolumeDirs = %v, want the app data directory", got.VolumeDirs)
			}
		})
	}
}

// TestAssignmentWithoutVolumeSourceStaysEmpty — a leader with no store must not
// invent directories; the node keeps its older repair behaviour.
func TestAssignmentWithoutVolumeSourceStaysEmpty(t *testing.T) {
	svc := &AssignmentService{
		Config: func(context.Context) Config {
			return Config{Enabled: false, Org: "acme", Group: "grp", Nodes: []string{"node-a"}}
		},
		Nodes:  fakeNodes{nodes: nil},
		GitHub: newFakeGitHub(),
		Log:    zerolog.Nop(),
	}
	got, err := svc.resolve(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got.VolumeDirs) != 0 {
		t.Fatalf("VolumeDirs = %v, want none", got.VolumeDirs)
	}
}
