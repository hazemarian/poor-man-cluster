package runtime

import "context"

// StackDeployer applies a compose file to the swarm under a given stack
// name. It is the deploy-port contract the app-stack package depends on; it
// lives here (stdlib-only leaf) so internal/stacks never has to reach into
// the platform-lifecycle package (internal/cluster) for its dependency.
// internal/cluster aliases this type (type StackDeployer = runtime.StackDeployer)
// so the production CLI deployer and its existing references keep working
// unchanged.
type StackDeployer interface {
	// DeployStack applies the compose file and then drift-prunes services
	// dropped from the compose. It does NOT force-update services: each
	// rendered service carries its own io.pmcluster.spec_hash container label,
	// so Swarm rolls only services whose task template changed. Used for
	// full-stack deploys (cluster up/update and single-level app stacks).
	DeployStack(ctx context.Context, name string, composeYAML []byte) error
	// DeployStackNoPrune applies the compose file WITHOUT pruning. Used by the
	// ordered per-level app-stack deploy: each depends_on level is deployed
	// separately, so pruning mid-way would remove not-yet-deployed siblings.
	DeployStackNoPrune(ctx context.Context, name string, composeYAML []byte) error
	// PruneStack removes live stack services that are not declared in the
	// compose file. Run once at the end of an ordered per-level deploy with
	// the full stack compose.
	PruneStack(ctx context.Context, name string, composeYAML []byte) error
	RemoveStack(ctx context.Context, name string) error

	ForceUpdateService(ctx context.Context, fullName string) error

	PruneStaleContainers(ctx context.Context, stackName string, olderThan string) error
}
