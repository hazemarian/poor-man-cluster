package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/backups"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/credentials"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/errs"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/stackdrift"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/store"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/workflow"
)

// UpdateInput carries the config-dir + build version for `cluster update`.
// Unlike Up, UpdateInput carries no TLS/domain/credential fields — those are
// read back from the persisted install state so update needs no re-bootstrap.
type UpdateInput struct {
	ConfigDir string
	// ConfigPath is the config.yaml this node was started with. The backup agent's policy is
	// written from it, and a storage node must not be left without an agent just because
	// nobody ran `backup-agent install` by hand (ADR 0008).
	ConfigPath string
	Version    string

	// Source names the caller in the apply record: "update" for an operator run
	// (`cluster update` or the API), "reconcile" for the daemon's leader-only
	// loop. Without it, a change the LOOP applied is indistinguishable from one
	// no one applied at all.
	Source string

	// Force makes Update existence-unaware AND hash-unaware: every platform
	// stack is redeployed regardless of its stored rendered hash or whether it
	// is already present in the Swarm. Used by `cluster reset` (non-destructive
	// rebuild of the Swarm side FROM the DB). Networks, credentials, secrets and
	// configs are still re-ensured idempotently.
	Force bool
}

// localHostnameFn is this node's hostname, as a seam: a test pins it to the fake swarm's node
// instead of the machine the test happens to run on.
var localHostnameFn = os.Hostname

// UpdateResult reports which configs/secrets were rotated and which stacks
// were re-deployed on this update. A no-op update (nothing changed) returns
// empty/zero results and deploys nothing.
type UpdateResult struct {
	OTelConfig     string
	OTelCreated    bool
	TraefikConfig  string
	TraefikCreated bool
	CertSecret     string
	KeySecret      string
	CertCreated    bool
	KeyCreated     bool
	EdgeConfig     string
	EdgeCreated    bool
	EdgeDeployed   bool
	StacksDeployed []string

	// PriorApply is set when this run changed nothing: it is the last run that
	// did, whoever ran it. This is what stops an operator's `cluster update`
	// from reporting "nothing happened" immediately after the reconcile loop
	// applied their upgrade.
	PriorApply *ApplyRecord

	// ConfigsChanged lists the rendered platform configs that were actually
	// created or replaced on this run — the OTel collector config, the
	// Traefik dynamic config, the observability-provision script and the edge
	// content fingerprint. Docker configs are content-addressed, so a new
	// object is minted only when the rendered bytes move (or when the object
	// was missing from the Swarm); a non-empty list therefore means a config
	// WAS swapped and any "nothing changed" summary would be a lie.
	//
	// Tracked SEPARATELY from StacksDeployed because the two axes genuinely
	// differ: the bug this field fixes was a run that replaced a rendered
	// config while re-deploying no stack, and the summary claimed the run was
	// a no-op. The json key is additive — existing consumers
	// (internal/ui/pmapi) keep reading stacks_deployed unchanged.
	ConfigsChanged []string `json:"configs_changed"`

	// NamingMigration lists what the legacy-OpenObserve cleanup changed on this
	// run (empty on a migrated or fresh cluster).
	NamingMigration []string
}

// UpdateDeps are the collaborators Update needs to reconcile an existing
// cluster: store, cipher, runtime client, deployer and output sink.
type UpdateDeps struct {
	Store    *store.Store
	Cipher   *credentials.Cipher
	Docker   runtime.Client
	Deployer StackDeployer
	Stdout   io.Writer
	// BeforeDeploy runs once, before the first stack deploy of the run: the
	// CLI applies the stored registry credential there so
	// `--with-registry-auth` has something valid to freeze. Nil is a no-op.
	BeforeDeploy func(ctx context.Context)

	// EnsureBackupAgent installs this node's hourly backup unit and policy, so a node that is
	// a storage node ends every update with a working agent (ADR 0008). Injected because
	// `internal/nodeunits` imports this package. Nil is reported, not ignored.
	EnsureBackupAgent func(out io.Writer, configPath string) error
}

// Update re-provisions the OTel collector + Traefik dynamic configs and the
// TLS cert/key, pushing only what changed into Docker, and re-deploying only
// the stack(s) whose rendered content moved.
//
// It first syncs the platform config templates into the store to the current
// build version — the DB is the single source of truth, so stale rows are
// refreshed from the embedded defaults and console edits at the current
// version are preserved. It never re-bootstraps credentials and never resets
// volumes. It is content-aware end to end: each stack's freshly rendered
// compose is hashed and compared against the stored rendered_hash, so an
// unchanged stack is not redeployed (a no-op update is just a report).
func Update(ctx context.Context, deps UpdateDeps, in UpdateInput) (*UpdateResult, error) {
	if deps.BeforeDeploy != nil {
		deps.BeforeDeploy(ctx)
	}
	out := io.Discard
	if deps.Stdout != nil {
		out = deps.Stdout
	}
	// Every degradation in this file is reported as a "⚠" line and then the
	// run carries on — 29 sites, all of them writing here. Tee them so the
	// apply record can keep them: the reconcile loop runs unattended, so a
	// warning nobody watched used to be a warning nobody would ever know.
	warnings := &warningSink{dst: out}
	out = warnings
	res := &UpdateResult{}

	var (
		state     tlsState
		domain    string
		render    RenderInput
		sso       ssoState
		ssoSecret string

		// swarmChanged is set when the live Swarm cluster ID differs from the
		// stored one (or is unset) — a wiped + re-initialised Swarm. It forces
		// a full redeploy of every platform stack this run.
		swarmChanged bool
	)

	wf := workflow.NewWorkflow(out)
	var migrated []string

	wf.Add("Preflight: Docker reachable, Swarm active", func(ctx context.Context) error {
		return Preflight(ctx, deps.Docker)
	})

	wf.Add("Detecting swarm identity (wipe detection)", func(ctx context.Context) error {
		if deps.Docker == nil || deps.Store == nil {
			return nil
		}
		live, err := deps.Docker.SwarmID(ctx)
		if err != nil {
			// Best-effort: an unreadable swarm ID is not fatal — it only
			// means wipe detection is skipped for this run.
			fmt.Fprintf(out, "  ⚠ could not read swarm ID (%v) — skipping wipe detection\n", err)
			return nil
		}
		stored := deps.Store.SettingDefault(ctx, settingSwarmID, "")
		if live != "" && live != stored {
			swarmChanged = true
			fmt.Fprintf(out, "  ▶ swarm identity changed (%s → %s) — forcing full redeploy\n", stored, live)
			if err := deps.Store.SetSetting(ctx, settingSwarmID, live); err != nil {
				return fmt.Errorf("persist swarm_id: %w", err)
			}
		}
		return nil
	})

	wf.Add("Syncing platform config templates into the store", func(ctx context.Context) error {
		syncRes, err := SyncPlatformConfigs(ctx, deps.Store, in.Version)
		if err != nil {
			return err
		}
		for _, n := range syncRes.Created {
			fmt.Fprintf(out, "  ✓ %s recorded in store\n", n)
		}
		for _, n := range syncRes.Updated {
			fmt.Fprintf(out, "  ✓ %s updated in store\n", n)
		}
		return nil
	})

	wf.Add("Loading persisted install state (domain, TLS, credentials)", func(ctx context.Context) error {
		if deps.Store == nil {
			return fmt.Errorf("update requires a store (config_dir must be initialised via `pmcluster init`)")
		}
		var err error
		state, err = loadTLSSettings(ctx, deps.Store)
		if err != nil {
			return err
		}
		domain = deps.Store.SettingDefault(ctx, settingDomain, "")
		if domain == "" {
			return fmt.Errorf("no persisted domain found — run `cluster up` before `cluster update`")
		}
		return nil
	})

	wf.Add("Loading SSO settings + cookie secret", func(ctx context.Context) error {
		var err error
		sso, err = loadSSOSettings(ctx, deps.Store)
		if err != nil {
			return err
		}
		if err := sso.validate(); err != nil {
			return err
		}
		ssoSecret = ""
		if sso.Enabled {
			cookieCred, err := deps.Store.Credential(ctx, "sso_cookie_secret")
			switch {
			case errors.Is(err, store.ErrCredentialNotFound):
				// SSO enabled on a cluster whose bootstrap predates the
				// credential — self-heal by minting it now (idempotent).
				mgr := &CredentialsManager{Store: deps.Store, Cipher: deps.Cipher, Docker: deps.Docker, Deployer: deps.Deployer}
				mc, cerr := mgr.Ensure(ctx, "sso_cookie_secret")
				if cerr != nil {
					return fmt.Errorf("bootstrap sso_cookie_secret (SSO enabled): %w", cerr)
				}
				ssoSecret = mc.Password
			case err != nil:
				return fmt.Errorf("load sso_cookie_secret credential (SSO enabled): %w", err)
			default:
				plain, derr := deps.Cipher.Decrypt(cookieCred.PasswordCiphertext)
				if derr != nil {
					return fmt.Errorf("decrypt sso_cookie_secret: %w", derr)
				}
				ssoSecret = string(plain)
			}
		}
		return nil
	})

	wf.Add("Ensuring the in-cluster SeaweedFS backup credential", func(ctx context.Context) error {
		if _, err := deps.Store.Credential(ctx, "seaweedfs_admin"); errors.Is(err, store.ErrCredentialNotFound) {
			// Mint the SeaweedFS S3 credential on clusters whose bootstrap
			// predates the in-cluster backup store, so this render enables it
			// (idempotent; the swarm secret is created alongside).
			mgr := &CredentialsManager{Store: deps.Store, Cipher: deps.Cipher, Docker: deps.Docker, Deployer: deps.Deployer}
			if _, cerr := mgr.Ensure(ctx, "seaweedfs_admin"); cerr != nil {
				return fmt.Errorf("bootstrap seaweedfs_admin: %w", cerr)
			}
		} else if err != nil {
			return fmt.Errorf("load seaweedfs_admin credential: %w", err)
		}
		return nil
	})

	// Runs BEFORE the credential is loaded, so a cluster still holding the
	// pre-Parseable names converges on this update instead of the load step
	// failing. Idempotent: a migrated (or fresh) cluster is a no-op.
	wf.Add("Migrating legacy observability naming", func(ctx context.Context) error {
		rep, err := MigrateObservabilityNaming(ctx, deps.Store, deps.Docker)
		if err != nil {
			return err
		}
		// The workflow has no output channel (steps report by name), so the
		// detail rides out on UpdateResult for the CLI's summary block.
		if rep.CredentialRenamed {
			migrated = append(migrated, "credential openobserve_admin -> observability_admin (password preserved)")
		}
		for _, s := range rep.SettingsRenamed {
			migrated = append(migrated, "setting "+s)
		}
		for _, s := range rep.SecretsRemoved {
			migrated = append(migrated, "removed stale swarm secret "+s)
		}
		return nil
	})

	wf.Add("Loading observability credentials", func(ctx context.Context) error {
		observCred, err := deps.Store.Credential(ctx, "observability_admin")
		if err != nil {
			return fmt.Errorf("load observability_admin credential (run `cluster up` first): %w", err)
		}
		observPass, err := deps.Cipher.Decrypt(observCred.PasswordCiphertext)
		if err != nil {
			return fmt.Errorf("decrypt observability_admin password: %w", err)
		}
		logsDays, metricsDays, tracesDays := loadObservabilityRetention(ctx, deps.Store)
		s3b := loadBackupS3(ctx, deps.Store)
		objStore, objStoreErr := loadObjectStore(ctx, deps.Docker, deps.Store, deps.Cipher)
		if objStoreErr != nil {
			return objStoreErr
		}
		render = RenderInput{
			Domain:                         domain,
			ObservabilityAdminEmail:        observCred.Username,
			ObservabilityAdminPassword:     string(observPass),
			ObservabilityBasicAuth:         observabilityBasicAuth(observCred.Username, string(observPass)),
			ACMEEmail:                      state.ACMEEmail,
			ConfigDir:                      in.ConfigDir,
			ConfigStore:                    deps.Store,
			DataDir:                        filepath.Dir(in.ConfigDir),
			VolumeRoot:                     effectiveVolumeRoot(deps.Store.SettingDefault(ctx, SettingVolumeRoot(), "")),
			BackupDir:                      backupRootDir(),
			EdgeImage:                      EdgeImageFor(),
			EdgeLoginDisabled:              loadEdgeLoginDisabled(ctx, deps.Store),
			LogLevel:                       LoadLogLevel(ctx, deps.Store),
			BackupRetentionDays:            LoadBackupRetentionDays(ctx, deps.Store),
			BackupCron:                     LoadBackupCron(ctx, deps.Store),
			LeaderNode:                     LeaderNode(ctx, deps.Docker),
			ObservabilityNode:              ObservabilityNode(ctx, deps.Store),
			BackupNode:                     BackupPlacement(ctx, deps.Store, deps.Docker),
			ManagedSecretNames:             managedSecretNames(ctx, deps.Store),
			ObservabilityLogsRetentionDays: logsDays, ObservabilityMetricsRetentionDays: metricsDays, ObservabilityTracesRetentionDays: tracesDays,
			BackupS3:        s3b,
			Store:           objStore,
			SSOEnabled:      sso.Enabled,
			SSOCookieSecret: ssoSecret,
			SSOClientID:     sso.ClientID,
			SSOClientSecret: sso.ClientSecret,
			SSOGitHubOrg:    sso.GitHubOrg,
			SSOGitHubRepos:  sso.GitHubRepos,
			SSOCookieExpire: sso.CookieExpire,
		}
		hostCerts, err := loadHostCertEntries(ctx, deps.Store, domain)
		if err != nil {
			return err
		}
		render.HostCerts = hostCerts
		return nil
	})

	wf.Add("Ensuring storage root directories exist", func(ctx context.Context) error {
		// These dirs are created at `cluster up` time for the volume root in
		// effect at that moment; a post-up volume_root change leaves the new
		// root missing and bind mounts get rejected ("bind source path does
		// not exist"). Re-create them on every update so operators can move
		// the storage root without manual mkdir + service --force.
		if err := ensureStorageDirs(render.VolumeRoot); err != nil {
			return err
		}
		if err := ensureStorageDirs(backupRootDir()); err != nil {
			return err
		}
		return verifyVolumeRootMounted(render.VolumeRoot)
	})

	wf.Add("Ensuring platform host directories (bind sources)", func(ctx context.Context) error {
		// The same class of failure as the storage roots above: a bind mount
		// whose host source does not exist is rejected by Swarm at task
		// creation (`bind source path does not exist: /var/stack/nodestat`),
		// which is how the collector sat at 0/1 on nodes that had never run the
		// node-stats code. A path the platform cannot create is a WARNING here,
		// not a fatal: every other stack in this reconcile is healthy and
		// aborting the run would leave them unrepaired. The warning names the
		// path and the reason, and reaches the apply record through the sink.
		// render.VolumeRoot, not the default: the collector's bind source is rendered
		// from the same value, so the mkdir and the mount cannot disagree.
		if err := ensurePlatformHostDirs(render.VolumeRoot); err != nil {
			fmt.Fprintf(out, "  ⚠ %v\n", err)
			return nil
		}
		for _, dir := range platformHostDirs(render.VolumeRoot) {
			fmt.Fprintf(out, "  ✓ %s ready\n", dir)
		}
		return nil
	})

	wf.Add("Ensuring overlay networks", func(ctx context.Context) error {
		// External overlay networks (traefik-net, monitoring-net) are created
		// only by `cluster up`; a wiped Swarm loses them even though the store
		// survived. Re-ensure them here so a self-healing update can recreate
		// them before any stack deploy references them.
		if deps.Docker == nil {
			return nil
		}
		created, err := EnsureBundledNetworks(ctx, deps.Docker)
		if err != nil {
			return fmt.Errorf("ensure networks: %w", err)
		}
		for _, n := range created {
			fmt.Fprintf(out, "  ✓ network %s created\n", n)
		}
		return nil
	})

	wf.Add("Ensuring managed credentials + swarm secrets", func(ctx context.Context) error {
		// Re-materialize every managed credential's Swarm secret from the DB
		// ciphertext before the stack reconcile. A wiped Swarm loses the
		// Raft-replicated secrets even though the store still holds the
		// ciphertext — deploy would otherwise fail with "secret not found".
		// EnsureMaterialized only re-creates a MISSING secret; it never rotates
		// or changes an existing value (edge_api_token included).
		if deps.Docker == nil {
			return nil
		}
		mgr := &CredentialsManager{Store: deps.Store, Cipher: deps.Cipher, Docker: deps.Docker, Deployer: deps.Deployer}
		for _, spec := range bootstrapSpecs() {
			created, err := mgr.EnsureMaterialized(ctx, spec.name)
			if err != nil {
				return fmt.Errorf("materialize %s: %w", spec.name, err)
			}
			if created {
				fmt.Fprintf(out, "  ✓ re-materialized swarm secret %s (from DB ciphertext)\n", spec.swarmSecretName)
			}
		}
		// Stale-era credential from the pre-SeaweedFS MinIO store. Harmless if
		// absent; re-materialize its secret if the row survived the wipe.
		if created, err := ensureLegacyPlainSecret(ctx, deps, "minio_root_password", "minio_root_password"); err != nil {
			return fmt.Errorf("materialize minio_root_password: %w", err)
		} else if created {
			fmt.Fprintf(out, "  ✓ re-materialized swarm secret minio_root_password\n")
		}
		return nil
	})

	wf.Add("Repairing swarm configs/secrets from the DB index (rebuild-on-missing)", func(ctx context.Context) error {
		if deps.Docker == nil {
			return nil
		}
		// Configs: every DB row is materialized into a content-addressed
		// swarm config (<name>_<sha8>). If the object is missing (swarm lost
		// it, or it was created before the swarm-first era) it is rebuilt
		// from the DB value — the DB is the index AND holds the value.
		cfgs, err := deps.Store.ListConfigs(ctx, "", "")
		if err != nil {
			return fmt.Errorf("list configs for swarm repair: %w", err)
		}
		repairedConfigs := 0
		for _, c := range cfgs {
			target := store.SwarmConfigName(c.Name, c.Hash)
			exists, err := deps.Docker.ConfigExists(ctx, target)
			if err != nil {
				fmt.Fprintf(out, "  ⚠ config %s: check swarm object: %v\n", c.Name, err)
				continue
			}
			if exists {
				continue
			}
			if err := deps.Docker.ConfigCreate(ctx, runtime.ConfigSpec{
				Name: target,
				Data: []byte(c.Content),
				Labels: map[string]string{
					pmclusterLabel:        "true",
					"pmcluster.base":      c.Name,
					"pmcluster.data_hash": c.Hash,
				},
			}); err != nil {
				fmt.Fprintf(out, "  ⚠ config %s: rebuild swarm object %s: %v\n", c.Name, target, err)
				continue
			}
			repairedConfigs++
		}
		if repairedConfigs > 0 {
			fmt.Fprintf(out, "  ▶ rebuilt %d missing swarm config(s) from the DB index\n", repairedConfigs)
		}
		// Secrets: same rule — every DB row whose swarm secret is missing is
		// rebuilt from the stored (encrypted-at-rest, plaintext-recovered by
		// the caller) value. Secrets are Raft-replicated too, so a lost
		// leader must not lose a secret.
		secs, err := deps.Store.ListSecrets(ctx, "", "")
		if err != nil {
			return fmt.Errorf("list secrets for swarm repair: %w", err)
		}
		repairedSecrets := 0
		for _, s := range secs {
			target := store.SwarmSecretName(s.Name, s.Hash)
			exists, err := deps.Docker.SecretExists(ctx, target)
			if err != nil {
				fmt.Fprintf(out, "  ⚠ secret %s: check swarm object: %v\n", s.Name, err)
				continue
			}
			if exists {
				continue
			}
			// ListSecrets deliberately omits the ciphertext (a list is not a
			// value), so the payload has to be read per row. Decrypting the
			// list projection decrypted an empty slice and reported every
			// missing mirror as "ciphertext not recoverable" — a false alarm
			// that also meant this repair never rebuilt a single secret.
			row, err := deps.Store.Secret(ctx, s.Name)
			if err != nil {
				fmt.Fprintf(out, "  ⚠ secret %s: read stored value: %v\n", s.Name, err)
				continue
			}
			plain, err := deps.Cipher.Decrypt(row.Payload)
			if err != nil {
				fmt.Fprintf(out, "  ⚠ secret %s: cannot rebuild swarm object (ciphertext not recoverable: %v) — re-supply the value and re-mirror it: pmcluster secret heal\n", s.Name, err)
				continue
			}
			if err := deps.Docker.SecretCreate(ctx, runtime.SecretSpec{
				Name: target,
				Data: []byte(plain),
				Labels: map[string]string{
					pmclusterLabel:        "true",
					"pmcluster.base":      s.Name,
					"pmcluster.data_hash": s.Hash,
				},
			}); err != nil {
				fmt.Fprintf(out, "  ⚠ secret %s: rebuild swarm object %s: %v\n", s.Name, target, err)
				continue
			}
			repairedSecrets++
		}
		if repairedSecrets > 0 {
			fmt.Fprintf(out, "  ▶ rebuilt %d missing swarm secret(s) from the DB index\n", repairedSecrets)
		}
		return nil
	})

	wf.Add("TLS certificate (ACME or stored cert/key)", func(ctx context.Context) error {
		if render.ACMEEmail != "" {
			return nil
		}
		if state.CertPath == "" || state.KeyPath == "" {
			return fmt.Errorf("TLS is not ACME (no ACME email) but no cert/key paths are persisted — run `cluster up` with --cert/--key (or --acme-email) before `cluster update`")
		}
		certName, certCreated, err := EnsureVersionedSecretFromFile(ctx, deps.Docker, deps.Store, "cert", state.CertPath)
		if err != nil {
			return fmt.Errorf("ensure cert secret: %w", err)
		}
		keyName, keyCreated, err := EnsureVersionedSecretFromFile(ctx, deps.Docker, deps.Store, "key", state.KeyPath)
		if err != nil {
			return fmt.Errorf("ensure key secret: %w", err)
		}
		res.CertSecret, res.KeySecret = certName, keyName
		res.CertCreated, res.KeyCreated = certCreated, keyCreated
		render.CertSecretName, render.KeySecretName = certName, keyName
		warnSiteCertExpiry(ctx, deps.Store, domain, deps.Stdout)
		return nil
	})

	wf.Add("Rendering OTel + Traefik + edge configs (content-aware)", func(ctx context.Context) error {
		rendered, err := EnsureRenderedConfigs(ctx, deps.Docker, &render, in.Version)
		if err != nil {
			return err
		}
		res.OTelConfig = rendered["pmcluster_otel_config"].Name
		res.OTelCreated = rendered["pmcluster_otel_config"].Created
		res.TraefikConfig = rendered["pmcluster_traefik_dynamic"].Name
		res.TraefikCreated = rendered["pmcluster_traefik_dynamic"].Created

		// Record EVERY replaced rendered config, in the canonical
		// RenderedConfigs() order so the summary text is stable run to run.
		// The CLI used to print only the OTel + Traefik outcomes, so a
		// replaced observability-provision script (or any other config) was
		// invisible — which is how a run that swapped a config still managed
		// to end with "nothing to redeploy".
		for _, rc := range RenderedConfigs() {
			if o, ok := rendered[rc.Logical]; ok && o.Created {
				res.ConfigsChanged = append(res.ConfigsChanged, rc.Logical)
			}
		}

		edgeName, edgeCreated, err := ensureEdgeConfig(ctx, deps.Docker, in.Version, render)
		if err != nil {
			return err
		}
		res.EdgeConfig, res.EdgeCreated = edgeName, edgeCreated
		if edgeCreated {
			res.ConfigsChanged = append(res.ConfigsChanged, "pmcluster_edge")
		}
		return nil
	})

	// Self-heal the RENDERED stacks' secret/config mounts (rebuild-on-missing).
	// The DB-index repair pass above covers DB rows, but a Swarm secret or
	// config that a RENDERED platform stack references can be deleted by hand
	// while the rendered hash stays unchanged — so the reconcile step below
	// would never redeploy the stack, and the missing mount would never come
	// back. This pass renders the platform stacks with their FINAL
	// versioned secret/config names (only known after the TLS + config steps
	// above) and re-creates every referenced mount that is missing in the Swarm:
	// managed credentials via EnsureMaterialized, user secrets/configs from the
	// DB. Each repair is logged.
	wf.Add("Self-healing rendered secret/config mounts (rebuild-on-missing)", func(ctx context.Context) error {
		if deps.Docker == nil || deps.Store == nil {
			return nil
		}
		rendered, err := renderPlatformConfigs(render)
		if err != nil {
			return err
		}
		mgr := &CredentialsManager{Store: deps.Store, Cipher: deps.Cipher, Docker: deps.Docker, Deployer: deps.Deployer}
		for stack, content := range rendered {
			cfgRefs, secRefs := parseComposeMountRefs(content)
			for _, name := range cfgRefs {
				if repaired, err := repairMissingConfig(ctx, deps, name); err != nil {
					fmt.Fprintf(out, "  ⚠ config %s (from %s): %v\n", name, stack, err)
				} else if repaired {
					fmt.Fprintf(out, "  ✓ re-created missing swarm config %s (referenced by %s)\n", name, stack)
				}
			}
			for _, name := range secRefs {
				if repaired, err := repairMissingSecret(ctx, deps, mgr, name); err != nil {
					fmt.Fprintf(out, "  ⚠ secret %s (from %s): %v\n", name, stack, err)
				} else if repaired {
					fmt.Fprintf(out, "  ✓ re-created missing swarm secret %s (referenced by %s)\n", name, stack)
				}
			}
		}
		return nil
	})

	wf.Add("Reconciling platform stacks (rendered content vs stored hash)", func(ctx context.Context) error {
		// A configured offsite destination must actually exist before the
		// backup stack is deployed against it. Checked here, at the moment the
		// operator applies settings, because the alternative is what happened
		// in production: a deleted bucket failed the offsite copy of every
		// scheduled run while the audit table still reported success.
		if err := checkBackupOffsite(ctx, deps); err != nil {
			return err
		}

		// Render all six platform configs with the fully-populated render
		// (config names + cert secrets substituted) so the snapshots are
		// valid YAML and comparable across runs.
		rendered, err := renderPlatformConfigs(render)
		if err != nil {
			return err
		}

		// Per-stack re-deploy decision: hash the freshly rendered compose and
		// compare it with the stored rendered_hash of the matching config row.
		// Any change in the stack template, the versioned Docker config name it
		// mounts, the edge image tag, or the TLS secret names it references
		// shows up here — the DB hash is the single source of truth.
		//
		// Existence-aware: an unchanged hash alone is NOT sufficient — the
		// stack must also actually exist in the Swarm. A wiped Swarm loses the
		// services even though the store's rendered_hash is unchanged, so a
		// missing stack is redeployed regardless of the hash. A Force run (or a
		// detected swarm-identity change) skips both checks and redeploys
		// everything.
		forceAll := in.Force || swarmChanged
		var redeploy []stackName
		reasons := map[stackName]string{}
		// prevRender is the last render pmcluster stored for each stack. The
		// collector's placement is compared against it after a deploy: a
		// constraint change rewrites the spec but does not move a running task.
		prevRender := map[stackName][]byte{}
		order := []stackName{StackObservability, StackInfra, StackEdge, StackBackup}
		if sso.Enabled {
			order = append(order, StackSSO)
		}
		for _, s := range order {
			cfgName := string(s) + "-stack"
			fresh := rendered[cfgName]
			row, err := deps.Store.Config(ctx, cfgName)
			if err != nil && !errors.Is(err, errs.ErrConfigNotFound) {
				return fmt.Errorf("read rendered hash for %s: %w", cfgName, err)
			}
			if row != nil {
				prevRender[s] = []byte(row.RenderedContent)
			}
			switch {
			case len(composeServices(fresh)) == 0:
				// A platform stack can legitimately render no services — the backup
				// stack on a cluster with neither an object store nor a data
				// directory. There is nothing to deploy and nothing to remember, and
				// recording a hash for an empty document made every later update
				// report "deployed" for a stack that has no services at all.
				//
				// BUT an empty render over a LIVE stack means the render just lost its
				// last service — a retired one. Skipping there leaves it running
				// forever: measured on solo, where `backup` rendered nothing after
				// `control-plane-backup` was deleted from the template and the service
				// stayed 1/1 across the update that removed it. The render is the
				// statement of what should exist, so an empty one removes the stack.
				pruned, err := pruneEmptyPlatformStack(ctx, out, deps.Docker, deps.Deployer, s, fresh)
				if err != nil {
					return err
				}
				if pruned {
					res.StacksDeployed = append(res.StacksDeployed, string(s))
				}
				continue
			case forceAll:
				reasons[s] = "forced"
			case row == nil || row.RenderedHash != store.ConfigHash(string(fresh)):
				reasons[s] = "content changed"
			default:
				inSync, why, syncErr := stackdrift.InSync(ctx, deps.Docker, string(s), fresh)
				if syncErr != nil {
					// A Docker error means the live state cannot be compared —
					// assume in sync so a flaky API never triggers a redeploy
					// (and thus never an infinite loop).
					continue
				}
				if inSync {
					continue
				}
				reasons[s] = why
			}
			redeploy = append(redeploy, s)
		}

		// Deploy changed stacks first. Each stack's rendered snapshot
		// (rendered_content + rendered_hash) is stamped into the store only
		// AFTER its deploy succeeds — so a failed deploy leaves the stored
		// hash stale and the NEXT update retries the deploy.
		redeployed := map[string]bool{}
		for _, s := range redeploy {
			fmt.Fprintf(out, "  ▶ %s %s → re-deploying\n", string(s), reasons[s])
			if err := deployStack(ctx, out, deps.Deployer, s, render); err != nil {
				return err
			}
			if s == StackObservability {
				forceCollectorIfPlacementChanged(ctx, out, deps.Docker, prevRender[s], rendered[string(s)+"-stack"])
			}
			res.StacksDeployed = append(res.StacksDeployed, string(s))
			if s == StackEdge {
				res.EdgeDeployed = true
			}
			cfgName := string(s) + "-stack"
			if content, ok := rendered[cfgName]; ok {
				if err := deps.Store.SetRendered(ctx, cfgName, string(content)); err != nil &&
					!errors.Is(err, errs.ErrConfigNotFound) {
					return fmt.Errorf("store rendered config %s: %w", cfgName, err)
				}
			}
			redeployed[cfgName] = true
		}

		// Snapshot the unchanged rendered configs (rendered_content +
		// rendered_hash) so the console reads them back and the next update
		// has a baseline to compare against. Runs after the deploy loop so a
		// failed deploy never leaves a stale hash.
		for name, content := range rendered {
			if redeployed[name] {
				continue
			}
			if err := deps.Store.SetRendered(ctx, name, string(content)); err != nil && !errors.Is(err, errs.ErrConfigNotFound) {
				return fmt.Errorf("store rendered config %s: %w", name, err)
			}
		}

		// Honest summary. Before this, anything that did not move a STACK
		// printed a blanket "No rendered content changed — nothing to
		// redeploy", even when a rendered config had in fact been replaced.
		// An operator then read a swapped config as a no-op. The two axes are
		// reported separately so "nothing happened" can only mean nothing.
		cfgCount := len(res.ConfigsChanged)
		switch {
		case len(redeploy) > 0 && cfgCount > 0:
			fmt.Fprintf(out, "  ▶ re-deployed %d stack(s) and replaced %d rendered config(s): %s\n",
				len(redeploy), cfgCount, strings.Join(res.ConfigsChanged, ", "))
		case len(redeploy) > 0:
			fmt.Fprintf(out, "  ▶ re-deployed %d stack(s); no rendered configs replaced\n", len(redeploy))
		case cfgCount > 0:
			fmt.Fprintf(out, "  ▶ no stacks re-deployed, but %d rendered config(s) replaced: %s\n",
				cfgCount, strings.Join(res.ConfigsChanged, ", "))
		default:
			// Nothing moved in THIS run. The reconcile loop runs this same
			// pipeline with its output discarded, so an upgrade can already be
			// applied by the time an operator runs this — and a bare "nothing
			// to redeploy" then contradicts the live Swarm. Name the apply that
			// did happen, and who did it.
			if prior := LoadApplyRecord(ctx, deps.Store); prior != nil {
				res.PriorApply = prior
				fmt.Fprintf(out, "  ▶ nothing to redeploy in this run; %s\n", prior.Line())
			} else {
				fmt.Fprintf(out, "  ▶ no stacks re-deployed and no configs replaced — nothing to redeploy.\n")
			}
		}
		return nil
	})

	wf.Add("Garbage-collecting stale platform configs", func(ctx context.Context) error {
		// The GC inside EnsureConfig runs during the render step, BEFORE the
		// reconcile above re-points each stack at its new config — so the
		// previous content-addressed object is still mounted by a live service
		// and Docker refuses to remove it. Re-run the GC here, after the
		// stacks have been re-deployed, so the old objects are finally
		// released and don't accumulate forever.
		if deps.Docker == nil {
			return nil
		}
		for _, base := range []struct{ base, keep string }{
			{"pmcluster_otel_config", res.OTelConfig},
			{"pmcluster_traefik_dynamic", res.TraefikConfig},
			{"pmcluster_edge", res.EdgeConfig},
		} {
			if base.keep == "" {
				continue
			}
			if err := gcManagedConfigs(ctx, deps.Docker, base.base, base.keep); err != nil {
				fmt.Fprintf(out, "  ⚠ GC %s: %v\n", base.base, err)
			}
		}
		return nil
	})

	wf.Add("Ensuring storage-node labels match the storage_nodes setting", func(ctx context.Context) error {
		if deps.Docker == nil {
			return nil
		}
		nodes, err := deps.Docker.NodeList(ctx)
		if err != nil {
			return fmt.Errorf("list swarm nodes: %w", err)
		}
		// The leader runs the edge (console/API/webhooks) and MUST therefore be
		// a storage node: otherwise a manual `backup create` finds no local
		// offen agent. That invariant is one-directional. Losing leadership is
		// NOT a reason to leave storage_nodes — a manager that stops leading is
		// still a manager, and an election is not consent to move the backup
		// agent (tonight's incident: leadership moved from node-4-m to
		// node-5-m and the apply removed the former leader).
		leaderHost := ""
		for _, n := range nodes {
			if n.IsLeader {
				leaderHost = n.Hostname
				break
			}
		}
		// Default platform_node to the leader. On an all-manager swarm
		// the `node.role == manager` fallback constraint constrains NOTHING, so
		// the platform stack (observability_openobserve, edge_pmcluster-edge)
		// can land on a tiny 1-core node, OOM/crash-loop and starve the Raft
		// leader. Pinning platform services to the leader (the API host) keeps
		// them on a node that can serve them. An operator-set value is left
		// untouched.
		//
		// NOT an early return when the setting is empty. It used to be, and that quietly
		// disabled the whole function on every cluster that never designated a storage node
		// — which is every fresh install: the leader rule below (and the label stamping that
		// makes `doctor`'s backup-coverage check agree) sat AFTER the return and never ran.
		// Measured on solo: one manager, hourly verified backups, `storage_nodes` empty,
		// no `pmcluster.storage` label, and a failing coverage check that read like
		// "your data is not backed up" while it was. An empty setting means "nothing
		// designated yet", not "designation disabled" — the prune and adoption passes below
		// are all no-ops on an empty value, so falling through is safe.
		raw := deps.Store.SettingDefault(ctx, SettingStorageNodes(), "")
		// A storage node must be a MANAGER. Only a manager can read the control
		// plane — settings, credentials, the stack list — and the backup agent on a
		// worker cannot even ship (measured: its policy file carries no S3
		// credentials). Roles change out of band, though: `docker node demote` can
		// drop a storage node to worker at any time, so the CLI guard is not enough.
		// This reconciliation is what keeps the invariant true. It is a ROLE rule:
		// a manager that stops leading is still a manager, and stays a storage
		// node until the operator says otherwise.
		if pruned, dropped := pruneNonManagerStorageNodes(raw, nodes); len(dropped) > 0 {
			raw = pruned
			if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), raw); err != nil {
				return fmt.Errorf("persist storage_nodes: %w", err)
			}
			for _, host := range dropped {
				fmt.Fprintf(out, "  ⚠ %s is a WORKER — removed from storage_nodes and its storage label cleared. "+
					"Storage nodes must be managers (they read settings, credentials and the stack list; their backup agent ships offsite). "+
					"Move any stateful stack off it: pmcluster stack move <stack> --to <manager>\n", host)
				for _, n := range nodes {
					if n.Hostname == host {
						if err := deps.Docker.SetNodeLabel(ctx, n.ID, runtime.StorageNodeLabel, ""); err != nil {
							fmt.Fprintf(out, "  ⚠ could not clear the storage label on %s (%v)\n", host, err)
						}
						break
					}
				}
			}
		}
		if leaderHost != "" && !containsStorageNode(splitStorageNodes(raw), leaderHost) {
			// appendStorageNode, not raw+","+host: the empty case is the common one (a fresh
			// install), and it used to persist ",solo-host" — a leading comma in a setting
			// the console shows verbatim.
			raw = appendStorageNode(raw, leaderHost)
			if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), raw); err != nil {
				return fmt.Errorf("persist storage_nodes: %w", err)
			}
			fmt.Fprintf(out, "  ⚠ the leader %s must be a storage node (the backup agent runs there) — added to storage_nodes (the next reconcile re-deploys the backup stack)\n", leaderHost)
		}
		for _, want := range splitStorageNodes(raw) {
			for _, n := range nodes {
				if n.Hostname == want {
					if err := deps.Docker.SetNodeLabel(ctx, n.ID, runtime.StorageNodeLabel, "true"); err != nil {
						fmt.Fprintf(out, "  ⚠ could not label storage node %s (%v)\n", want, err)
					}
					break
				}
			}
		}
		// A node carrying the storage label but missing from storage_nodes is
		// an operator request — `pmcluster join --storage-node` can only stamp
		// the swarm-visible node label (it has no path to the leader's store),
		// so the LABEL is the intent channel and the leader adopts it here.
		// Demotion therefore goes through `pmcluster node demote`, which
		// clears the label (and the setting); a raw setting edit is re-adopted
		// on the next update because the label wins.
		for _, n := range nodes {
			if !IsStorageNode(n) {
				continue
			}
			if containsStorageNode(splitStorageNodes(raw), n.Hostname) {
				continue
			}
			// The label is the intent channel, but the role is the rule: a worker
			// cannot read the control plane, so adopting one would put stateful
			// data (and its backups) on a node that cannot ship.
			if n.Role != "manager" {
				fmt.Fprintf(out, "  ⚠ %s carries the %s label but is a worker — not adopted into storage_nodes (storage nodes must be managers); clear the label with: pmcluster node demote %s\n",
					n.Hostname, runtime.StorageNodeLabel, n.Hostname)
				continue
			}
			raw = appendStorageNode(raw, n.Hostname)
			if err := deps.Store.SetSetting(ctx, SettingStorageNodes(), raw); err != nil {
				return fmt.Errorf("persist storage_nodes: %w", err)
			}
			fmt.Fprintf(out, "  ⚠ adopted %s into storage_nodes (it carries the %s label)\n", n.Hostname, runtime.StorageNodeLabel)
		}
		// THE AGENT IS PART OF BEING A STORAGE NODE.
		//
		// It used to be opt-in per node with this reconcile as the only thing that knew a node
		// had been adopted — and nothing installed it. Measured on production 2026-11-16: a
		// storage node with a live stack held its data for weeks with no unit, no timer and no
		// policy, and every check said the cluster was fine. Installing here means the two
		// paths that make a node a storage node (this reconcile, and the update an operator
		// runs after `node promote`) both end with a working agent.
		if host, herr := localHostnameFn(); herr == nil && in.ConfigPath != "" &&
			containsStorageNode(splitStorageNodes(raw), host) {
			if deps.EnsureBackupAgent == nil {
				fmt.Fprintf(out, "  ⚠ this node is a storage node but no backup-agent installer is wired (run `pmcluster backup-agent install`)\n")
			} else if aerr := deps.EnsureBackupAgent(out, in.ConfigPath); aerr != nil {
				// A warning, not a failure: the platform stacks are already deployed at this
				// point, and an agent that cannot install is a thing to report, not a reason to
				// leave the cluster half-applied.
				fmt.Fprintf(out, "  ⚠ the backup agent is NOT installed on this node: %v — run `pmcluster backup-agent install`\n", aerr)
			}
		}
		return nil
	})

	wf.Add("Recording the platform apply", func(ctx context.Context) error {
		source := in.Source
		if source == "" {
			source = "update"
		}
		rec := ApplyRecord{
			At:       time.Now().UTC(),
			Version:  in.Version,
			Source:   source,
			Stacks:   res.StacksDeployed,
			Configs:  res.ConfigsChanged,
			Warnings: warnings.List(),
		}
		if rec.Empty() && len(rec.Warnings) == 0 {
			// Nothing moved and nothing degraded in this run; the reconcile
			// summary above already reported the last apply that did.
			return nil
		}
		if err := SaveApplyRecord(ctx, deps.Store, rec); err != nil {
			// Evidence, not state the pipeline needs — warn, never fail.
			fmt.Fprintf(out, "  ⚠ could not record the platform apply: %v\n", err)
		}
		return nil
	})

	wf.Add("Cluster update complete.", func(ctx context.Context) error { return nil })

	if err := wf.Run(ctx); err != nil {
		return res, err
	}
	res.NamingMigration = migrated
	return res, nil
}

// renderPlatformConfigs renders all six platform configs (four stack composes
// plus otel-collector-config and traefik-dynamic) with a fully populated
// render — the versioned Docker config names, TLS secret names and edge image
// tag are substituted, so every snapshot is valid YAML and stable across runs.
func renderPlatformConfigs(render RenderInput) (map[string][]byte, error) {
	out := make(map[string][]byte, 6)
	stacks := []stackName{StackInfra, StackObservability, StackBackup, StackEdge}
	if render.SSOEnabled {
		stacks = append(stacks, StackSSO)
	}
	for _, s := range stacks {
		y, err := LoadComposeFile(s, render)
		if err != nil {
			return nil, fmt.Errorf("render %s: %w", s, err)
		}
		out[string(s)+"-stack"] = y
	}
	nonService, err := renderRenderedConfigs(render)
	if err != nil {
		return nil, err
	}
	for k, v := range nonService {
		out[k] = v
	}
	return out, nil
}

// deployStack renders and deploys a single stack, streaming progress.
func deployStack(ctx context.Context, out io.Writer, d StackDeployer, s stackName, render RenderInput) error {
	composeYAML, err := LoadComposeFile(s, render)
	if err != nil {
		return fmt.Errorf("load compose for %s: %w", s, err)
	}
	// A platform stack can legitimately render no services — the backup stack on a
	// cluster with neither an object store nor a control-plane data directory,
	// where stack data is archived by a systemd unit. `docker stack deploy` would
	// reject an empty file, so skip it (and say so) rather than fail the install.
	if len(composeServices(composeYAML)) == 0 {
		fmt.Fprintf(out, "  · %s renders no services for this configuration (skipped)\n", s)
		return nil
	}
	// Create the directories this stack's volumes will bind to before the deploy:
	// a local-driver volume never makes its own device, and Swarm schedules the
	// task the moment the service exists. On the machine that runs the deploy the
	// path is reachable, so this is the cheap half of the problem - the other
	// nodes' directories are made by those nodes' own sweep.
	if err := ensureVolumeDirs(composeYAML); err != nil {
		return fmt.Errorf("ensure volume dirs for %s: %w", s, err)
	}
	fmt.Fprintf(out, "  ▶ docker stack deploy %s\n", s)
	if err := d.DeployStack(ctx, string(s), composeYAML); err != nil {
		return fmt.Errorf("deploy %s: %w", s, err)
	}
	return nil
}

// ensureLegacyPlainSecret re-materializes a Swarm secret for a credential that
// predates the current bootstrapSpecs list (e.g. the pre-SeaweedFS
// minio_root_password). The value is recovered from the DB ciphertext and
// mirrored as a plain-format secret; a missing credential row is a no-op. The
// stored swarm_secret_name wins when present, falling back to secretName.
func ensureLegacyPlainSecret(ctx context.Context, deps UpdateDeps, credName, secretName string) (bool, error) {
	if deps.Docker == nil || deps.Store == nil || deps.Cipher == nil {
		return false, nil
	}
	cred, err := deps.Store.Credential(ctx, credName)
	if err != nil {
		if errors.Is(err, store.ErrCredentialNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("lookup %s: %w", credName, err)
	}
	plain, err := deps.Cipher.Decrypt(cred.PasswordCiphertext)
	if err != nil {
		return false, fmt.Errorf("decrypt %s: %w", credName, err)
	}
	target := secretName
	if cred.SwarmSecretName != "" {
		target = cred.SwarmSecretName
	}
	return EnsureSecret(ctx, deps.Docker, target, plain)
}

// RenderClusterConfigs renders the current platform configs (post-substitution
// YAML) without deploying any stack. It mirrors Update's render construction —
// including the versioned Docker config names for OTel/Traefik/edge — so the
// output matches what a `cluster update` would deploy and is valid YAML.
// Keep in sync with Update.
func RenderClusterConfigs(ctx context.Context, deps UpdateDeps, in UpdateInput) (map[string]string, error) {
	if err := Preflight(ctx, deps.Docker); err != nil {
		return nil, err
	}
	if deps.Store == nil {
		return nil, fmt.Errorf("rendering configs requires a store (config_dir must be initialised via `pmcluster init`)")
	}
	state, err := loadTLSSettings(ctx, deps.Store)
	if err != nil {
		return nil, err
	}
	domain := deps.Store.SettingDefault(ctx, settingDomain, "")
	if domain == "" {
		return nil, fmt.Errorf("no persisted domain found — run `cluster up` before requesting rendered configs")
	}
	observCred, err := deps.Store.Credential(ctx, "observability_admin")
	if err != nil {
		return nil, fmt.Errorf("load observability_admin credential (run `cluster up` first): %w", err)
	}
	observPass, err := deps.Cipher.Decrypt(observCred.PasswordCiphertext)
	if err != nil {
		return nil, fmt.Errorf("decrypt observability_admin password: %w", err)
	}
	logsDays, metricsDays, tracesDays := loadObservabilityRetention(ctx, deps.Store)
	s3b := loadBackupS3(ctx, deps.Store)
	objStore, objStoreErr := loadObjectStore(ctx, deps.Docker, deps.Store, deps.Cipher)
	if objStoreErr != nil {
		return nil, objStoreErr
	}
	render := RenderInput{
		Domain:                         domain,
		ObservabilityAdminEmail:        observCred.Username,
		ObservabilityAdminPassword:     string(observPass),
		ObservabilityBasicAuth:         observabilityBasicAuth(observCred.Username, string(observPass)),
		ACMEEmail:                      state.ACMEEmail,
		ConfigDir:                      in.ConfigDir,
		ConfigStore:                    deps.Store,
		DataDir:                        filepath.Dir(in.ConfigDir),
		VolumeRoot:                     effectiveVolumeRoot(deps.Store.SettingDefault(ctx, SettingVolumeRoot(), "")),
		BackupDir:                      backupRootDir(),
		EdgeImage:                      EdgeImageFor(),
		EdgeLoginDisabled:              loadEdgeLoginDisabled(ctx, deps.Store),
		LogLevel:                       LoadLogLevel(ctx, deps.Store),
		BackupRetentionDays:            LoadBackupRetentionDays(ctx, deps.Store),
		BackupCron:                     LoadBackupCron(ctx, deps.Store),
		LeaderNode:                     LeaderNode(ctx, deps.Docker),
		ObservabilityNode:              ObservabilityNode(ctx, deps.Store),
		BackupNode:                     BackupPlacement(ctx, deps.Store, deps.Docker),
		ManagedSecretNames:             managedSecretNames(ctx, deps.Store),
		ObservabilityLogsRetentionDays: logsDays, ObservabilityMetricsRetentionDays: metricsDays, ObservabilityTracesRetentionDays: tracesDays,
		BackupS3: s3b,
		Store:    objStore,
	}
	sso, err := loadSSOSettings(ctx, deps.Store)
	if err != nil {
		return nil, err
	}
	render.SSOEnabled = sso.Enabled
	render.SSOClientID = sso.ClientID
	render.SSOClientSecret = sso.ClientSecret
	render.SSOGitHubOrg = sso.GitHubOrg
	render.SSOGitHubRepos = sso.GitHubRepos
	render.SSOCookieExpire = sso.CookieExpire
	if sso.Enabled {
		cookieCred, err := deps.Store.Credential(ctx, "sso_cookie_secret")
		switch {
		case errors.Is(err, store.ErrCredentialNotFound):
			mgr := &CredentialsManager{Store: deps.Store, Cipher: deps.Cipher, Docker: deps.Docker, Deployer: deps.Deployer}
			mc, cerr := mgr.Ensure(ctx, "sso_cookie_secret")
			if cerr != nil {
				return nil, fmt.Errorf("bootstrap sso_cookie_secret (SSO enabled): %w", cerr)
			}
			render.SSOCookieSecret = mc.Password
		case err != nil:
			return nil, fmt.Errorf("load sso_cookie_secret credential (SSO enabled): %w", err)
		default:
			plain, derr := deps.Cipher.Decrypt(cookieCred.PasswordCiphertext)
			if derr != nil {
				return nil, fmt.Errorf("decrypt sso_cookie_secret: %w", derr)
			}
			render.SSOCookieSecret = string(plain)
		}
	}
	hostCerts, err := loadHostCertEntries(ctx, deps.Store, domain)
	if err != nil {
		return nil, err
	}
	render.HostCerts = hostCerts
	if render.ACMEEmail == "" {
		if state.CertPath == "" || state.KeyPath == "" {
			return nil, fmt.Errorf("TLS is not ACME (no ACME email) but no cert/key paths are persisted — run `cluster up` with --cert/--key (or --acme-email)")
		}
		certName, _, err := EnsureVersionedSecretFromFile(ctx, deps.Docker, deps.Store, "cert", state.CertPath)
		if err != nil {
			return nil, err
		}
		keyName, _, err := EnsureVersionedSecretFromFile(ctx, deps.Docker, deps.Store, "key", state.KeyPath)
		if err != nil {
			return nil, err
		}
		render.CertSecretName, render.KeySecretName = certName, keyName
	}

	// Materialise the versioned Docker config names so the rendered stacks
	// reference real configs (valid YAML) and the snapshots are hashable.
	renderedConfigs, err := EnsureRenderedConfigs(ctx, deps.Docker, &render, in.Version)
	if err != nil {
		return nil, err
	}
	_ = renderedConfigs
	edgeName, _, err := ensureEdgeConfig(ctx, deps.Docker, in.Version, render)
	if err != nil {
		return nil, err
	}
	_ = edgeName

	rendered, err := renderPlatformConfigs(render)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rendered))
	for name, content := range rendered {
		out[name] = string(content)
	}
	return out, nil
}

// containsStorageNode reports whether host is already in the storage-node list.
func containsStorageNode(hosts []string, host string) bool {
	for _, h := range hosts {
		if h == host {
			return true
		}
	}
	return false
}

// parseComposeMountRefs extracts the ACTUAL Swarm object names a rendered
// compose's top-level configs:/secrets: sections reference. The compose key is
// the LOGICAL name; a versioned/rotated object carries a `name:` override (the
// content-addressed <base>_<sha8> Swarm object), so that override wins when
// present. Invalid YAML yields nothing.
func parseComposeMountRefs(rendered []byte) (configs, secrets []string) {
	var doc struct {
		Configs map[string]struct {
			Name string `json:"name"`
		} `json:"configs"`
		Secrets map[string]struct {
			Name string `json:"name"`
		} `json:"secrets"`
	}
	if err := yaml.Unmarshal(rendered, &doc); err != nil {
		return nil, nil
	}
	for key, c := range doc.Configs {
		if c.Name != "" {
			configs = append(configs, c.Name)
		} else {
			configs = append(configs, key)
		}
	}
	for key, s := range doc.Secrets {
		if s.Name != "" {
			secrets = append(secrets, s.Name)
		} else {
			secrets = append(secrets, key)
		}
	}
	return configs, secrets
}

// repairMissingConfig re-creates a Swarm config that a rendered stack references
// but that is missing, by rebuilding it from the DB config index (content-addressed
// name match). Returns true iff it (re)created the config. A config with no DB
// row is left alone (false, nil) — the render steps above own the versioned
// OTel/Traefik/edge configs and already ensure them.
func repairMissingConfig(ctx context.Context, deps UpdateDeps, name string) (bool, error) {
	exists, err := deps.Docker.ConfigExists(ctx, name)
	if err != nil {
		return false, fmt.Errorf("check config %s: %w", name, err)
	}
	if exists {
		return false, nil
	}
	cfgs, err := deps.Store.ListConfigs(ctx, "", "")
	if err != nil {
		return false, fmt.Errorf("list configs: %w", err)
	}
	for _, c := range cfgs {
		if store.SwarmConfigName(c.Name, c.Hash) != name {
			continue
		}
		if err := deps.Docker.ConfigCreate(ctx, runtime.ConfigSpec{
			Name: name,
			Data: []byte(c.Content),
			Labels: map[string]string{
				pmclusterLabel:        "true",
				"pmcluster.base":      c.Name,
				"pmcluster.data_hash": c.Hash,
			},
		}); err != nil {
			return false, fmt.Errorf("rebuild config %s: %w", name, err)
		}
		return true, nil
	}
	return false, nil
}

// repairMissingSecret re-creates a Swarm secret that a rendered stack references
// but that is missing. Managed credentials (matched by their current swarm secret
// name, which may be versioned after a rotation) are re-materialized via
// EnsureMaterialized; user secrets are rebuilt from the DB secrets index
// (content-addressed name match). Returns true iff it (re)created the secret.
func repairMissingSecret(ctx context.Context, deps UpdateDeps, mgr *CredentialsManager, name string) (bool, error) {
	exists, err := deps.Docker.SecretExists(ctx, name)
	if err != nil {
		return false, fmt.Errorf("check secret %s: %w", name, err)
	}
	if exists {
		return false, nil
	}
	// Managed credential: match the credential whose swarm secret name equals
	// the referenced name (fixed pre-rotation, content-addressed post-rotation).
	if creds, err := deps.Store.ListCredentials(ctx); err == nil {
		for _, c := range creds {
			if c.SwarmSecretName == name {
				return mgr.EnsureMaterialized(ctx, c.Name)
			}
		}
	}
	// User secret: content-addressed name from the DB secrets index.
	secs, err := deps.Store.ListSecrets(ctx, "", "")
	if err != nil {
		return false, fmt.Errorf("list secrets: %w", err)
	}
	for _, s := range secs {
		if store.SwarmSecretName(s.Name, s.Hash) != name {
			continue
		}
		row, err := deps.Store.Secret(ctx, s.Name)
		if err != nil {
			return false, fmt.Errorf("get secret %s: %w", s.Name, err)
		}
		plain, err := deps.Cipher.Decrypt(row.Payload)
		if err != nil {
			return false, fmt.Errorf("decrypt secret %s: %w", s.Name, err)
		}
		if err := deps.Docker.SecretCreate(ctx, runtime.SecretSpec{
			Name: name,
			Data: plain,
			Labels: map[string]string{
				pmclusterLabel:        "true",
				"pmcluster.base":      s.Name,
				"pmcluster.data_hash": s.Hash,
			},
		}); err != nil {
			return false, fmt.Errorf("rebuild secret %s: %w", name, err)
		}
		return true, nil
	}
	return false, nil
}

// checkBackupOffsite refuses to apply a backup configuration whose offsite
// bucket provably does not exist, and warns without failing when the endpoint
// cannot be reached at all.
//
// The distinction is deliberate. A 404 NoSuchBucket is a configuration error an
// operator can fix in seconds, and carrying on would deploy a backup stack that
// fails its offsite copy on every scheduled run — invisibly, because a
// scheduled run records no outcome and the local copy still lands. An
// unreachable endpoint is an outage, or a cluster being built before its
// network exists; failing there would make the offsite an accidental
// prerequisite for bringing a cluster up.
func checkBackupOffsite(ctx context.Context, deps UpdateDeps) error {
	s3 := backups.S3Config{
		Endpoint:  deps.Store.SettingDefault(ctx, SettingBackupS3Endpoint(), ""),
		Bucket:    deps.Store.SettingDefault(ctx, SettingBackupS3Bucket(), ""),
		AccessKey: deps.Store.SettingDefault(ctx, SettingBackupS3AccessKey(), ""),
		SecretKey: deps.Store.SettingDefault(ctx, SettingBackupS3SecretKey(), ""),
		Region:    deps.Store.SettingDefault(ctx, SettingBackupS3Region(), "auto"),
	}
	if !s3.Configured() {
		return nil
	}
	err := backups.CheckS3Target(ctx, s3)
	if errors.Is(err, backups.ErrS3BucketMissing) {
		return fmt.Errorf("offsite backup bucket %q does not exist on %s: create it, or clear the backup_s3_* settings. Deploying against it would fail the offsite copy of every backup while the runs are still recorded as successful: %w", s3.Bucket, s3.Endpoint, err)
	}
	if err != nil {
		fmt.Fprintf(deps.Stdout, "  \u26a0 offsite backup destination unreachable (%v) \u2014 continuing; offsite copies may fail until it is reachable\n", err)
	}
	return nil
}

// composeServices returns the service keys of a rendered compose document. It is
// deliberately forgiving: the only question it answers is "is there anything to
// deploy", and a parse problem is LoadComposeFile's job to report.
// pruneEmptyPlatformStack reconciles "this platform stack renders no services" against what
// swarm actually runs: nothing live is a no-op, anything live is a stack that just lost its
// last service and must stop running it.
//
// The case it exists for, measured on solo: `control-plane-backup` was deleted from the backup
// template, the stack now renders an empty document, and the reconcile's empty-render rule
// skipped it — so the retired service stayed 1/1 across the very update that removed it.
//
// It PRUNES rather than removing the stack, and that distinction was learned the hard way:
// `docker stack rm` tears the stack's network down asynchronously, so when the render legitimately
// becomes non-empty again a moment later (a fresh `cluster up` sets its store, the backup stack
// gets a service) the deploy fails with `network backup_net not found`. Pruning removes exactly
// the services the render dropped and leaves the network where a later deploy expects it.
func pruneEmptyPlatformStack(ctx context.Context, out io.Writer, dc runtime.Client, dep runtime.StackDeployer, s stackName, fresh []byte) (bool, error) {
	live := liveStackServices(ctx, dc, string(s))
	if live == 0 {
		return false, nil
	}
	fmt.Fprintf(out, "  ▶ %s renders no services, %d still live → pruning them\n", string(s), live)
	if err := dep.PruneStack(ctx, string(s), fresh); err != nil {
		return false, fmt.Errorf("prune empty platform stack %s: %w", s, err)
	}
	return true, nil
}

// liveStackServices counts the services swarm currently runs for a stack. Used by
// the reconcile's empty-render case: "this stack should have nothing" is only a
// no-op when the swarm agrees.
//
// A docker error returns 0 — the same conservative choice the drift check makes
// (never let a flaky API cause a destructive action): the stack is left alone and
// the next pass tries again.
func liveStackServices(ctx context.Context, dc runtime.Client, stack string) int {
	if dc == nil {
		return 0
	}
	svcs, err := dc.ServiceList(ctx)
	if err != nil {
		return 0
	}
	n := 0
	for _, svc := range svcs {
		if svc.Stack == stack {
			n++
		}
	}
	return n
}

func composeServices(composeYAML []byte) []string {
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(composeYAML, &doc); err != nil {
		return nil
	}
	out := make([]string, 0, len(doc.Services))
	for name := range doc.Services {
		out = append(out, name)
	}
	return out
}

// pruneNonManagerStorageNodes drops storage_nodes entries that are not managers.
func pruneNonManagerStorageNodes(raw string, nodes []runtime.Node) (string, []string) {
	role := make(map[string]string, len(nodes))
	for _, n := range nodes {
		role[n.Hostname] = n.Role
	}
	kept := make([]string, 0, len(splitStorageNodes(raw)))
	var dropped []string
	for _, h := range splitStorageNodes(raw) {
		// A hostname that is not in the node list at all is a stale entry, not a
		// role change: leave it for the removal path above to report rather than
		// silently deleting an operator's setting here.
		if r, ok := role[h]; ok && r != "manager" {
			dropped = append(dropped, h)
			continue
		}
		kept = append(kept, h)
	}
	return strings.Join(kept, ","), dropped
}
