package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/engine"
	engineswarm "github.com/hazemarian/poor-man-cluster/pmcluster/internal/engine/swarm"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/logging"
	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"

	"github.com/rs/zerolog"

	"sigs.k8s.io/yaml"
)

// ImageResolver resolves a service's image reference to its pinned form
// (repo:tag@sha256:<digest>). The deploy pipeline injects a lockfile-aware
// resolver so a render is deterministic and an unchanged tag reuses its stored
// digest. Nil disables pinning (tests and standalone renders).
type ImageResolver interface {
	ResolveImage(ctx context.Context, serviceName, imageRef string) (string, error)
}

// ComposeWriter renders an IR into Docker Compose v3.9 YAML — the swarm
// backend's artifact. This is the ONLY writer today; Terraform/Helm writers
// can be added against the same IR without touching the translator.
//
// VolumeRoot is the single host directory every container volume is forced
// under: named volumes are declared with a bind driver_opts pointing at
// <root>/<app>/<name> (so Docker's first-use ownership copy still runs for
// DB images), and bind mounts are relocated to <root>/<app>/<basename>.
// Empty means the default /var/stack/data.
type ComposeWriter struct {
	VolumeRoot string
	// CertResolver names the ACME resolver to attach to every exposed Traefik
	// router (and its aliases) as traefik.http.routers.<scope>.tls.certresolver.
	// Empty means no certresolver label is emitted — required for BYO-cert
	// clusters that never define a letsencrypt resolver. Traefik's
	// entrypoint-default certresolver does NOT cascade to swarm-label routers,
	// so ACME clusters MUST set this to their resolver name (e.g.
	// "letsencrypt") or no certificate is ever issued for app domains.
	CertResolver string
	// PinNode names the default node hostname that stateful services (any
	// service with a volume mount) are pinned to when the manifest leaves
	// placement empty. Set from the platform_node cluster setting. An empty
	// value disables the auto-pin (services with volumes then schedule
	// anywhere, exactly as today).
	PinNode string
	// SecretNames maps a logical secret name to the actual Docker swarm
	// secret to reference. Nil keeps the logical name (unmanaged/external
	// secrets). Wired from the store's swarm_rev so rotated secrets reference
	// their versioned swarm secret (<name>_v<rev>) instead of the immutable
	// in-use one. The container mount path is unaffected — Docker mounts the
	// override under /run/secrets/<logical-name>.
	SecretNames func(ctx context.Context, name string) string
	// ConfigNames maps a logical config name (from service configs mounts)
	// to the actual versioned Docker config to reference. Nil keeps the
	// logical name. Wired from the cluster config store so platform stacks
	// mount the versioned pmcluster_otel_config_vN / pmcluster_traefik_dynamic_vN
	// configs.
	ConfigNames func(ctx context.Context, name string) string
	// ImageResolver pins each service's image reference to a digest before the
	// service block is hashed. Nil leaves image references verbatim.
	ImageResolver ImageResolver

	// Log is the sink for writer warnings (e.g. an http healthcheck omitted
	// because no probe port is derivable). The zero value is a no-op.
	Log zerolog.Logger
}

// DefaultVolumeRoot is where every container volume lands unless the
// operator overrides the volume_root setting.
const DefaultVolumeRoot = "/var/stack/data"

// Write implements Writer.
func (w ComposeWriter) Write(ctx context.Context, ir *IR) ([]byte, error) {
	root := w.VolumeRoot
	if root == "" {
		root = DefaultVolumeRoot
	}
	cf := &composeFile{
		Version:  "3.9",
		Services: map[string]*composeService{},
	}

	privateNet := privateNetName

	usesTraefikNet := false
	usesMonitoringNet := false

	app := irApp{name: ir.Name, env: ir.Env, version: ir.Version, platform: ir.Platform}

	// Every service of an app stack is given LOG_LEVEL, so a chatty app runs
	// at the cluster's verbosity without the manifest repeating it. The value
	// is settled once here (manifest level → app_log_level setting → warn) and
	// only fills services that do not declare LOG_LEVEL themselves — an
	// explicit value in the manifest always wins. Platform stacks are skipped:
	// traefik/parseable/seaweedfs carry their own level flags.
	logLevel := ""
	if !ir.Platform {
		logLevel = logging.LevelOrDefault(ir.LogLevel, logging.DefaultAppLevel)
	}

	// Explicit app-level networks (platform stacks joining traefik-net /
	// monitoring-net) REPLACE the private overlay: platform services are
	// reachable cross-stack by fully-qualified service DNS on the shared
	// external networks, and keeping the deployment network-identical to the
	// pre-DSL templates avoids creating throwaway overlay nets per platform
	// stack.
	usePrivateNet := len(ir.Networks) == 0

	// Top-level configs block: every logical config name any service mounts
	// is declared external (with a versioned name override when wired).
	configSet := map[string]struct{}{}
	for i := range ir.Services {
		for _, c := range ir.Services[i].Configs {
			configSet[c.Source] = struct{}{}
		}
	}

	for i := range ir.Services {
		s := &ir.Services[i]
		cs, err := composeServiceFromIR(ctx, s, app, privateNet, root, w.CertResolver, w.PinNode, logLevel, usePrivateNet, &usesTraefikNet, &usesMonitoringNet, w.ImageResolver, w.Log)
		if err != nil {
			return nil, err
		}
		cf.Services[s.Name] = cs
	}

	if len(configSet) > 0 && len(ir.Configs) > 0 {
		cf.Configs = map[string]*composeConfig{}
		for _, name := range ir.Configs {
			cc := &composeConfig{External: true}
			if w.ConfigNames != nil {
				if n := w.ConfigNames(ctx, name); n != "" && n != name {
					cc.Name = n
				}
			}
			cf.Configs[name] = cc
		}
	}

	if len(ir.Volumes) > 0 {
		cf.Volumes = map[string]*composeVolume{}
		for _, v := range ir.Volumes {
			// App-level plain volumes (platform data volumes) are declared
			// verbatim — never bind-relocated under the volume root.
			if decl, ok := ir.PlainVolumes[v]; ok {
				vv := &composeVolume{}
				if decl != "" {
					vv.Driver = "local"
					vv.DriverOpts = map[string]string{
						"type":   "none",
						"o":      "bind",
						"device": decl,
					}
				}
				cf.Volumes[v] = vv
				continue
			}
			cf.Volumes[v] = &composeVolume{
				Driver: "local",
				DriverOpts: map[string]string{
					"type":   "none",
					"o":      "bind",
					"device": root + "/" + ir.Name + "/" + v,
				},
			}
		}
	}

	cf.Networks = map[string]*composeNetwork{}
	if usePrivateNet {
		cf.Networks[privateNet] = &composeNetwork{Driver: "overlay"}
	}
	if usesTraefikNet {
		cf.Networks[traefikNet] = &composeNetwork{External: true}
	}
	if usesMonitoringNet {
		cf.Networks[monitoringNet] = &composeNetwork{External: true}
	}

	if len(ir.Secrets) > 0 {
		cf.Secrets = map[string]*composeSecret{}
		for _, s := range ir.Secrets {
			cs := &composeSecret{External: true}
			if w.SecretNames != nil {
				if n := w.SecretNames(ctx, s); n != "" && n != s {
					cs.Name = n
				}
			}
			cf.Secrets[s] = cs
		}
	}

	// App-level extra external networks (platform stacks join traefik-net /
	// monitoring-net explicitly).
	for _, n := range ir.Networks {
		cf.Networks[n] = &composeNetwork{External: true}
	}

	// Platform stacks stamp io.pmcluster.platform=true on every service.
	if ir.Platform {
		for _, s := range cf.Services {
			if s.Deploy == nil {
				s.Deploy = &composeDeploy{}
			}
			if s.Deploy.Labels == nil {
				s.Deploy.Labels = map[string]string{}
			}
			s.Deploy.Labels[labelPlatform] = "true"
		}
	}

	// Per-service identity hash: sha256 over the service's fully rendered block
	// (image, env, command, configs, volumes, ports, resources, placement,
	// update_config, networks, deploy/container labels, ...) EXCEPT the hash
	// label itself, which is stamped as a CONTAINER label afterwards. This is
	// the task-spec change signal: Docker rolls a service only when its task
	// template changes, so an unchanged sibling is not restarted by a deploy.
	for name, s := range cf.Services {
		h, err := serviceSpecHash(s)
		if err != nil {
			return nil, fmt.Errorf("spec hash %s: %w", name, err)
		}
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		s.Labels[runtime.SpecHashLabel] = h
	}

	out, err := yaml.Marshal(cf)
	if err != nil {
		return nil, fmt.Errorf("marshal compose: %w", err)
	}
	return out, nil
}

// serviceSpecHash returns the sha256 of the service's rendered compose block.
// The hash label is not present yet, so it is excluded by construction.
func serviceSpecHash(cs *composeService) (string, error) {
	// Clone without container labels so the computation never depends on any
	// container label already present.
	clone := *cs
	clone.Labels = nil
	b, err := yaml.Marshal(&clone)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// composeServiceFromIR maps one IR service to its compose block.
func composeServiceFromIR(
	ctx context.Context,
	s *IRService,
	app irApp,
	privateNet, volumeRoot, certResolver, pinNode, logLevel string,
	usePrivateNet bool,
	usesTraefikNet, usesMonitoringNet *bool,
	images ImageResolver,
	log zerolog.Logger,
) (*composeService, error) {
	volumes := relocateVolumes(volumeRoot, app.name, s.Volumes)
	// Raw binds are emitted verbatim (never relocated) — platform services
	// mount docker.sock, /etc/localtime, the volume root itself, etc.
	volumes = append(volumes, s.Binds...)
	image := s.Image
	if images != nil && image != "" {
		pinned, err := images.ResolveImage(ctx, s.Name, image)
		if err != nil {
			return nil, fmt.Errorf("service %s: image %q: %w", s.Name, image, err)
		}
		if pinned != "" {
			image = pinned
		}
	}
	// Every user/DSL-derived value is `$`-escaped so `docker stack deploy`'s
	// compose interpolation cannot silently corrupt a literal `$` (e.g. a
	// secret value `p@ss$word`). See escapeCompose.
	cs := &composeService{
		Image:       image,
		Command:     escapeSlice(s.Command),
		Entrypoint:  escapeSlice(s.Entrypoint),
		Environment: escapeMapValues(withLogLevel(s.Env, logLevel)),
		Volumes:     escapeSlice(volumes),
		Secrets:     s.Secrets,
		ExtraHosts:  escapeSlice(s.ExtraHosts),
		User:        escapeCompose(s.User),
	}

	if len(s.Configs) > 0 {
		for _, c := range s.Configs {
			cs.Configs = append(cs.Configs, composeConfigMount(c))
		}
	}

	if len(s.Ports) > 0 {
		for _, p := range s.Ports {
			cp := composePort{Target: p.Target, Mode: p.Mode}
			if p.Published != 0 {
				cp.Published = p.Published
			} else {
				cp.Published = p.Target
			}
			if cp.Protocol == "" {
				cp.Protocol = "tcp"
			}
			cs.Ports = append(cs.Ports, cp)
		}
	}
	// expose.external publishes the exposed container port to the swarm (TCP).
	// Mode defaults to ingress: the routing mesh binds the port on every node
	// and forwards to the service's task, which is how the OTel collector's 4318
	// stays reachable from a daemon on a node that runs no collector. host
	// publishes only on nodes that hold a task. Raw publish only — Traefik
	// routing is separate and gated on expose.host.
	if s.Expose != nil && s.Expose.External > 0 {
		cp := composePort{
			Target:    s.Expose.Port,
			Published: s.Expose.External,
			Protocol:  "tcp",
		}
		if s.Expose.Mode != "" {
			cp.Mode = s.Expose.Mode
		}
		cs.Ports = append(cs.Ports, cp)
	}

	if usePrivateNet {
		cs.Networks = []string{privateNet}
	}
	// App-level extra networks (traefik-net / monitoring-net for platform
	// stacks that join them explicitly without exposing anything).
	for _, n := range s.ExtraNetworks {
		cs.Networks = append(cs.Networks, n)
		if n == traefikNet {
			*usesTraefikNet = true
		}
		if n == monitoringNet {
			*usesMonitoringNet = true
		}
	}
	// Traefik routing networks are joined only when the service has a public
	// hostname. A bare expose.external (no host) is a raw publish with no
	// Traefik router — it must NOT drag the routing networks in.
	if s.Expose != nil && s.Expose.Host != "" {
		cs.Networks = append(cs.Networks, traefikNet, monitoringNet)
		*usesTraefikNet = true
		*usesMonitoringNet = true
	}

	cs.Healthcheck = composeHealthcheckFromIR(s, log)
	if s.Logging != nil {
		lg := &composeLogging{Driver: s.Logging.Driver}
		if len(s.Logging.Options) > 0 {
			lg.Options = make(map[string]string, len(s.Logging.Options))
			for k, v := range s.Logging.Options {
				lg.Options[k] = v
			}
		}
		cs.Logging = lg
	}
	cs.Deploy = composeDeployFromIR(app, s, certResolver, pinNode, len(volumes) > 0)

	// depends_on is emitted for compose parity ONLY. docker stack deploy
	// parses and ignores it — the Swarm scheduler has no dependency graph.
	// Startup ordering is enforced by the CONTROL PLANE, not by a rendered
	// artifact: the deploy pipeline topologically sorts the stack's services
	// into depends_on levels and deploys + waits for each level before the
	// next (see internal/manifest.ServiceLevels and the stacks deploy path).
	if len(s.DependsOn) > 0 {
		cs.DependsOn = s.DependsOn
	}

	return cs, nil
}

// relocateVolumes forces every container volume under the single volume
// root. A source starting with '/' is a host bind mount and is relocated to
// <root>/<app>/<basename>; anything else is a named volume (declared by the
// writer with a bind driver_opts) and is left untouched in the service —
// the mount source is resolved by the volume declaration.
func relocateVolumes(root, app string, volumes []string) []string {
	out := make([]string, len(volumes))
	for i, v := range volumes {
		src, rest, ok := strings.Cut(v, ":")
		if ok && strings.HasPrefix(src, "/") {
			out[i] = root + "/" + app + "/" + path.Base(src) + ":" + rest
			continue
		}
		out[i] = v
	}
	return out
}

// irApp is the minimal app identity the compose writer stamps onto services.
// It is populated by TranslateWithResolver before writing.
type irApp struct {
	name     string
	env      string
	version  string
	platform bool
}

// Defaults for the rollout / crash-loop caps rendered into every app
// (non-platform) service. Docker executes them natively: update_config makes a
// failing rollout roll back to the previous spec, and restart_policy stops
// restarting a container that cannot start instead of churning the node.
const (
	defaultRestartMaxAttempts  = 5
	defaultRestartWindow       = "10m"
	defaultUpdateFailureAction = "rollback"
	defaultUpdateMonitor       = "30s"
	// Default per-service ceilings for app services that declare no
	// resources.limits (a runaway container must not take the node with it).
	defaultServiceCPUs   = "1"
	defaultServiceMemory = "512M"
)

func composeHealthcheckFromIR(s *IRService, log zerolog.Logger) *composeHealthcheck {
	if s.Healthcheck == nil {
		return nil
	}
	h := s.Healthcheck

	switch h.Type {
	case "pg_isready":
		// The `$$` here is INTENTIONAL (not user input): compose interpolation
		// collapses it to a single `$` so the container's CMD-SHELL sees
		// $POSTGRES_USER/$POSTGRES_DB. It must NOT be re-escaped by
		// escapeCompose, which would corrupt it.
		return &composeHealthcheck{
			Test:     []string{"CMD-SHELL", "pg_isready -U $$POSTGRES_USER -d $$POSTGRES_DB"},
			Interval: "10s",
			Timeout:  "5s",
			Retries:  5,
		}
	case "http":
		// Prefer the exposed port; fall back to the first published container
		// port so an http healthcheck on a service that publishes (but does not
		// "expose") still probes the right port instead of port 0.
		port := 0
		if s.Expose != nil {
			port = s.Expose.Port
		}
		if port == 0 {
			for _, p := range s.Ports {
				if p.Target > 0 {
					port = p.Target
					break
				}
			}
		}
		if port == 0 {
			// No derivable port: never emit a port-0 probe. Omit the healthcheck
			// entirely rather than shipping a broken one.
			log.Warn().Str("service", s.Name).Msg("compose — http healthcheck omitted: no probe port derivable (no expose port and no published port)")
			return nil
		}
		path := h.Path
		if path == "" {
			path = "/"
		}
		// The path is DSL-derived user input: escape any literal `$` so
		// compose interpolation cannot corrupt it.
		path = escapeCompose(path)

		test := fmt.Sprintf("wget -q --spider http://127.0.0.1:%d%s", port, path)
		return &composeHealthcheck{
			Test:     []string{"CMD-SHELL", test},
			Interval: "10s",
			Timeout:  "5s",
			Retries:  5,
		}
	}

	// Full-form passthrough: every element is DSL-derived user input.
	return &composeHealthcheck{
		Test:        escapeSlice(h.Test),
		Interval:    h.Interval,
		Timeout:     h.Timeout,
		StartPeriod: h.StartPeriod,
		Retries:     h.Retries,
	}
}

func composeDeployFromIR(app irApp, s *IRService, certResolver, pinNode string, stateful bool) *composeDeploy {
	// Raw labels merge UNDER the auto-injected standard labels (which always
	// win on collisions): standard labels first, then raw so a manifest can
	// never strip the service/application/environment/version identity labels
	// the UI/CLI/drift loop key on. Platform stacks carry their Traefik router
	// labels here.
	// Raw + standard label VALUES are user/DSL-derived and must be `$`-escaped
	// (the app name/env/version and any raw label value can carry a literal
	// `$`; compose interpolation would otherwise corrupt it). Keys are never
	// escaped — they are validated labels, not values.
	labels := map[string]string{}
	for k, v := range s.Labels {
		labels[k] = escapeCompose(v)
	}
	for k, v := range standardLabels(app, s.Name) {
		labels[k] = escapeCompose(v)
	}
	d := &composeDeploy{Labels: labels}

	switch {
	case s.RunOnce && len(s.DependsOn) > 0:
		// A one-shot job waiting on dependencies: the wait loop blocks until
		// the dependency DNS resolves, but the job itself may still fail
		// transiently (dependency accepted connections then died, a bad
		// migration is retried before the operator intervenes). Bound the
		// retries so the job eventually stops instead of churning forever.
		d.RestartPolicy = &composeRestartPolicy{Condition: "on-failure", MaxAttempts: 3}
	case s.RunOnce:
		d.RestartPolicy = &composeRestartPolicy{Condition: "none"}
	case s.Mode == "global":
		// Global services run one task per node (platform agents). The
		// default restart policy still applies.
		d.Mode = "global"
		if s.Restart != "" {
			d.RestartPolicy = restartPolicy(app, s, s.Restart)
		} else {
			d.RestartPolicy = restartPolicy(app, s, "any")
		}
	default:
		replicas := 1
		if s.Replicas != nil {
			// An explicit 0 is rendered verbatim (scale to zero); only a nil
			// Replicas collapses to the backend default of 1.
			replicas = *s.Replicas
		}
		d.Replicas = &replicas
		if s.Restart != "" {
			d.RestartPolicy = restartPolicy(app, s, s.Restart)
		} else {
			// "any", not "on-failure": a long-running service whose container
			// exits cleanly (SIGTERM while its node's Docker daemon stops, a
			// Docker upgrade, a graceful shutdown) is marked Complete by the
			// Swarm, and with `on-failure` the task is NEVER replaced — the
			// service sits at 0/1 until an operator force-updates it (global
			// services recovered from exactly this because they already used
			// "any"; replicated ones did not).
			d.RestartPolicy = restartPolicy(app, s, "any")
		}
	}

	// Placement is expressed in platform terms and translated by the engine
	// adapter: internal/engine.PlacementFor owns the rules (role restriction,
	// auto-pin of stateful services, explicit hostname pin) and
	// internal/engine/swarm renders them into Swarm constraint syntax. Nothing
	// engine-specific stays in this file.
	placement := engine.PlacementFor(s.Placement, pinNode, stateful, s.Mode == "global")
	constraints := engineswarm.Constraints(placement)
	if placement.Pinned() {
		// The pin is recorded as a label as well, so the console and the
		// reconciler can report what the node choice was without parsing
		// constraints.
		d.Labels[labelNode] = placement.Node
	}
	constraints = append(constraints, s.Constraints...)
	prefs := make([]composePreference, 0, len(s.Preferences))
	for _, p := range s.Preferences {
		prefs = append(prefs, composePreference{Spread: p})
	}
	if len(constraints) > 0 || len(prefs) > 0 {
		d.Placement = &composePlacement{Constraints: constraints, Preferences: prefs}
	}

	if s.Resources != nil {
		d.Resources = &composeResources{}
		if s.Resources.Reservations != nil {
			d.Resources.Reservations = &composeResourceSpec{CPUs: s.Resources.Reservations.CPUs, Memory: s.Resources.Reservations.Memory}
		}
		if s.Resources.Limits != nil {
			d.Resources.Limits = &composeResourceSpec{CPUs: s.Resources.Limits.CPUs, Memory: s.Resources.Limits.Memory}
		}
	}
	// App services without an explicit limit get a modest ceiling so one
	// runaway container cannot eat the node: 1 CPU / 512M. Platform stacks and
	// run_once jobs stay uncapped (their manifests size them explicitly).
	if !app.platform && !s.RunOnce && (d.Resources == nil || d.Resources.Limits == nil) {
		if d.Resources == nil {
			d.Resources = &composeResources{}
		}
		d.Resources.Limits = &composeResourceSpec{CPUs: defaultServiceCPUs, Memory: defaultServiceMemory}
	}

	if !s.RunOnce && s.Mode != "global" {
		d.UpdateConfig = translateUpdate(s.Update)
		// A stateful service should never be updated start-first: the old
		// task's shutdown races the new task's startup on the same data dir
		// (postgres deletes the freshly written postmaster.pid and the new
		// instance immediately shuts down — every redeploy crashes the DB).
		// Stop the old task fully before starting the replacement.
		if stateful && d.UpdateConfig.Order == "start-first" {
			d.UpdateConfig.Order = "stop-first"
		}
	}

	if s.Expose != nil && s.Expose.Host != "" {
		addTraefikLabels(d.Labels, app, s.Name, s.Expose, certResolver, s.Healthcheck)
	}

	if s.SkipFilelog {
		d.Labels[labelSkipFilelog] = "true"
	}

	return d
}

// restartPolicy renders one service's Swarm restart policy. App (non-platform)
// long-running services get a default retry cap (MaxAttempts inside Window):
// Swarm otherwise retries a crashing container every ~5s forever, which is how
// one bad config once took a 2-core node (and its pinned database) down. A
// manifest can override the cap with restart_max_attempts / restart_window.
func restartPolicy(app irApp, s *IRService, cond string) *composeRestartPolicy {
	rp := &composeRestartPolicy{Condition: cond, Delay: s.RestartDelay}
	if app.platform || s.RunOnce {
		return rp
	}
	n := s.RestartMaxAttempts
	if n == 0 {
		n = defaultRestartMaxAttempts
	}
	w := s.RestartWindow
	if w == "" {
		w = defaultRestartWindow
	}
	rp.MaxAttempts = n
	rp.Window = w
	return rp
}

func standardLabels(app irApp, serviceName string) map[string]string {
	return map[string]string{
		labelService:     serviceName,
		labelApplication: app.name,
		labelEnvironment: app.env,
		labelVersion:     app.version,
	}
}

// addTraefikLabels scopes router/service names as <app>-<service> to
// avoid collisions across apps.
//
// The cluster-wide cors-default middleware (defined in the Traefik
// dynamic file provider by pmcluster cluster up) is attached by
// default. Services that own CORS themselves opt out via
// expose.cors_disabled: true.
//
// When the service declares expose.aliases (extra hostnames routing to the
// same backend), we emit one Traefik router per alias — all sharing the same
// backend service — so a customer's own domain can serve the app alongside
// the canonical ${domain} host. Because the aliases live on foreign domains
// the cluster-wide cors-default regex doesn't cover, aliases force a per-app
// CORS middleware whose origin regex spans the primary host AND every alias.
func addTraefikLabels(labels map[string]string, app irApp, serviceName string, exp *IRExpose, certResolver string, hc *IRHealthcheck) {
	scope := app.name + "-" + serviceName
	labels["traefik.enable"] = "true"
	labels["traefik.http.services."+scope+".loadbalancer.server.port"] = fmt.Sprintf("%d", exp.Port)
	labels["traefik.docker.network"] = traefikNet
	// Health-gate the router: Traefik only adds the task to the load balancer
	// once the app's own healthcheck path answers (per-task health checks need
	// traefik.docker.lbswarm unset, which is the default and what we emit).
	if hc != nil && hc.Type == "http" {
		path := hc.Path
		if path == "" {
			path = "/"
		}
		interval := hc.Interval
		if interval == "" {
			interval = "10s"
		}
		timeout := hc.Timeout
		if timeout == "" {
			timeout = "5s"
		}
		labels["traefik.http.services."+scope+".loadbalancer.healthcheck.path"] = path
		labels["traefik.http.services."+scope+".loadbalancer.healthcheck.interval"] = interval
		labels["traefik.http.services."+scope+".loadbalancer.healthcheck.timeout"] = timeout
		labels["traefik.http.services."+scope+".loadbalancer.healthcheck.scheme"] = "http"
	}

	middleware := "cors-default@file"
	aliasCORS := len(exp.Aliases) > 0 && !exp.CORSDisabled
	if aliasCORS {
		corsName := scope + "-cors"

		labels["traefik.http.middlewares."+corsName+".headers.accesscontrolalloworiginlistregex"] = escapeCompose(buildOriginRegex(exp))
		labels["traefik.http.middlewares."+corsName+".headers.accesscontrolallowcredentials"] = "true"
		labels["traefik.http.middlewares."+corsName+".headers.accesscontrolallowmethods"] = "GET,POST,PUT,PATCH,DELETE,OPTIONS"
		labels["traefik.http.middlewares."+corsName+".headers.accesscontrolallowheaders"] = "Content-Type,Authorization,X-Pmcluster-Signature,X-Request-Id"
		labels["traefik.http.middlewares."+corsName+".headers.accesscontrolmaxage"] = "600"
		labels["traefik.http.middlewares."+corsName+".headers.addvaryheader"] = "true"
		middleware = corsName + "@swarm"
	}

	labels["traefik.http.routers."+scope+".rule"] = "Host(`" + exp.Host + "`)"
	labels["traefik.http.routers."+scope+".entrypoints"] = "websecure"
	labels["traefik.http.routers."+scope+".tls"] = "true"
	// Explicit certresolver, ONLY for ACME clusters: the platform stacks carry
	// this label and the entrypoint-default resolver does not reliably cascade
	// to swarm-label routers — without it ACME never issues a certificate for
	// the app's domain and Traefik serves its self-signed default cert. But a
	// BYO-cert cluster (no letsencrypt resolver exists) must NOT reference it.
	if certResolver != "" {
		labels["traefik.http.routers."+scope+".tls.certresolver"] = certResolver
	}
	if !exp.CORSDisabled {
		labels["traefik.http.routers."+scope+".middlewares"] = middleware
	}

	for i, alias := range exp.Aliases {
		aliasScope := fmt.Sprintf("%s-alias%d", scope, i)
		labels["traefik.http.routers."+aliasScope+".rule"] = "Host(`" + alias + "`)"
		labels["traefik.http.routers."+aliasScope+".entrypoints"] = "websecure"
		labels["traefik.http.routers."+aliasScope+".tls"] = "true"
		if certResolver != "" {
			labels["traefik.http.routers."+aliasScope+".tls.certresolver"] = certResolver
		}
		if !exp.CORSDisabled {
			labels["traefik.http.routers."+aliasScope+".middlewares"] = middleware
		}
	}
}

// logLevelEnv is the env var every app service receives. It is the
// conventional name an application reads to set its own verbosity, so the
// platform supplies it once per service instead of every manifest repeating
// it.
const logLevelEnv = "LOG_LEVEL"

// withLogLevel returns env with LOG_LEVEL set to level. A service that
// declares LOG_LEVEL itself is returned untouched: the platform provides a
// default, it never overrides an explicit decision (the same rule CONFIG_PATH
// follows). It copies the map so the IR keeps the manifest's env verbatim.
func withLogLevel(env map[string]string, level string) map[string]string {
	if level == "" {
		return env
	}
	if _, set := env[logLevelEnv]; set {
		return env
	}
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	out[logLevelEnv] = level
	return out
}

// escapeCompose doubles every literal `$` so the value survives docker stack
// deploy's interpolation pass unchanged (e.g. a trailing CORS regex `$`).
func escapeCompose(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

// escapeSlice returns a copy of in with every element `$`-escaped.
func escapeSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = escapeCompose(v)
	}
	return out
}

// escapeMapValues returns a copy of in with every VALUE `$`-escaped (keys are
// left untouched — they are validated identifiers, not user data).
func escapeMapValues(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = escapeCompose(v)
	}
	return out
}

// buildOriginRegex produces the CORS Access-Control-Allow-Origin regex for
// the primary host plus all aliases. Reverse-domains must be escaped for the
// Traefik regexp matcher (dashes are already safe in a char class-free
// alternation); we escape dots and treat each host as an exact origin match
// for https://<host>.
func buildOriginRegex(exp *IRExpose) string {
	hosts := append([]string{exp.Host}, exp.Aliases...)
	escaped := make([]string, 0, len(hosts))
	for _, h := range hosts {
		escaped = append(escaped, `https://`+strings.ReplaceAll(h, ".", `\.`))
	}
	return `^(` + strings.Join(escaped, `|`) + `)$`
}

func translateUpdate(u *IRUpdate) *composeUpdateConfig {
	out := &composeUpdateConfig{
		Parallelism:   1,
		Delay:         "10s",
		Order:         "start-first",
		FailureAction: defaultUpdateFailureAction,
		Monitor:       defaultUpdateMonitor,
	}
	if u != nil {
		if u.Parallelism != 0 {
			out.Parallelism = u.Parallelism
		}
		if u.Delay != "" {
			out.Delay = u.Delay
		}
		if u.FailureAction != "" {
			out.FailureAction = u.FailureAction
		}
		if u.Monitor != "" {
			out.Monitor = u.Monitor
		}
		if u.Order != "" {
			out.Order = u.Order
		}
	}
	return out
}

// volumeDir is the subset of the compose volumes block the storage-dir
// enforcer needs: each named volume's bind target on the host.
type volumeDir struct {
	DriverOpts map[string]string `json:"driver_opts,omitempty"`
}

// EnsureVolumeDirs creates the host directories every named volume in a
// rendered compose binds to. The volume root design declares each named
// volume with driver_opts {type:none, o:bind, device:<root>/<app>/<name>};
// Docker refuses to start a task when the bind source does not exist
// ('failed to populate volume: no such file or directory' → update paused).
// cluster up / join create the roots, but per-app subdirs only exist after
// the first deploy — so the deploy pipeline calls this before DeployStack.
func EnsureVolumeDirs(composeYAML []byte, mkdirAll func(string, os.FileMode) error) error {
	var doc struct {
		Volumes map[string]volumeDir `json:"volumes"`
	}
	if err := yaml.Unmarshal(composeYAML, &doc); err != nil {
		return fmt.Errorf("parse rendered compose volumes: %w", err)
	}
	for name, v := range doc.Volumes {
		device := v.DriverOpts["device"]
		if device == "" {
			continue
		}
		if err := mkdirAll(device, 0o755); err != nil {
			return fmt.Errorf("ensure volume dir for %q (%s): %w", name, device, err)
		}
	}
	return nil
}
