package stacks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/yaml"

	"github.com/rs/zerolog"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/backups"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/logging"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/manifest"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/registrypin"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/stackdrift"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/telemetry"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/workflow"
	"github.com/hazemarian/poor-man-cluster/pmcluster/pkg/dsl"
)

// Instruments are lazily-initialised so importing this package never
// touches the global MeterProvider before telemetry.Init has had a
// chance to register a real one (otherwise we'd cache the noop meter).
var (
	instrOnce        sync.Once
	deploysTotal     metric.Int64Counter
	deployDurationMs metric.Float64Histogram
	deployTracer     trace.Tracer
)

func instruments() (metric.Int64Counter, metric.Float64Histogram, trace.Tracer) {
	instrOnce.Do(func() {
		meter := otel.Meter("github.com/hazemarian/poor-man-cluster/pmcluster/internal/stacks")
		var err error
		deploysTotal, err = meter.Int64Counter(
			"pmcluster.deploys.total",
			metric.WithDescription("Total number of stack deploys, labelled by stack and status"),
		)
		if err != nil {
			deploysTotal, _ = otel.Meter("noop").Int64Counter("noop")
		}
		deployDurationMs, err = meter.Float64Histogram(
			"pmcluster.deploy.duration",
			metric.WithUnit("ms"),
			metric.WithDescription("Wall-clock duration of a stack deploy, labelled by stack and status"),
		)
		if err != nil {
			deployDurationMs, _ = otel.Meter("noop").Float64Histogram("noop")
		}
		deployTracer = otel.Tracer("github.com/hazemarian/poor-man-cluster/pmcluster/internal/stacks")
	})
	return deploysTotal, deployDurationMs, deployTracer
}

// BackupTrigger is implemented by internal/backups; abstracted so tests
// can stub it without spinning up offen.
type BackupTrigger interface {
	Trigger(ctx context.Context) (archivePaths []string, err error)
}

// Service bundles deploy-pipeline dependencies. Backup is optional;
// manifests with backup_before_deploy still proceed when nil.
type Service struct {
	Store    *store.Store
	Deployer runtime.StackDeployer
	// Docker is used by Undeploy to find + remove the stack's Swarm secrets
	// and named volumes. Nil disables the swarm-asset cleanup (tests, CLI
	// deploy command).
	Docker runtime.Client
	Backup BackupTrigger
	// Resolver resolves `env: X: config(name)` references against the
	// DB config store. Nil disables config() resolution (translate error).
	Resolver manifest.EnvResolver
	// VolumeRoot forces every container volume under this host directory
	// (subpaths /<app>/<name>). Empty falls back to
	// manifest.DefaultVolumeRoot (/var/stack/data). Applied by the writer.
	VolumeRoot string
	// DeployHealthTimeout is the cluster's default for one depends_on level's health wait (the
	// `deploy_health_timeout` setting), used when a stack does not set `health_timeout` itself.
	// Empty means the built-in 2 minutes. Read once with the other settings, like VolumeRoot.
	DeployHealthTimeout string
	// CertResolver names the ACME resolver to attach to every exposed Traefik
	// router as traefik.http.routers.<scope>.tls.certresolver ("letsencrypt"
	// when the cluster uses ACME; empty for BYO-cert clusters — see
	// manifest.ComposeWriter.CertResolver).
	CertResolver string
	// PinNode names the default node hostname stateful services (volume
	// holders) with no explicit placement are pinned to — the platform_node
	// cluster setting. Empty disables the auto-pin (see
	// manifest.ComposeWriter.PinNode).
	PinNode string
	// AppLogLevel is the cluster's default LOG_LEVEL for deployed apps (the
	// app_log_level setting). It is applied to an IR whose manifest sets no
	// `log_level`; the writer then falls back to "warn" when this is empty
	// too. A LOG_LEVEL the service declares itself always wins.
	AppLogLevel string
	// Pins resolves the storage placement for stateful services: per-stack
	// pins (stack move) outrank the storage_nodes round-robin, which outranks
	// PinNode. Nil keeps today's behaviour (PinNode only). Applied to the IR
	// before every render.
	Pins *PinResolver
	// BackupDir is the host archive root the on-node offen backup agent
	// writes to (mounted as /archive inside the agent). Used by Move to
	// locate the newest whole-disk archive after triggering a backup.
	// Empty falls back to backups.DefaultArchiveDir.
	BackupDir string
	// S3 is the offsite object-store destination. Used by Move-with-S3 (the
	// storage failover path) to fetch the newest archive when the source
	// storage node is down and its local archive is unreachable. Empty
	// disables FromS3 moves.
	S3 backups.S3Config
	// OffsiteS3 is the offsite backup_s3_* destination for the cross-node
	// `backup restore` path when the operator forces a fetch from the offsite
	// store (`--from-s3`) instead of the in-cluster SeaweedFS store.
	// RestoreArchiveToNode selects it when its fromOffsite flag is true. Empty
	// means no offsite destination is configured.
	OffsiteS3 backups.S3Config
	// MkdirAll creates host directories for the volume-root bind targets
	// before deploy (nil = os.MkdirAll). Overridable in tests.
	MkdirAll func(string, os.FileMode) error
	// Stdout receives workflow step markers (▶ ...) for the deploy pipeline.
	// Nil disables the output.
	Stdout io.Writer
	// Log is the structured (zerolog) logger for deploy diagnostics. The
	// ordered-level markers and the per-level compose YAML are emitted at
	// debug level, so they reach the console, the daily audit file and
	// OpenObserve (via the logger's OTel writer) only when the configured
	// log_level is "debug". The zero value disables structured deploy
	// logging (tests, legacy callers).
	Log zerolog.Logger
	// ImageDigests resolves each service's image tag to a registry digest for
	// the per-stack lockfile. Nil disables digest pinning (tests/standalone
	// callers); the CLI and daemon always wire the registry v2 resolver.
	ImageDigests registrypin.DigestResolver
	// BeforeApply runs once per stack deploy, immediately before the compose
	// is applied to the swarm. The CLI uses it to apply the stored registry
	// credential: `docker stack deploy --with-registry-auth` freezes whatever
	// docker holds at that moment into each service spec, so the credential
	// must be current before the first `docker stack deploy` of the operation
	// — once, not once per depends_on level. Nil is a no-op (tests, callers
	// that do not manage registries).
	BeforeApply func(ctx context.Context)
}

// Deploy runs the full deploy pipeline synchronously: parse, validate,
// translate, record the revision, and apply to the swarm (ordered levels),
// waiting for every level to become healthy before returning.
func (s *Service) Deploy(ctx context.Context, p Payload) (*Result, error) {
	return s.deploy(ctx, p, false)
}

// secretExternalName maps a logical secret name to the actual Docker swarm
// secret to mount: the content-addressed <name>_<sha8> name derived from the
// DB row's Hash. Rotated secrets can never replace the immutable in-use swarm
// secret, so the compose writer references the NEW content-addressed object
// while the container mount path stays /run/secrets/<name>. Falls back to the
// plain name when the store has no row (unmanaged external secrets) or on
// lookup errors — a broken reference must surface at deploy time, not be
// silently mapped away.
func (s *Service) secretExternalName(ctx context.Context, name string) string {
	if s.Store == nil {
		return name
	}
	row, err := s.Store.Secret(ctx, name)
	if err != nil {
		return name
	}
	return store.SwarmSecretName(name, row.Hash)
}

// configExternalName maps a logical config name to the actual Docker swarm
// config to mount for a config_path() file mount: the content-addressed
// <name>_<sha8> name derived from the DB row's Hash. The config file is
// materialized in the swarm when the config is created/edited/rolled back
// (CLI + console), so the compose writer's top-level `configs:` block can
// reference the versioned object while the container path stays the logical
// target. Falls back to the plain name when the store has no row or on lookup
// errors.
func (s *Service) configExternalName(ctx context.Context, name string) string {
	if s.Store == nil {
		return name
	}
	row, err := s.Store.Config(ctx, name)
	if err != nil {
		return name
	}
	return store.SwarmConfigName(name, row.Hash)
}

// prepareConfigObjects materialises every config a stack mounts, with its
// config()/secret()/secrets()/settings()/config_path() references EXPANDED, and
// returns logical-name → swarm-name.
//
// Two reasons this is not done at config-write time:
//   - a config file may embed a secret ("password: secret(db_password)"); writing
//     the expanded text into the row would persist plaintext next to the
//     ciphertext it came from, readable by anyone who can list configs;
//   - the swarm object's name is derived from the content hash, so deriving it
//     from the EXPANDED content means rotating a referenced secret changes the
//     name, which changes the rendered compose, which the reconcile drift check
//     turns into a redeploy. A name derived from the un-expanded row would keep
//     serving the old secret until somebody deployed by hand.
func (s *Service) prepareConfigObjects(ctx context.Context, stack string, ir *manifest.IR) (map[string]string, error) {
	names := map[string]string{}
	if ir == nil || s.Store == nil {
		return names, nil
	}
	resolver, _ := s.Resolver.(interface {
		ResolveConfig(ctx context.Context, stack, name string) (string, error)
	})
	for _, svc := range ir.Services {
		for _, c := range svc.Configs {
			if _, done := names[c.Source]; done {
				continue
			}
			if resolver == nil {
				names[c.Source] = s.configExternalName(ctx, c.Source)
				continue
			}
			content, err := resolver.ResolveConfig(ctx, stack, c.Source)
			if err != nil {
				return nil, fmt.Errorf("config %s: %w", c.Source, err)
			}
			swarm := store.SwarmConfigName(c.Source, store.ConfigHash(content))
			if s.Docker != nil {
				if _, ierr := s.Docker.ConfigInspect(ctx, swarm); ierr != nil {
					if cerr := s.Docker.ConfigCreate(ctx, runtime.ConfigSpec{
						Name: swarm,
						Data: []byte(content),
						Labels: map[string]string{
							"io.pmcluster.managed": "true",
							"pmcluster.base":       c.Source,
						},
					}); cerr != nil {
						return nil, fmt.Errorf("materialise config %s: %w", c.Source, cerr)
					}
				}
			}
			names[c.Source] = swarm
		}
	}
	return names, nil
}

// mkWriter builds a ComposeWriter wired to this Service's render inputs.
// images resolves each service's image to its digest-pinned form (nil leaves
// image references verbatim).
func (s *Service) mkWriter(ctx context.Context, prepared map[string]string, images manifest.ImageResolver) *manifest.ComposeWriter {
	configName := func(ctx context.Context, name string) string {
		// A prepared entry is a config materialised with its references expanded.
		// The fallback keeps a config that was never walked (should not happen)
		// mountable rather than silently dropping the mount.
		if swarm, ok := prepared[name]; ok {
			return swarm
		}
		return s.configExternalName(ctx, name)
	}
	return &manifest.ComposeWriter{
		VolumeRoot:    s.VolumeRoot,
		CertResolver:  s.CertResolver,
		PinNode:       s.PinNode,
		SecretNames:   s.secretExternalName,
		ConfigNames:   configName,
		ImageResolver: images,
	}
}

// renderStamped renders the IR through the compose writer (which pins images
// via the lockfile-aware resolver and stamps each service's own
// io.pmcluster.spec_hash container label) and returns the rendered bytes plus a
// commit callback that persists newly resolved digests to the lockfile.
func (s *Service) renderStamped(ctx context.Context, ir *manifest.IR) ([]byte, func(context.Context) error, error) {
	// The cluster's app_log_level is a default, so it is settled here — the
	// one chokepoint every render path (deploy, sync, rollback, per-level
	// subsets) passes through — and only for an IR the manifest left empty.
	// Putting it on the IR rather than in the YAML keeps the writer in charge
	// of ordering and escaping.
	if ir.LogLevel == "" {
		ir.LogLevel = logging.Normalize(s.AppLogLevel)
	}
	prepared, err := s.prepareConfigObjects(ctx, ir.Name, ir)
	if err != nil {
		return nil, nil, err
	}
	images := s.newImagePinner(ir.Name)
	pinner, _ := images.(*imagePinner)
	out, err := manifest.RenderStamped(ctx, ir, func() *manifest.ComposeWriter {
		return s.mkWriter(ctx, prepared, images)
	})
	if err != nil {
		return nil, nil, err
	}
	commit := func(context.Context) error { return nil }
	if pinner != nil {
		commit = pinner.Commit
	}
	return out, commit, nil
}

// DeployAsync validates and records the revision synchronously, then applies
// the swarm deploy in a background goroutine (detached from the caller's
// context) so the caller can return 202 immediately. Long-running stacks
// (e.g. a cold postgres that needs minutes to become healthy) no longer hit
// the request deadline.
func (s *Service) DeployAsync(ctx context.Context, p Payload) (*Result, error) {
	return s.deploy(ctx, p, true)
}

// stackNameForLock resolves the lock key before the pipeline runs: the payload's override, else the
// manifest's `app:`. A manifest that cannot be parsed here is not this function's problem — the
// pipeline reports it — and an unresolvable name simply means the deploy is not serialized.
func stackNameForLock(p Payload) string {
	if p.AppName != "" {
		return p.AppName
	}
	var head struct {
		App string `yaml:"app"`
	}
	if err := yaml.Unmarshal([]byte(p.Manifest), &head); err != nil {
		return ""
	}
	return head.App
}

// deploy runs the pipeline holding this stack's deploy lock. The lock is taken HERE, not around the
// docker call: a lock taken only for the apply would let the reconcile decide "needs deploying" against
// state an operator's deploy has already replaced, and then apply the older render over it.
func (s *Service) deploy(ctx context.Context, p Payload, async bool) (*Result, error) {
	var (
		res *Result
		err error
	)
	lockErr := s.withStackLock(ctx, stackNameForLock(p), func(ctx context.Context) error {
		res, err = s.deployUnlocked(ctx, p, async)
		return err
	})
	if lockErr != nil && err == nil {
		err = lockErr
	}
	return res, err
}

func (s *Service) deployUnlocked(ctx context.Context, p Payload, async bool) (res *Result, retErr error) {
	counter, hist, tracer := instruments()
	ctx, span := tracer.Start(ctx, "pmcluster.deploy",
		trace.WithSpanKind(trace.SpanKindInternal),
	)
	start := time.Now()

	stackName := ""
	defer func() {
		status := "ok"
		if retErr != nil {
			status = "error"
			span.RecordError(retErr)
			span.SetStatus(codes.Error, retErr.Error())
		}
		attrs := metric.WithAttributes(
			attribute.String("stack", stackName),
			attribute.String("status", status),
		)
		counter.Add(ctx, 1, attrs)
		hist.Record(ctx, float64(time.Since(start).Milliseconds()), attrs)
		span.SetAttributes(
			attribute.String("pmcluster.stack", stackName),
			attribute.String("pmcluster.status", status),
		)
		span.End()
	}()

	if p.Manifest == "" {
		return nil, fmt.Errorf("manifest: required")
	}

	out := io.Discard
	if s.Stdout != nil {
		out = s.Stdout
	}
	wf := workflow.NewWorkflow(out)

	var (
		app        *dsl.App
		ir         *manifest.IR
		rendered   []byte
		commitPins = func(context.Context) error { return nil }
		revision   int64
		steps      []string
	)

	s.Log.Info().Str("source", p.File).Msg("deploy — starting pipeline")

	wf.Add("Parsing manifest (DSL)", func(ctx context.Context) error {
		parsed, err := manifest.Parse([]byte(p.Manifest))
		if err != nil {
			return fmt.Errorf("parse manifest: %w", err)
		}
		if parsed.Platform {
			// The platform flag marks pmcluster's own stacks (infra, edge,
			// observability, backup, sso), which are rendered by the cluster
			// update pipeline from their embedded DSL manifests — never by
			// `pmcluster deploy` or the webhook. Allowing it here would let a
			// customer manifest stamp io.pmcluster.platform=true on swarm
			// services and masquerade as a platform stack.
			return fmt.Errorf("parse manifest: platform: true is reserved for pmcluster-managed platform stacks")
		}
		if p.AppName != "" {
			parsed.Name = p.AppName
		}
		if p.Version != "" {
			parsed.Version = p.Version
		}
		stackName = parsed.Name
		app = parsed
		s.Log.Info().Str("stack", app.Name).Msg("deploy — manifest parsed")
		return nil
	})
	wf.Add("Checking for app name conflicts", func(ctx context.Context) error {
		existing, err := s.Store.Stack(ctx, app.Name)
		if err != nil {
			if errors.Is(err, store.ErrStackNotFound) {
				return nil
			}
			return fmt.Errorf("lookup existing stack: %w", err)
		}
		// Duplication guard: an app name may only be deployed from ONE source
		// repo. Two different repos claiming the same app name would silently
		// overwrite each other's services, volumes and Traefik routes, so we
		// reject it. Same-repo redeploys (webhooks, sync) pass because their
		// repo_url matches the recorded one; legacy rows with an empty repo_url
		// and deploys without provenance are allowed to avoid blocking
		// pre-provenance workflows.
		if existing.RepoURL.Valid && existing.RepoURL.String != "" && p.RepoURL != "" &&
			existing.RepoURL.String != p.RepoURL {
			return fmt.Errorf("stack %q already exists from repo %q — deploy from a different app name or use the recorded source", app.Name, existing.RepoURL.String)
		}
		return nil
	})
	wf.Add("Interpolating and validating manifest", func(ctx context.Context) error {
		return manifest.InterpolateValidate(app)
	})
	// A hostname pin is rendered as `node.hostname == <value>`; a typo produces
	// a service that can never schedule and nothing says so at deploy time.
	// Checked against the live swarm here, after interpolation (which is what
	// resolves any ${var}) and before anything is recorded or applied.
	wf.Add("Checking placement hosts against the swarm", func(ctx context.Context) error {
		return s.validatePlacementHosts(ctx, app)
	})
	wf.Add("Translating to Compose (resolving configs/secrets)", func(ctx context.Context) error {
		// Build the neutral IR first so the ordered per-level deploy can
		// topologically sort services from depends_on and render each level
		// as its own compose; the full render is what gets recorded.
		built, err := manifest.BuildIR(ctx, app, s.Resolver)
		if err != nil {
			return fmt.Errorf("translate: %w", err)
		}
		if err := s.resolvePlacements(ctx, app.Name, built); err != nil {
			return fmt.Errorf("translate: %w", err)
		}
		y, commit, err := s.renderStamped(ctx, built)
		if err != nil {
			return fmt.Errorf("translate: %w", err)
		}
		ir = built
		rendered = y
		commitPins = commit
		return nil
	})
	wf.Add("Recording revision", func(ctx context.Context) error {
		// A RETRY OF A FAILED DEPLOY IS THE SAME REVISION. The rendered hash is
		// stamped only after a successful apply, so a stack that keeps failing
		// looks like drift on every reconcile pass and used to mint a revision
		// every two minutes — measured on a crash-looping service: 8 consecutive
		// revisions, ONE distinct rendered manifest, and a console panel that read
		// as twenty failed deploys.
		//
		// So: when the current revision is the failed one AND the source and the
		// render are byte-identical, record nothing and retry under the same
		// number. The success path then stamps the hash on that revision, which is
		// what it was always supposed to mean.
		if cur, cerr := s.currentFailedRevision(ctx, app.Name); cerr == nil && reusableFailedRevision(cur, string(rendered), p.Manifest) {
			revision = cur.Revision
			return nil
		}
		next, err := s.Store.NextFreeRevision(ctx, app.Name, time.Now().Unix())
		if err != nil {
			return fmt.Errorf("assign revision: %w", err)
		}
		revision = next
		payloadJSON, _ := json.Marshal(payloadEnvelope{Payload: p, Steps: steps})
		rev := &store.StackRevision{
			StackName:    app.Name,
			Revision:     revision,
			SourceYAML:   p.Manifest,
			RenderedYAML: string(rendered),
			// RenderedHash is left EMPTY up front: the revision number,
			// source YAML and audit trail are recorded now, but the hash is
			// stamped only AFTER the swarm apply succeeds (see the deploy
			// step below). A failed deploy therefore leaves the hash empty so
			// the next Sync sees a mismatch and retries.
			RenderedHash: "",
			SourceFile:   p.File,
			PayloadJSON:  sql.NullString{String: string(payloadJSON), Valid: true},
		}
		if err := s.Store.RecordDeploy(ctx, rev, p.RepoURL); err != nil {
			return fmt.Errorf("record deploy: %w", err)
		}
		if err := commitPins(ctx); err != nil {
			return err
		}
		return nil
	})
	wf.Add("Ensuring storage directories", func(ctx context.Context) error {
		mkdirAll := s.MkdirAll
		if mkdirAll == nil {
			mkdirAll = os.MkdirAll
		}
		if err := manifest.EnsureVolumeDirs(rendered, mkdirAll); err != nil {
			return err
		}
		return nil
	})
	wf.Add("Deploying stack to the swarm", func(ctx context.Context) error {
		if async {
			// Fire-and-forget: validation, conflict checks and revision
			// recording all ran synchronously above. The swarm apply (and its
			// per-level health waits) continues in the background, detached
			// from the caller so a slow stack never hits the request deadline.
			// The apply outcome is observable via the stack's services, the
			// deploy logs, telemetry, and the stack's last_error field.
			go func() {
				applyCtx := context.WithoutCancel(ctx)
				if err := s.applyToSwarm(applyCtx, app, ir, rendered, revision); err != nil {
					s.Log.Error().Err(err).Str("stack", app.Name).
						Int64("revision", revision).Msg("deploy — background apply failed")
					_, _ = s.Store.RecordStackError(applyCtx, app.Name, revision, err.Error())
					return
				}
				// Stamp the rendered hash only now that the apply succeeded.
				// A failed apply returns above and leaves the hash empty, so
				// the next Sync sees a mismatch and retries.
				if err := s.Store.SetRevisionRenderedHash(applyCtx, app.Name, revision, store.ConfigHash(string(rendered))); err != nil {
					s.Log.Error().Err(err).Str("stack", app.Name).
						Int64("revision", revision).Msg("deploy — failed to stamp rendered hash after background apply")
				}
				_, _ = s.Store.RecordStackError(applyCtx, app.Name, revision, "")
			}()
			return nil
		}
		if err := s.applyToSwarm(ctx, app, ir, rendered, revision); err != nil {
			return err
		}
		// Stamp the rendered hash only now that the apply succeeded. A failed
		// apply returned above and left the hash empty, so the next Sync sees
		// a mismatch and retries.
		return s.Store.SetRevisionRenderedHash(ctx, app.Name, revision, store.ConfigHash(string(rendered)))
	})

	// Snapshot the step names in order (all steps are added before Run) so the
	// revision records the pipeline it ran.
	steps = wf.Steps()

	if err := wf.Run(ctx); err != nil {
		// Record the failure on the stack so the console surfaces it even when
		// the caller (e.g. a fire-and-forget webhook) already got a 202.
		// app can be nil when the manifest failed to parse — nothing was
		// recorded, so there is no stack to annotate.
		if app != nil {
			_, _ = s.Store.RecordStackError(ctx, app.Name, revision, err.Error())
		}
		return nil, err
	}
	if app != nil {
		_, _ = s.Store.RecordStackError(ctx, app.Name, revision, "")
	}

	if async {
		s.Log.Info().Str("stack", app.Name).Int64("revision", revision).
			Strs("services", serviceNames(ir)).Msg("deploy — accepted, applying in background")
	} else {
		s.Log.Info().Str("stack", app.Name).Int64("revision", revision).
			Strs("services", serviceNames(ir)).Msg("deploy — completed")
	}

	return &Result{
		StackName:    app.Name,
		Revision:     revision,
		RenderedYAML: rendered,
		Changed:      true,
	}, nil
}

// Sync re-runs the deploy pipeline for an existing stack from its latest
// stored source manifest. Config()/secrets() references are resolved again
// against the DB, so edits to a stack's configs are applied to the running
// stack. This is the k8s-style reconcile: applying the stored desired state
// after the underlying inputs changed. It records a new revision.
// Sync re-applies the stack's latest revision, holding the same lock a deploy takes.
func (s *Service) Sync(ctx context.Context, stackName string) (*Result, error) {
	var (
		res *Result
		err error
	)
	lockErr := s.withStackLock(ctx, stackName, func(ctx context.Context) error {
		res, err = s.syncUnlocked(ctx, stackName)
		return err
	})
	if lockErr != nil && err == nil {
		err = lockErr
	}
	return res, err
}

func (s *Service) syncUnlocked(ctx context.Context, stackName string) (*Result, error) {
	revs, err := s.Store.ListRevisions(ctx, stackName, 1)
	if err != nil {
		telemetry.RecordReconcile(ctx, stackName, telemetry.ReconcileError)
		return nil, fmt.Errorf("load latest revision: %w", err)
	}
	if len(revs) == 0 {
		// No stored revision is a NORMAL state on a node that has the stack row and
		// not its history: a node promoted on a mirror that predates the revision, a
		// stack deployed after the last poll, or a hand-created row. Say exactly
		// that, and carry ErrRevisionNotFound so callers can tell "nothing here to
		// sync" from "this stack is broken".
		telemetry.RecordReconcile(ctx, stackName, telemetry.ReconcileSkipped)
		return nil, fmt.Errorf("stack %q has no revisions on this node — deploy it from its repository to rebuild one: %w", stackName, store.ErrRevisionNotFound)
	}
	latest := revs[0]

	// Re-translate the stored source manifest. If the rendered compose is
	// byte-identical to the latest stored revision (rendered_hash), there is
	// nothing to apply — config()/secrets() edits in the DB did not change
	// the output, so no new revision and no Docker call.
	var built *manifest.IR
	var rendered []byte
	_, built, err = manifest.ParseBuild(ctx, []byte(latest.SourceYAML), stackName, s.Resolver)
	if err == nil {
		err = s.resolvePlacements(ctx, stackName, built)
	}
	if err == nil {
		var commitPins func(context.Context) error
		rendered, commitPins, err = s.renderStamped(ctx, built)
		if err == nil {
			// Persist first-time pins (e.g. lockfile introduced on an existing
			// stack); unchanged references are a no-op.
			if cerr := commitPins(ctx); cerr != nil {
				return nil, cerr
			}
		}
	}
	// ONE QUESTION, ASKED THE SAME WAY THE UPGRADE PATH ASKS IT: is the LIVE swarm
	// running what this stack would render?
	//
	// The stored revision hash used to gate this, and it is not the authority: the hash
	// is stamped only after a SUCCESSFUL apply, so a deploy that failed leaves it empty
	// and the stored-hash test said "drifted" even when the swarm already ran exactly
	// this render — while `cluster update` asked the live labels and answered "nothing
	// to redeploy". Two paths, two answers, and one of them redeployed for nothing.
	//
	// The live label is the fact, so it decides whenever there is an engine to ask.
	// With no engine (a unit test, a CLI without a socket) nothing can be verified, and
	// the stored hash remains the only evidence there is — claiming "in sync" from a
	// comparison nobody ran would be worse than redeploying.
	storedMatch := latest.RenderedHash != "" && store.ConfigHash(string(rendered)) == latest.RenderedHash
	if err == nil && (storedMatch || s.Docker != nil) {
		inSync, reason, syncErr := stackdrift.InSync(ctx, s.Docker, stackName, rendered)
		switch {
		case syncErr != nil:
			// A transient docker error must not cause a redeploy
			// loop — treat as in sync and continue the no-op.
			s.Log.Warn().Err(syncErr).Str("stack", stackName).
				Msg("sync — live drift check failed, assuming in sync")
		case !inSync && reason == stackdrift.ReasonRolledBack:
			// Swarm rolled the last rollout back to the previous working spec.
			// Re-applying the same render would roll out, fail, roll back again
			// — forever. Surface it as an error so the reconciler records a
			// stack error and backs off; a new deploy revision retries.
			s.Log.Warn().Str("stack", stackName).
				Msg("sync — live swarm rolled back the last rollout; not re-applying")
			return nil, fmt.Errorf("live swarm rolled back the last rollout of %s (the previous working spec is running) — deploy a new revision to retry", stackName)
		case !inSync:
			s.Log.Info().Str("stack", stackName).Str("reason", reason).
				Msg("sync — live swarm drifted, re-applying")
			// Fall through to reconcileDeploy — do NOT early-return
			// the no-op.
			return s.reconcileDeploy(ctx, stackName, latest.SourceYAML)
		default:
			// No drift: the stored manifest still renders to the
			// already-deployed hash AND the live swarm matches.
			// Debug, not Info: this fires once per stack per pass, and a pass over
			// ~18 in-sync stacks every minute is 26k identical lines a day that say
			// only "nothing changed". The pass line already reports that it ran.
			s.Log.Debug().Str("stack", stackName).Int64("revision", latest.Revision).
				Msg("sync — no drift, rendered hash unchanged (nothing to apply)")
		}
		telemetry.RecordReconcile(ctx, stackName, telemetry.ReconcileInSync)
		return &Result{
			StackName:    stackName,
			Revision:     latest.Revision,
			RenderedYAML: rendered,
		}, nil
	}

	// Either the rendered hash drifted from the deployed revision (config()
	// or secrets() inputs changed) or re-translation failed outright (e.g.
	// an operator edit removed a referenced config) — both fall back to the
	// normal deploy path, which re-applies the stored source and surfaces
	// the precise error. The reconcile outcome counter below records which.
	return s.reconcileDeploy(ctx, stackName, latest.SourceYAML)
}

// reconcileDeploy applies one Sync's stored source through the normal deploy
// pipeline and records the pmcluster.reconcile.total outcome
// (applied|error), so OpenObserve can alert on a reconcile that keeps
// failing. Exactly one sample per reconcileDeploy call.
func (s *Service) reconcileDeploy(ctx context.Context, stackName, sourceYAML string) (*Result, error) {
	res, err := s.Deploy(ctx, Payload{
		AppName:  stackName,
		Manifest: sourceYAML,
	})
	status := telemetry.ReconcileApplied
	if err != nil {
		status = telemetry.ReconcileError
	}
	telemetry.RecordReconcile(ctx, stackName, status)
	return res, err
}

// applyToSwarm runs the ordered deploy for a translated stack: services are
// topologically sorted into depends_on levels (manifest.ServiceLevels) and
// deployed level-by-level, waiting for each level to become healthy before
// the next. A single level — the common case — uses the full-stack DeployStack
// path (deploy + drift-prune) unchanged. An ordered multi-level deploy deploys
// each level WITHOUT pruning (a partial compose must not remove
// not-yet-deployed siblings), then runs one drift-prune pass with the full
// stack compose so services dropped from the manifest are still removed.
// Startup ordering therefore lives in the control plane, never in a rendered
// artifact — docker stack deploy parses and ignores depends_on entirely.
//
// Per-service identity rollouts need no force update: each service carries
// its own io.pmcluster.spec_hash container label, so Swarm rolls only the
// services whose task template actually changed.
func (s *Service) applyToSwarm(ctx context.Context, app *dsl.App, ir *manifest.IR, rendered []byte, revision int64) error {
	// One registry login per deploy, before any `docker stack deploy
	// --with-registry-auth` runs: the credential is frozen into every service
	// spec the swarm writes, so the copy must be current when the FIRST level
	// is applied. A single call here covers the multi-level path too.
	if s.BeforeApply != nil {
		s.BeforeApply(ctx)
	}
	if app.BackupBeforeDeploy {
		backupErr := s.runPreDeployBackup(ctx, app.Name, revision)
		if backupErr != nil && app.StrictBackup {
			return fmt.Errorf("pre-deploy backup failed (strict_backup is set): %w", backupErr)
		}
	}

	levels, err := manifest.ServiceLevels(ir)
	if err != nil {
		return err
	}

	if len(levels) <= 1 {
		s.Log.Info().Str("app", app.Name).Strs("services", serviceNames(ir)).
			Msg("deploy stack — single level: full docker stack deploy (deploy + prune)")
		s.Log.Debug().Str("app", app.Name).Strs("services", levels[0]).
			Str("compose_yaml", string(rendered)).
			Msg("deploy stack — single level: full docker stack deploy (deploy + prune)")
		if err := s.Deployer.DeployStack(ctx, app.Name, rendered); err != nil {
			return fmt.Errorf("docker stack deploy: %w", err)
		}
	} else {
		prepared, perr := s.prepareConfigObjects(ctx, app.Name, ir)
		if perr != nil {
			return perr
		}
		images := s.newImagePinner(app.Name)
		pinner, _ := images.(*imagePinner)
		writer := s.mkWriter(ctx, prepared, images)
		for i, level := range levels {
			levelYAML, err := writer.Write(ctx, ir.Subset(level))
			if err != nil {
				return fmt.Errorf("render depends_on level %d: %w", i, err)
			}
			s.Log.Info().Str("app", app.Name).Int("level", i).Strs("services", level).
				Msg("deploy stack — deploying depends_on level (per-service stack deploy, no prune)")
			s.Log.Debug().Str("app", app.Name).Int("level", i).Strs("services", level).
				Str("compose_yaml", string(levelYAML)).
				Msg("deploy stack — per-service docker stack deploy (subset compose, no prune)")
			if err := s.Deployer.DeployStackNoPrune(ctx, app.Name, levelYAML); err != nil {
				return fmt.Errorf("docker stack deploy (depends_on level %d): %w", i, err)
			}
			s.Log.Info().Str("app", app.Name).Int("level", i).Strs("services", level).
				Msg("deploy stack — waiting for level to become healthy")
			s.Log.Debug().Str("app", app.Name).Int("level", i).Strs("services", level).
				Msg("deploy stack — waiting for level to become healthy")
			if err := s.waitLevelHealthy(ctx, app.Name, level, s.healthWait(app.HealthTimeout)); err != nil {
				return err
			}
			s.Log.Info().Str("app", app.Name).Int("level", i).Strs("services", level).
				Msg("deploy stack — level healthy")
		}
		s.Log.Info().Str("app", app.Name).Strs("services", serviceNames(ir)).
			Msg("deploy stack — all levels healthy: one drift-prune pass with the full stack compose")
		s.Log.Debug().Str("app", app.Name).
			Str("compose_yaml", string(rendered)).
			Msg("deploy stack — all levels healthy: one drift-prune pass with the full stack compose")
		if pinner != nil {
			if err := pinner.Commit(ctx); err != nil {
				return err
			}
		}
		if err := s.Deployer.PruneStack(ctx, app.Name, rendered); err != nil {
			return err
		}
	}

	_ = s.Deployer.PruneStaleContainers(ctx, app.Name, "10m")
	return nil
}

// serviceNames lists the stack's service names in manifest order, used for
// the structured info-level deploy logs.
func serviceNames(ir *manifest.IR) []string {
	names := make([]string, 0, len(ir.Services))
	for _, s := range ir.Services {
		names = append(names, s.Name)
	}
	return names
}

// deployWaitTimeout and deployWaitInterval bound how long an ordered
// per-level deploy waits for a level's services to become healthy before
// proceeding. Overridable in tests.
var (
	deployWaitTimeout  = 2 * time.Minute
	deployWaitInterval = 2 * time.Second
)

// parseHealthDuration reads a duration from a manifest field or a setting. Loose on purpose: a typo
// in a timeout must not fail a deploy that would otherwise work.
func parseHealthDuration(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// healthWaitTimeout is the manifest's override, or the built-in default — the chain without the
// cluster setting, kept because it is what the tests and callers outside a Service use.
func healthWaitTimeout(raw string) time.Duration {
	if d, ok := parseHealthDuration(raw); ok {
		return d
	}
	return deployWaitTimeout
}

// healthWait is the three-step chain for one deploy: the stack's `health_timeout`, then the cluster's
// `deploy_health_timeout`, then the built-in 2m. It is why a slow shared database does not have to be
// declared in every manifest that touches it.
func (s *Service) healthWait(raw string) time.Duration {
	if d, ok := parseHealthDuration(raw); ok {
		return d
	}
	if d, ok := parseHealthDuration(s.DeployHealthTimeout); ok {
		return d
	}
	return deployWaitTimeout
}

// levelNotReady explains a wait that ran out: for each service of the level that
// is not ready, its replica count and the newest task's own words.
//
// One sentence, and it is the difference between "a deploy timed out" and "web
// exits 1 because the Telegram webhook returns 404". Deploy errors are what an
// operator reads first, so the diagnosis belongs in the message, not only in a log
// line nobody has open.
func (s *Service) levelNotReady(ctx context.Context, stackName string, level []string) (blocked []string, why string) {
	if s.Docker == nil {
		return nil, ""
	}
	svcs, err := s.Docker.ServiceList(ctx)
	if err != nil {
		return nil, ""
	}
	byName := make(map[string]runtime.Service, len(svcs))
	for _, sv := range svcs {
		byName[sv.Name] = sv
	}
	var reasons []string
	for _, name := range level {
		full := stackName + "_" + name
		sv, ok := byName[full]
		if !ok {
			blocked = append(blocked, name)
			reasons = append(reasons, name+": not created")
			continue
		}
		if sv.RunOnce || sv.Desired == 0 || sv.Replicas >= sv.Desired {
			continue // ready, or a job that is judged elsewhere
		}
		blocked = append(blocked, name)
		reason := fmt.Sprintf("%s: %d/%d running", name, sv.Replicas, sv.Desired)
		if tasks, terr := s.Docker.ServiceTasks(ctx, sv.ID); terr == nil {
			if t, ok := failedTask(tasks); ok {
				// The state is always failed/rejected here, so naming it again reads as
				// "task failed failed": say WHAT happened, not that it is a failure.
				reason += ", task " + t.State
				if t.ExitCode != 0 {
					reason += fmt.Sprintf(" (exit %d)", t.ExitCode)
				}
				if informativeTaskError(t.Error) {
					reason += fmt.Sprintf(": %q", t.Error)
				}
			} else if t, ok := newestTask(tasks); ok {
				// Nothing has failed yet: the task is still coming up, and saying so is the
				// honest answer. (Quoting "starting" as the newest task while an earlier attempt
				// had failed is what made this line hide the real error.)
				reason += fmt.Sprintf(", newest task %s", t.State)
			}
		}
		reasons = append(reasons, reason)
	}
	return blocked, strings.Join(reasons, "; ")
}

// informativeTaskError reports whether Docker's task error says anything. A container that dies
// during startup records the literal "starting" (or "prepared"), which describes the STATE MACHINE,
// not the failure — quoting it produced `task failed: "starting"`, true and useless at once.
func informativeTaskError(errText string) bool {
	switch strings.ToLower(strings.TrimSpace(errText)) {
	case "", "starting", "prepared", "ready", "starting container", "created":
		return false
	}
	return true
}

// failedTask returns the NEWEST task that actually FAILED, which is the evidence an operator needs.
// A crash-looping service almost always has a fresh task in "starting" (or even "ready") at the moment
// the wait expires, and quoting that one hides the failure that caused the loop.
//
// The state decides, not the Error field: Docker fills Error with transition words too ("prepared",
// "starting"), and filtering on it produced "last failed task ready (\"prepared\")" — a sentence
// that contradicts itself.
func failedTask(tasks []runtime.ServiceTask) (runtime.ServiceTask, bool) {
	var best runtime.ServiceTask
	found := false
	for _, t := range tasks {
		if t.State != "failed" && t.State != "rejected" {
			continue
		}
		if !found || t.StartedAt > best.StartedAt || (t.StartedAt == best.StartedAt && t.FinishedAt > best.FinishedAt) {
			best, found = t, true
		}
	}
	return best, found
}

// newestTask returns the task that best explains the current state: the one that
// started last, so a crash-looping service reports its newest attempt rather than
// the first one that ever ran.
func newestTask(tasks []runtime.ServiceTask) (runtime.ServiceTask, bool) {
	var best runtime.ServiceTask
	found := false
	for _, t := range tasks {
		if !found || t.StartedAt > best.StartedAt {
			best, found = t, true
		}
	}
	return best, found
}

// waitLevelHealthy blocks until every service in the level is ready: a
// long-running service once Replicas >= Desired, a run-once job once its
// task reaches a terminal state (completion = ready; failure = deploy
// error, surfaced loudly). A nil Docker client (tests, standalone CLI)
// skips the wait.
func (s *Service) waitLevelHealthy(ctx context.Context, stackName string, level []string, timeout time.Duration) error {
	if s.Docker == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = deployWaitTimeout
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(deployWaitInterval)
	defer ticker.Stop()
	for {
		ready, err := s.levelReady(ctx, stackName, level)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		if time.Now().After(deadline) {
			// NAME THE BLOCKED SERVICE, NOT THE MECHANISM. This used to read
			// "waiting for depends_on level [db, web] to become ready", which an operator
			// reasonably read as "a dependency is broken" — on a stack where `web` declared no
			// depends_on at all and was simply crash-looping. The level is how the deploy
			// ORDERS services (a topological sort); it is not a diagnosis.
			//
			// SORTED, because the level comes from a map iteration and one failure must not read
			// as two different errors (that defeated the collapse in RecordStackError).
			blocked, why := s.levelNotReady(ctx, stackName, level)
			names := blocked
			if len(names) == 0 {
				names = append([]string(nil), level...)
				sort.Strings(names)
			}
			subject := strings.Join(names, ", ")
			if len(names) > 1 {
				subject = "[" + subject + "]"
			}
			base := fmt.Sprintf("timed out after %s waiting for %s to become healthy", timeout, subject)
			if why != "" {
				return fmt.Errorf("%s — %s", base, why)
			}
			return errors.New(base)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// levelReady reports whether every service in the level is healthy (or the
// level's services have not been created yet, which means not ready).
func (s *Service) levelReady(ctx context.Context, stackName string, level []string) (bool, error) {
	svcs, err := s.Docker.ServiceList(ctx)
	if err != nil {
		return false, fmt.Errorf("list services (depends_on wait): %w", err)
	}
	byName := make(map[string]runtime.Service, len(svcs))
	for _, sv := range svcs {
		byName[sv.Name] = sv
	}
	for _, name := range level {
		full := stackName + "_" + name
		sv, ok := byName[full]
		if !ok {
			return false, nil // not created yet
		}
		if sv.RunOnce {
			done, err := s.runOnceDone(ctx, full)
			if err != nil {
				return false, err
			}
			if !done {
				return false, nil
			}
			continue
		}
		// A rollout in flight is not "ready", even when the OLD task still
		// counts as running. With stop-first updates (every stateful service,
		// and every service whose spec changed in the one-time spec_hash wave)
		// the old task keeps Replicas == Desired for a moment after the update
		// is issued, and the depends_on wait used to pass right there — the
		// next level then started while this one was being replaced (measured:
		// aarma_web started during aarma_db's stop-first update and died on
		// `lookup db: no such host`). Swarm's own update state says whether the
		// rollout has converged; a rolled-back or paused update fails the
		// deploy immediately with the orchestrator's message instead of
		// polling to the timeout.
		// (run_once is handled above: Swarm leaves "paused" behind on a
		// completed one-shot task and that must not fail the deploy.)
		ust := strings.ToLower(sv.UpdateState)
		switch {
		case strings.Contains(ust, "rollback"):
			return false, fmt.Errorf("%s: swarm rolled back the update (%s)", full, strings.TrimSpace(sv.UpdateError+" "+sv.UpdateState))
		case ust == "paused":
			return false, fmt.Errorf("%s: update paused (%s)", full, strings.TrimSpace(sv.UpdateError))
		case ust == "updating":
			return false, nil
		}
		if sv.Desired > 0 && sv.Replicas < sv.Desired {
			return false, nil
		}
	}
	return true, nil
}

// runOnceDone reports whether a one-shot job is done. The rule: any ACTIVE
// task (running/new/pending/starting) means the job is (re)starting — keep
// waiting, because a fresh attempt supersedes every earlier record. With no
// active task, the NEWEST terminal task decides: "complete" = ready; a
// failed/rejected task means the deploy must stop with the task's error; a
// shutdown/removed task (stopped mid-flight, never completed) is also an
// error. This ordering is why a retried job that eventually succeeded
// ([failed, complete]) is READY, while a job that only ever failed is not.
func (s *Service) runOnceDone(ctx context.Context, fullName string) (bool, error) {
	tasks, err := s.Docker.ServiceTasks(ctx, fullName)
	if err != nil {
		return false, fmt.Errorf("list tasks for %s (depends_on wait): %w", fullName, err)
	}
	if len(tasks) == 0 {
		return false, nil
	}
	for _, t := range tasks {
		switch t.State {
		case "running", "new", "pending", "starting":
			return false, nil // an attempt is in flight — never ready yet
		}
	}
	// No active task: the newest terminal attempt decides. StartedAt breaks
	// ties by TaskID so the comparison is deterministic.
	latest := tasks[0]
	for _, t := range tasks[1:] {
		if t.StartedAt > latest.StartedAt || (t.StartedAt == latest.StartedAt && t.TaskID > latest.TaskID) {
			latest = t
		}
	}
	switch latest.State {
	case "complete":
		return true, nil
	case "failed", "rejected":
		return false, fmt.Errorf("run-once job %s failed during ordered deploy", fullName)
	case "shutdown", "removed":
		return false, fmt.Errorf("run-once job %s did not complete (task state %s)", fullName, latest.State)
	default:
		return false, nil
	}
}

// payloadEnvelope is the persisted shape of payload_json since the pipeline
// steps feature: the deploy payload plus the ordered step names. Legacy
// revisions store just the payload itself (no envelope).
type payloadEnvelope struct {
	Payload Payload  `json:"payload"`
	Steps   []string `json:"steps"`
}

// decodeStoredPayload reads a stored payload_json into (payload, steps). It
// accepts both the envelope shape ({"payload":{...},"steps":[...]}) and the
// legacy shape (the raw JSON *is* the payload). An empty or unparseable value
// yields a zero payload with no steps.
func decodeStoredPayload(raw string) (Payload, []string) {
	if raw == "" {
		return Payload{}, nil
	}
	var env payloadEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err == nil && hasJSONKey(raw, "payload") {
		return env.Payload, env.Steps
	}
	var p Payload
	if err := json.Unmarshal([]byte(raw), &p); err == nil {
		return p, nil
	}
	return Payload{}, nil
}

func hasJSONKey(raw, key string) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// Rollback re-applies a stored revision as a NEW revision so the audit
// trail records both deploys. PayloadJSON carries a rollback_of marker.
// Rollback re-applies a stored revision as a NEW revision. It takes the same stack lock a deploy does:
// it records a revision and applies it, so leaving it unlocked would have made the lock's guarantee
// true for two of the three ways a stack reaches the swarm.
func (s *Service) Rollback(ctx context.Context, stackName string, sourceRevision int64) (*Result, error) {
	var (
		res *Result
		err error
	)
	lockErr := s.withStackLock(ctx, stackName, func(ctx context.Context) error {
		res, err = s.rollbackUnlocked(ctx, stackName, sourceRevision)
		return err
	})
	if lockErr != nil && err == nil {
		err = lockErr
	}
	return res, err
}

func (s *Service) rollbackUnlocked(ctx context.Context, stackName string, sourceRevision int64) (res *Result, retErr error) {
	counter, hist, tracer := instruments()
	ctx, span := tracer.Start(ctx, "pmcluster.rollback",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("pmcluster.stack", stackName),
			attribute.Int64("pmcluster.rollback_source_revision", sourceRevision),
		),
	)
	start := time.Now()
	defer func() {
		status := "ok"
		if retErr != nil {
			status = "error"
			span.RecordError(retErr)
			span.SetStatus(codes.Error, retErr.Error())
		}
		attrs := metric.WithAttributes(
			attribute.String("stack", stackName),
			attribute.String("status", status),
			attribute.String("op", "rollback"),
		)
		counter.Add(ctx, 1, attrs)
		hist.Record(ctx, float64(time.Since(start).Milliseconds()), attrs)
		span.End()
	}()

	out := io.Discard
	if s.Stdout != nil {
		out = s.Stdout
	}
	wf := workflow.NewWorkflow(out)

	var (
		row      *store.StackRevision
		app      *dsl.App
		ir       *manifest.IR
		rendered []byte
		revision int64
	)

	wf.Add("Loading source revision", func(ctx context.Context) error {
		src, err := s.Store.Revision(ctx, stackName, sourceRevision)
		if err != nil {
			return err
		}
		row = src
		return nil
	})
	wf.Add("Re-translating source manifest", func(ctx context.Context) error {
		// Rollback re-translates the target revision's SOURCE manifest with
		// the CURRENT translator — it never re-deploys the stored rendered
		// YAML. The fresh translation is recorded as the new revision's
		// rendered artifact, so every execution path (deploy, sync, rollback)
		// follows today's rules (volume-root relocation, certresolver,
		// auto-pin, stop-first ...). A source that no longer validates under
		// the current DSL fails loudly here instead of silently deploying a
		// stale translation.
		parsed, built, err := manifest.ParseBuild(ctx, []byte(row.SourceYAML), stackName, s.Resolver)
		if err != nil {
			return fmt.Errorf("rollback source %d: %w", sourceRevision, err)
		}
		if err := s.resolvePlacements(ctx, stackName, built); err != nil {
			return fmt.Errorf("rollback source %d placement: %w", sourceRevision, err)
		}
		y, commit, err := s.renderStamped(ctx, built)
		if err != nil {
			return fmt.Errorf("rollback source %d no longer renders: %w", sourceRevision, err)
		}
		if err := commit(ctx); err != nil {
			return err
		}
		app = parsed
		ir = built
		rendered = y
		return nil
	})
	wf.Add("Recording rollback revision", func(ctx context.Context) error {
		next, err := s.Store.NextFreeRevision(ctx, stackName, time.Now().Unix())
		if err != nil {
			return fmt.Errorf("assign revision: %w", err)
		}
		revision = next
		srcPayload, _ := decodeStoredPayload(row.PayloadJSON.String)
		rolledBackPayload, _ := json.Marshal(map[string]any{
			"rollback_of": sourceRevision,
			"original":    srcPayload,
		})
		rev := &store.StackRevision{
			StackName:    stackName,
			Revision:     revision,
			SourceYAML:   row.SourceYAML,
			RenderedYAML: string(rendered),
			// RenderedHash is left EMPTY up front and stamped only after the
			// re-deploy below succeeds, matching Deploy/Sync.
			RenderedHash: "",
			PayloadJSON:  sql.NullString{String: string(rolledBackPayload), Valid: true},
		}
		if err := s.Store.RecordDeploy(ctx, rev, ""); err != nil {
			return fmt.Errorf("record rollback: %w", err)
		}
		return nil
	})
	wf.Add("Re-deploying stack from source", func(ctx context.Context) error {
		if err := s.applyToSwarm(ctx, app, ir, rendered, revision); err != nil {
			return err
		}
		// Stamp the rendered hash only now that the apply succeeded.
		return s.Store.SetRevisionRenderedHash(ctx, stackName, revision, store.ConfigHash(string(rendered)))
	})

	if err := wf.Run(ctx); err != nil {
		return nil, err
	}

	s.Log.Info().Str("stack", stackName).Int64("revision", revision).
		Int64("rollback_of", sourceRevision).
		Strs("services", serviceNames(ir)).Msg("rollback — completed")

	return &Result{
		StackName:    stackName,
		Revision:     revision,
		RenderedYAML: rendered,
		Changed:      true,
	}, nil
}

// Undeploy removes a deployed stack from the swarm and deletes its record
// (and, via the FK cascade, its revision history) from the store. It is the
// single implementation behind DELETE /api/stacks/{name} and the console's
// stack Delete button.
func (s *Service) Undeploy(ctx context.Context, stackName string) (retErr error) {
	counter, hist, tracer := instruments()
	ctx, span := tracer.Start(ctx, "pmcluster.undeploy",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("pmcluster.stack", stackName),
		),
	)
	start := time.Now()
	defer func() {
		status := "ok"
		if retErr != nil {
			status = "error"
			span.RecordError(retErr)
			span.SetStatus(codes.Error, retErr.Error())
		}
		attrs := metric.WithAttributes(
			attribute.String("stack", stackName),
			attribute.String("status", status),
			attribute.String("op", "undeploy"),
		)
		counter.Add(ctx, 1, attrs)
		hist.Record(ctx, float64(time.Since(start).Milliseconds()), attrs)
		span.End()
	}()

	if _, err := s.Store.Stack(ctx, stackName); err != nil {
		return err // ErrStackNotFound → 404 for unknown stacks (before any swarm mutation)
	}

	out := io.Discard
	if s.Stdout != nil {
		out = s.Stdout
	}
	wf := workflow.NewWorkflow(out)

	var volumes, secretNames []string

	wf.Add("Collecting stack secrets and volumes", func(ctx context.Context) error {
		if s.Docker == nil {
			return nil
		}
		names, err := s.Docker.StackSecretNames(ctx, stackName)
		if err != nil {
			return fmt.Errorf("collect stack secrets: %w", err)
		}
		vs, err := s.Docker.VolumeList(ctx, runtime.StackNamespaceLabel, stackName)
		if err != nil {
			return fmt.Errorf("collect stack volumes: %w", err)
		}
		secretNames, volumes = names, vs
		return nil
	})
	wf.Add("Removing stack services and swarm assets", func(ctx context.Context) error {
		if err := s.Deployer.RemoveStack(ctx, stackName); err != nil {
			return fmt.Errorf("docker stack rm: %w", err)
		}
		if s.Docker != nil {
			for _, v := range volumes {
				_ = s.Docker.VolumeRemove(ctx, v)
			}
			for _, n := range secretNames {
				_ = s.Docker.SecretRemove(ctx, n)
			}
		}
		return nil
	})
	wf.Add("Deleting stack record", func(ctx context.Context) error {
		if err := s.Store.DeleteStack(ctx, stackName); err != nil {
			return fmt.Errorf("delete stack record: %w", err)
		}
		return nil
	})

	if err := wf.Run(ctx); err != nil {
		return err
	}
	return nil
}

// reusableFailedRevision reports whether a failed deploy may be retried under the
// SAME revision number: only when its hash was never stamped (the apply never
// succeeded) and nothing about the deploy changed — same source, same render.
//
// Without this, a stack that fails on every reconcile pass minted a revision per
// pass: measured on a crash-looping service, 8 consecutive revisions with one
// distinct rendered manifest, and a console that read as twenty failed deploys.
func reusableFailedRevision(cur *store.StackRevision, rendered, source string) bool {
	if cur == nil || cur.RenderedHash != "" {
		return false
	}
	return rendered == cur.RenderedYAML && source == cur.SourceYAML
}

// currentFailedRevision returns the stack's current revision when its last apply
// did not succeed (empty rendered hash), or nil when there is nothing to reuse.
//
// It is what stops a failing stack from minting a revision per reconcile pass:
// a retry that changes nothing is the same revision retried, not a new deploy.
func (s *Service) currentFailedRevision(ctx context.Context, stackName string) (*store.StackRevision, error) {
	st, err := s.Store.Stack(ctx, stackName)
	if err != nil || st == nil {
		return nil, err
	}
	if st.CurrentRevision == 0 {
		return nil, nil
	}
	return s.Store.Revision(ctx, stackName, st.CurrentRevision)
}

// runPreDeployBackup records its outcome in the audit table. Returns an
// error so callers can decide whether to abort the deploy.
func (s *Service) runPreDeployBackup(ctx context.Context, stackName string, revision int64) error {
	id, err := s.Store.CreateBackup(ctx, stackName, revision)
	if err != nil {
		return fmt.Errorf("create backup record: %w", err)
	}
	if s.Backup == nil {
		_ = s.Store.FinishBackup(ctx, id, "failed", "", "no BackupTrigger configured (stacks.Service.Backup is nil)")
		backups.RecordOutcome(ctx, backups.KindPreDeploy, backups.StatusFailed)
		return fmt.Errorf("no backup trigger configured")
	}
	paths, err := s.Backup.Trigger(ctx)
	if err != nil {
		_ = s.Store.FinishBackup(ctx, id, "failed", strings.Join(paths, ","), err.Error())
		backups.RecordOutcome(ctx, backups.KindPreDeploy, backups.StatusFailed)
		return fmt.Errorf("backup trigger: %w", err)
	}
	_ = s.Store.FinishBackup(ctx, id, "succeeded", strings.Join(paths, ","), "")
	backups.RecordOutcome(ctx, backups.KindPreDeploy, backups.StatusSucceeded)
	return nil
}
