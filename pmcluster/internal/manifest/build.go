package manifest

import (
	"context"
	"fmt"

	"github.com/hazemarian/poor-man-cluster/pmcluster/pkg/dsl"
)

// InterpolateValidate runs the shared Interpolate → Validate steps against an
// already-parsed *dsl.App. It is the single place these two steps are ordered,
// so a step added between them (or reordered) reaches every caller. Errors are
// wrapped with the failing stage ("interpolate"/"validate").
func InterpolateValidate(app *dsl.App) error {
	if err := Interpolate(app); err != nil {
		return fmt.Errorf("interpolate: %w", err)
	}
	if err := Validate(app); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	return nil
}

// ParseBuild is the single shared pipeline for turning a raw DSL source
// manifest into a built IR: Parse → (optional name override) → Interpolate →
// Validate → BuildIR. Every deploy/sync/rollback/render path that starts from
// raw source goes through here, so a pipeline step added once cannot be missed
// at another site. Errors are wrapped with the failing stage ("parse" /
// "interpolate" / "validate" / "build"); callers add their own context.
//
// nameOverride, when non-empty, replaces the app name after parse (mirroring
// the AppName override deploy/sync/rollback apply) so ${app} interpolation and
// validation see the overridden name.
func ParseBuild(ctx context.Context, source []byte, nameOverride string, res EnvResolver) (*dsl.App, *IR, error) {
	app, err := Parse(source)
	if err != nil {
		return nil, nil, fmt.Errorf("parse: %w", err)
	}
	if nameOverride != "" {
		app.Name = nameOverride
	}
	if err := InterpolateValidate(app); err != nil {
		return nil, nil, err
	}
	ir, err := BuildIR(ctx, app, res)
	if err != nil {
		return nil, nil, fmt.Errorf("build: %w", err)
	}
	return app, ir, nil
}

// RenderStamped renders an IR through the compose writer, which computes and
// stamps each service's own io.pmcluster.spec_hash container label. There is
// no stack-wide label stamped on services: an unchanged service's rendered
// block (and therefore its task template) stays byte-identical across deploys
// of sibling changes. mk builds the writer wired to the render's inputs.
func RenderStamped(ctx context.Context, ir *IR, mk func() *ComposeWriter) ([]byte, error) {
	return mk().Write(ctx, ir)
}
