package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// forceProbeRunner stands in for the docker CLI and records every invocation.
// A `docker service update` (force or otherwise) during DeployStack fails the
// call, so a reintroduced post-deploy force update surfaces immediately.
type forceProbeRunner struct {
	calls       []string
	allowUpdate bool
}

func (r *forceProbeRunner) run(_ context.Context, _ []byte, args ...string) (string, error) {
	call := strings.Join(args, " ")
	r.calls = append(r.calls, call)
	switch {
	case len(args) >= 2 && args[0] == "service" && args[1] == "inspect":
		return "replicated", nil
	case len(args) >= 2 && args[0] == "stack" && args[1] == "deploy":
		return "", nil
	case len(args) >= 2 && args[0] == "stack" && args[1] == "services":
		return "demo_web\ndemo_db", nil
	case len(args) >= 2 && args[0] == "service" && args[1] == "rm":
		return "", nil
	case len(args) >= 2 && args[0] == "service" && args[1] == "update":
		if r.allowUpdate {
			return "demo_web", nil
		}
		return "unexpected force update", errors.New("exit status 1")
	}
	return "", nil
}

// TestDeployStack_DoesNotForceUpdateServices pins Fix 1: a stack deploy must
// not run `docker service update --force` on any service. Per-service rollouts
// come from the io.pmcluster.spec_hash container label; an unchanged service
// keeps its task template and is not restarted.
func TestDeployStack_DoesNotForceUpdateServices(t *testing.T) {
	r := &forceProbeRunner{}
	d := &dockerCLIDeployer{run: r.run}
	compose := []byte("services:\n  web:\n    image: example/web:2\n  db:\n    image: postgres:16-3.4\n")
	if err := d.DeployStack(context.Background(), "demo", compose); err != nil {
		t.Fatalf("DeployStack: %v", err)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "service update") || strings.Contains(c, "--force") {
			t.Errorf("DeployStack invoked a force update: %q\nall calls: %v", c, r.calls)
		}
	}
	var sawDeploy, sawPrune bool
	for _, c := range r.calls {
		if strings.HasPrefix(c, "stack deploy") {
			sawDeploy = true
		}
		if strings.HasPrefix(c, "stack services") {
			sawPrune = true
		}
	}
	if !sawDeploy {
		t.Errorf("DeployStack did not run docker stack deploy: %v", r.calls)
	}
	if !sawPrune {
		t.Errorf("DeployStack did not run the prune listing: %v", r.calls)
	}
}

// TestForceUpdateServiceStillExplicitRestart verifies the explicit restart path
// (API/CLI service restart, credential rotation) still issues --force.
func TestForceUpdateServiceStillExplicitRestart(t *testing.T) {
	r := &forceProbeRunner{allowUpdate: true}
	d := &dockerCLIDeployer{run: r.run}
	if err := d.ForceUpdateService(context.Background(), "demo_web"); err != nil {
		t.Fatalf("ForceUpdateService: %v", err)
	}
	if len(r.calls) != 1 || !strings.HasPrefix(r.calls[0], "service update --force") {
		t.Errorf("calls = %v, want one service update --force", r.calls)
	}
}
