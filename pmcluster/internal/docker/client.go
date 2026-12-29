// Package docker adapts the Docker Engine SDK to the neutral runtime.Client
// port (internal/runtime). Everything pmcluster needs from the orchestrator is
// declared in that port package; this package only knows how to talk to Docker
// Swarm. A future k3s / Kubernetes backend implements the same port.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/hazemarian/poor-man-cluster/pmcluster/internal/runtime"
)

type realClient struct {
	c *client.Client

	// ImageCreated is memoised across calls, not just within one.
	//
	// Measured on the live cluster: pmcluster asked the daemon to inspect the
	// SAME image ~194 times in 30 seconds (~6.5/s), because every ServiceList —
	// and the daemon calls it constantly, for the control loop and for console
	// polling alike — inspects each service's image. Each call is a Docker API
	// round trip and an exported span, which is where a reconcile trace's ~400
	// spans came from.
	//
	// A short TTL is safe because this value is explicitly best-effort: it backs
	// a "your local image looks old" hint, and being 10s stale cannot change any
	// decision. Failure is cached too — a missing local image does not appear a
	// moment later, and retrying it is the storm being removed.
	imgMu    sync.Mutex
	imgCache map[string]imageCreatedEntry
	imgTTL   time.Duration
}

type imageCreatedEntry struct {
	created int64
	at      time.Time
}

// New returns a runtime.Client wired to the local Docker daemon (DOCKER_HOST
// or /var/run/docker.sock).
func New() (runtime.Client, error) {
	c, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("create docker client: %w", err)
	}
	return &realClient{c: c, imgCache: map[string]imageCreatedEntry{}, imgTTL: 10 * time.Second}, nil
}

// imageCreated returns the local image's creation time, consulting a short-lived
// cache before the daemon. See realClient.imgCache for why this is cached and why
// a TTL is safe.
func (r *realClient) imageCreated(ctx context.Context, ref string) int64 {
	now := time.Now()
	r.imgMu.Lock()
	if e, ok := r.imgCache[ref]; ok && now.Sub(e.at) < r.imgTTL {
		r.imgMu.Unlock()
		return e.created
	}
	r.imgMu.Unlock()

	var created int64
	if img, err := r.c.ImageInspect(ctx, ref); err == nil && img.Created != "" {
		if t, err := time.Parse(time.RFC3339, img.Created); err == nil {
			created = t.Unix()
		}
	}

	r.imgMu.Lock()
	// Bound the map: images churn as tags move, and this cache lives for the
	// process. Clearing wholesale is enough — it refills in one pass — and keeps
	// a long-running daemon from growing without limit.
	//
	// nil is tolerated because realClient is also built as a struct literal (in
	// tests), where New never ran.
	if r.imgCache == nil || len(r.imgCache) > 512 {
		r.imgCache = map[string]imageCreatedEntry{}
	}
	if r.imgTTL == 0 {
		r.imgTTL = 10 * time.Second
	}
	r.imgCache[ref] = imageCreatedEntry{created: created, at: now}
	r.imgMu.Unlock()
	return created
}

func (r *realClient) Close() error { return r.c.Close() }

func (r *realClient) Ping(ctx context.Context) (runtime.Ping, error) {
	p, err := r.c.Ping(ctx)
	if err != nil {
		return runtime.Ping{}, fmt.Errorf("docker ping: %w", err)
	}
	return runtime.Ping{
		APIVersion:   p.APIVersion,
		OSType:       p.OSType,
		Experimental: p.Experimental,
	}, nil
}

func (r *realClient) Info(ctx context.Context) (runtime.Info, error) {
	i, err := r.c.Info(ctx)
	if err != nil {
		return runtime.Info{}, fmt.Errorf("docker info: %w", err)
	}
	info := runtime.Info{
		Name:                  i.Name,
		ServerVersion:         i.ServerVersion,
		OperatingSystem:       i.OperatingSystem,
		Architecture:          i.Architecture,
		NCPU:                  i.NCPU,
		MemTotal:              i.MemTotal,
		SwarmLocalNodeState:   string(i.Swarm.LocalNodeState),
		SwarmControlAvailable: i.Swarm.ControlAvailable,
		SwarmManagers:         i.Swarm.Managers,
		SwarmNodes:            i.Swarm.Nodes,
		SwarmNodeAddr:         i.Swarm.NodeAddr,
	}
	// Cluster is nil on a node that is not a manager (a worker has no cluster
	// block), which is exactly the node that needs the rest of this struct.
	if i.Swarm.Cluster != nil {
		info.SwarmClusterID = i.Swarm.Cluster.ID
	}
	for _, m := range i.Swarm.RemoteManagers {
		if m.Addr != "" {
			info.SwarmRemoteManagers = append(info.SwarmRemoteManagers, m.Addr)
		}
	}
	return info, nil
}

func (r *realClient) NetworkExists(ctx context.Context, name string) (bool, error) {
	_, err := r.c.NetworkInspect(ctx, name, network.InspectOptions{})
	if err == nil {
		return true, nil
	}
	if cerrdefs.IsNotFound(err) || isNotFoundString(err) {
		return false, nil
	}
	return false, fmt.Errorf("network inspect %s: %w", name, err)
}

func (r *realClient) NetworkCreate(ctx context.Context, spec runtime.NetworkSpec) error {
	driver := spec.Driver
	if driver == "" {
		driver = "overlay"
	}
	_, err := r.c.NetworkCreate(ctx, spec.Name, network.CreateOptions{
		Driver:     driver,
		Attachable: spec.Attachable,
		Labels:     spec.Labels,
	})
	if err != nil {
		return fmt.Errorf("network create %s: %w", spec.Name, err)
	}
	return nil
}

func (r *realClient) SecretExists(ctx context.Context, name string) (bool, error) {
	_, _, err := r.c.SecretInspectWithRaw(ctx, name)
	if err == nil {
		return true, nil
	}
	if cerrdefs.IsNotFound(err) || isNotFoundString(err) {
		return false, nil
	}
	return false, fmt.Errorf("secret inspect %s: %w", name, err)
}

func (r *realClient) SecretInspect(ctx context.Context, name string) (runtime.SecretInspectResult, error) {
	sec, _, err := r.c.SecretInspectWithRaw(ctx, name)
	if err != nil {
		return runtime.SecretInspectResult{}, fmt.Errorf("secret inspect: %w", err)
	}
	return runtime.SecretInspectResult{Labels: sec.Spec.Labels, Data: sec.Spec.Data}, nil
}

func (r *realClient) SecretCreate(ctx context.Context, spec runtime.SecretSpec) error {
	annotations := swarm.Annotations{Name: spec.Name}
	if len(spec.Labels) > 0 {
		annotations.Labels = spec.Labels
	}
	_, err := r.c.SecretCreate(ctx, swarm.SecretSpec{
		Annotations: annotations,
		Data:        spec.Data,
	})
	if err != nil {
		return fmt.Errorf("secret create %s: %w", spec.Name, err)
	}
	return nil
}

func (r *realClient) ConfigExists(ctx context.Context, name string) (bool, error) {
	_, _, err := r.c.ConfigInspectWithRaw(ctx, name)
	if err == nil {
		return true, nil
	}
	if cerrdefs.IsNotFound(err) || isNotFoundString(err) {
		return false, nil
	}
	return false, fmt.Errorf("config inspect %s: %w", name, err)
}

func (r *realClient) ConfigCreate(ctx context.Context, spec runtime.ConfigSpec) error {
	annotations := swarm.Annotations{Name: spec.Name}
	if len(spec.Labels) > 0 {
		annotations.Labels = spec.Labels
	}
	_, err := r.c.ConfigCreate(ctx, swarm.ConfigSpec{
		Annotations: annotations,
		Data:        spec.Data,
	})
	if err != nil {
		return fmt.Errorf("config create %s: %w", spec.Name, err)
	}
	return nil
}

// idempotentRemove maps "not found" to nil so teardown loops don't bail.
func idempotentRemove(err error, kind, name string) error {
	if err == nil {
		return nil
	}
	if cerrdefs.IsNotFound(err) || isNotFoundString(err) {
		return nil
	}
	return fmt.Errorf("%s remove %s: %w", kind, name, err)
}

func (r *realClient) SecretRemove(ctx context.Context, name string) error {
	return idempotentRemove(r.c.SecretRemove(ctx, name), "secret", name)
}

func (r *realClient) ConfigRemove(ctx context.Context, name string) error {
	return idempotentRemove(r.c.ConfigRemove(ctx, name), "config", name)
}

func (r *realClient) NetworkRemove(ctx context.Context, name string) error {
	return idempotentRemove(r.c.NetworkRemove(ctx, name), "network", name)
}

func (r *realClient) VolumeRemove(ctx context.Context, name string) error {
	return idempotentRemove(r.c.VolumeRemove(ctx, name, true), "volume", name)
}

// VolumeList returns the names of the volumes carrying the label
// labelKey=labelValue (teardown finds a stack's volumes via
// runtime.StackNamespaceLabel).
func (r *realClient) VolumeList(ctx context.Context, labelKey, labelValue string) ([]string, error) {
	vols, err := r.c.VolumeList(ctx, volume.ListOptions{
		Filters: filters.NewArgs(filters.Arg("label", labelKey+"="+labelValue)),
	})
	if err != nil {
		return nil, fmt.Errorf("docker volume ls: %w", err)
	}
	var out []string
	for _, v := range vols.Volumes {
		out = append(out, v.Name)
	}
	return out, nil
}

func (r *realClient) VolumeInspect(ctx context.Context, name string) (runtime.Volume, error) {
	v, err := r.c.VolumeInspect(ctx, name)
	if err != nil {
		return runtime.Volume{}, fmt.Errorf("volume inspect %s: %w", name, err)
	}
	return runtime.Volume{
		Name:       v.Name,
		Driver:     v.Driver,
		Device:     v.Options["device"],
		Mountpoint: v.Mountpoint,
		Bind:       v.Options["o"] == "bind",
	}, nil
}

func (r *realClient) StackSecretNames(ctx context.Context, stackName string) ([]string, error) {
	svcs, err := r.c.ServiceList(ctx, swarm.ServiceListOptions{
		Filters: filters.NewArgs(filters.Arg("label", runtime.StackNamespaceLabel+"="+stackName)),
	})
	if err != nil {
		return nil, fmt.Errorf("docker service ls %s: %w", stackName, err)
	}
	seen := make(map[string]bool)
	var out []string
	for _, s := range svcs {
		if s.Spec.TaskTemplate.ContainerSpec == nil {
			continue
		}
		for _, sec := range s.Spec.TaskTemplate.ContainerSpec.Secrets {
			if !seen[sec.SecretName] {
				seen[sec.SecretName] = true
				out = append(out, sec.SecretName)
			}
		}
	}
	return out, nil
}

func (r *realClient) ServiceList(ctx context.Context) ([]runtime.Service, error) {
	svcs, err := r.c.ServiceList(ctx, swarm.ServiceListOptions{Status: true})
	if err != nil {
		return nil, fmt.Errorf("docker service ls: %w", err)
	}
	// Where each service is actually running.
	//
	// The io.pmcluster.node label says where a service was PLACED; only its
	// running task says where it IS. The two diverge exactly when a service has
	// ended up on a node other than the one it was assigned — the condition an
	// operator must be able to see without opening a shell, because the service
	// comes up beside an empty volume root when it happens.
	//
	// One task listing covers the whole page. Tasks name their node by ID, so
	// the node list is mapped once to hostnames. A failure here leaves
	// RunningNode empty: a missing placement hint must never fail the listing.
	// Only the first running task is recorded; a multi-replica service has
	// others, and the column is a locator, not an inventory.
	runningNode := map[string]string{}
	if tasks, err := r.c.TaskList(ctx, swarm.TaskListOptions{
		Filters: filters.NewArgs(filters.Arg("desired-state", "running")),
	}); err == nil {
		hostByNodeID := map[string]string{}
		if nodes, err := r.c.NodeList(ctx, swarm.NodeListOptions{}); err == nil {
			hostByNodeID = nodeHostnames(nodes)
		}
		for _, t := range tasks {
			if _, seen := runningNode[t.ServiceID]; seen {
				continue
			}
			if host := hostByNodeID[t.NodeID]; host != "" {
				runningNode[t.ServiceID] = host
			}
		}
	}

	out := make([]runtime.Service, 0, len(svcs))
	for _, s := range svcs {
		spec := s.Spec
		desired := uint64(0)
		if spec.Mode.Replicated != nil && spec.Mode.Replicated.Replicas != nil {
			desired = *spec.Mode.Replicated.Replicas
		}

		if spec.Mode.Global != nil {
			desired = s.ServiceStatus.RunningTasks
		}
		image := ""
		if c := spec.TaskTemplate.ContainerSpec; c != nil {
			image = c.Image
		}
		mode := ""
		switch {
		case spec.Mode.Replicated != nil:
			mode = "replicated"
		case spec.Mode.Global != nil:
			mode = "global"
		}
		runOnce := false
		if rp := spec.TaskTemplate.RestartPolicy; rp != nil {
			// One-shot jobs: either the classic run-once shape (restart
			// condition none) or the depends_on shape (restart on-failure with
			// bounded retries, rendered by the manifest writer for run-once
			// services that wait on a dependency). Both mean "a finished task
			// is a completed job, not a degraded service".
			switch {
			case rp.Condition == swarm.RestartPolicyConditionNone:
				runOnce = true
			case rp.Condition == swarm.RestartPolicyConditionOnFailure && rp.MaxAttempts != nil && *rp.MaxAttempts > 0:
				runOnce = true
			}
		}
		// Best-effort local-image age: an old cached image (from a time when
		// registry auth was missing or the image was never refreshed) is a
		// silent-staleness signal the console should surface. Failure to
		// inspect means the image is not cached locally — ImageCreated stays 0.
		// Cached across calls; see imageCreated.
		var imageCreated int64
		if image != "" {
			imageCreated = r.imageCreated(ctx, image)
		}
		// Surface a paused/rolling update: the orchestrator froze convergence
		// because a task failed — the error string is the actionable detail.
		updateState, updateError := "", ""
		if us := s.UpdateStatus; us != nil {
			updateState = string(us.State)
			updateError = us.Message
		}
		// Copy the spec labels so callers don't alias the SDK's response map;
		// drift detection and the console read them after ServiceList returns.
		labels := make(map[string]string, len(s.Spec.Labels))
		for k, v := range s.Spec.Labels {
			labels[k] = v
		}
		var containerLabels map[string]string
		if cs := s.Spec.TaskTemplate.ContainerSpec; cs != nil && len(cs.Labels) > 0 {
			containerLabels = make(map[string]string, len(cs.Labels))
			for k, v := range cs.Labels {
				containerLabels[k] = v
			}
		}
		out = append(out, runtime.Service{
			ID:              s.ID,
			Name:            s.Spec.Name,
			Stack:           s.Spec.Labels[runtime.StackNamespaceLabel],
			Replicas:        s.ServiceStatus.RunningTasks,
			Desired:         desired,
			Image:           image,
			Mode:            mode,
			RunOnce:         runOnce,
			ImageCreated:    imageCreated,
			UpdatedAt:       s.UpdatedAt.Unix(),
			UpdateState:     updateState,
			UpdateError:     updateError,
			Node:            s.Spec.Labels[runtime.NodeLabel],
			RunningNode:     runningNode[s.ID],
			Platform:        s.Spec.Labels[runtime.PlatformLabel] == "true",
			Labels:          labels,
			ContainerLabels: containerLabels,
		})
	}
	return out, nil
}

// nodeHostnames maps node IDs to hostnames for the running-node join.
//
// Description.Hostname is the field that actually holds the hostname.
// Spec.Annotations.Name looks like the obvious source and is empty on every
// node this cluster has produced, so a join keyed on it resolves nothing and
// leaves the column silently blank — which is precisely what a wrong guess here
// costs, since an empty result is indistinguishable from "no task running".
func nodeHostnames(nodes []swarm.Node) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, n := range nodes {
		host := n.Description.Hostname
		if host == "" {
			host = n.Spec.Name
		}
		out[n.ID] = host
	}
	return out
}

// ServiceInspect resolves a service by name or ID to a read-only snapshot.
func (r *realClient) ServiceInspect(ctx context.Context, name string) (runtime.ServiceInspectResult, error) {
	svc, _, err := r.c.ServiceInspectWithRaw(ctx, name, swarm.ServiceInspectOptions{})
	if err != nil {
		return runtime.ServiceInspectResult{}, fmt.Errorf("service inspect %s: %w", name, err)
	}
	labels := svc.Spec.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	image := ""
	var constraints []string
	if pl := svc.Spec.TaskTemplate.Placement; pl != nil {
		constraints = append(constraints, pl.Constraints...)
	}
	var ports []runtime.ServicePort
	for _, p := range svc.Endpoint.Ports {
		ports = append(ports, runtime.ServicePort{
			Target: p.TargetPort, Published: p.PublishedPort, Mode: string(p.PublishMode),
		})
	}
	var mounts []runtime.Mount
	var env []string
	if c := svc.Spec.TaskTemplate.ContainerSpec; c != nil {
		image = c.Image
		env = append(env, c.Env...)
		for _, m := range c.Mounts {
			mounts = append(mounts, runtime.Mount{Type: string(m.Type), Source: m.Source, Target: m.Target})
		}
	}
	return runtime.ServiceInspectResult{
		ID:          svc.ID,
		Name:        svc.Spec.Name,
		Image:       image,
		Labels:      labels,
		Env:         env,
		Mounts:      mounts,
		Constraints: constraints,
		Ports:       ports,
	}, nil
}

// ServiceTasks returns the task history for a service, newest last. The node
// hostname is resolved via the current node list.
func (r *realClient) ServiceTasks(ctx context.Context, serviceID string) ([]runtime.ServiceTask, error) {
	svc, err := r.ServiceInspect(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	tasks, err := r.c.TaskList(ctx, swarm.TaskListOptions{
		Filters: filters.NewArgs(filters.Arg("service", svc.ID)),
	})
	if err != nil {
		return nil, fmt.Errorf("task list %s: %w", svc.Name, err)
	}
	// Map node IDs to hostnames once.
	hosts := map[string]string{}
	if nodes, nerr := r.NodeList(ctx); nerr == nil {
		for _, n := range nodes {
			hosts[n.ID] = n.Hostname
		}
	}
	out := make([]runtime.ServiceTask, 0, len(tasks))
	for _, t := range tasks {
		started, finished := int64(0), int64(0)
		if !t.Status.Timestamp.IsZero() {
			started = t.Status.Timestamp.Unix()
		}
		msg := t.Status.Message
		if msg == "" {
			msg = t.Status.Err
		}
		// ContainerStatus is nil for a task that never got a container (pending, rejected),
		// so the exit code has to be read defensively — the task list must not panic on it.
		exitCode := 0
		if t.Status.ContainerStatus != nil {
			exitCode = int(t.Status.ContainerStatus.ExitCode)
		}
		out = append(out, runtime.ServiceTask{
			TaskID:     t.ID,
			Node:       hosts[t.NodeID],
			Slot:       int64(t.Slot),
			State:      string(t.Status.State),
			Error:      msg,
			ExitCode:   exitCode,
			StartedAt:  started,
			FinishedAt: finished,
		})
	}
	return out, nil
}

// ServiceLogs tails a service's combined stdout/stderr, preserving stream
// tags and chronological order. Tail is clamped to [1, 2000].
func (r *realClient) ServiceLogs(ctx context.Context, serviceID string, tail int) ([]runtime.LogLine, error) {
	if tail < 1 {
		tail = 1
	}
	if tail > 2000 {
		tail = 2000
	}
	svc, _, err := r.c.ServiceInspectWithRaw(ctx, serviceID, swarm.ServiceInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("service inspect %s: %w", serviceID, err)
	}
	tty := false
	if c := svc.Spec.TaskTemplate.ContainerSpec; c != nil {
		tty = c.TTY
	}

	rc, err := r.c.ServiceLogs(ctx, svc.ID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       strconv.Itoa(tail),
	})
	if err != nil {
		return nil, fmt.Errorf("service logs %s: %w", svc.Spec.Name, err)
	}
	defer rc.Close()

	if tty {
		// TTY services stream raw (un-multiplexed) stdout.
		raw, err := io.ReadAll(rc)
		if err != nil {
			return nil, fmt.Errorf("service logs %s: %w", svc.Spec.Name, err)
		}
		return splitLines("stdout", string(raw)), nil
	}

	// Multiplexed stream: parse 8-byte headers, keep interleaved order.
	return demuxLines(rc, tail)
}

// demuxLines reads a Docker multiplexed stream and returns up to tail lines
// tagged with their stream, preserving the interleaved order. The header is
// [streamType(1) pad(3) size(4, big-endian)] followed by size payload bytes.
func demuxLines(r io.Reader, tail int) ([]runtime.LogLine, error) {
	all := make([]runtime.LogLine, 0, tail)
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("read log stream: %w", err)
		}
		size := int(hdr[4])<<24 | int(hdr[5])<<16 | int(hdr[6])<<8 | int(hdr[7])
		if size <= 0 || size > 16<<20 {
			break
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, fmt.Errorf("read log frame: %w", err)
		}
		stream := "stdout"
		if hdr[0] == 2 {
			stream = "stderr"
		}
		all = append(all, splitLines(stream, string(buf))...)
		if len(all) > tail {
			all = all[len(all)-tail:]
		}
	}
	return all, nil
}

// splitLines splits raw output into non-empty lines tagged with their stream.
func splitLines(stream, s string) []runtime.LogLine {
	var out []runtime.LogLine
	for _, ln := range strings.Split(s, "\n") {
		if ln == "" {
			continue
		}
		out = append(out, runtime.LogLine{Stream: stream, Line: ln})
	}
	return out
}

// ServiceRestart forces a rolling restart by bumping the spec's ForceUpdate
// counter and pushing the spec with its current version.
func (r *realClient) ServiceRestart(ctx context.Context, serviceID string) error {
	svc, _, err := r.c.ServiceInspectWithRaw(ctx, serviceID, swarm.ServiceInspectOptions{})
	if err != nil {
		return fmt.Errorf("service inspect %s: %w", serviceID, err)
	}
	svc.Spec.TaskTemplate.ForceUpdate++
	if _, err := r.c.ServiceUpdate(ctx, svc.ID, svc.Version, svc.Spec, swarm.ServiceUpdateOptions{}); err != nil {
		return fmt.Errorf("service restart %s: %w", svc.Spec.Name, err)
	}
	return nil
}

// ContainerMounts lists every bind mount on this node.
//
// One API call: the container list carries both the labels and the mount table,
// so there is no per-container inspect and no swarm access involved — a worker
// can answer this about itself, which is the whole point.
func (r *realClient) ContainerMounts(ctx context.Context) ([]runtime.HostMount, error) {
	cs, err := r.c.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("container list: %w", err)
	}
	out := make([]runtime.HostMount, 0, len(cs))
	for _, c := range cs {
		stack := c.Labels[runtime.StackNamespaceLabel]
		for _, m := range c.Mounts {
			// Named volumes are not how this platform stores stack data: every
			// stateful volume is a bind mount under the volume root, which is what
			// makes the directory tree meaningful. Anonymous/tmpfs mounts say
			// nothing about which stack owns a directory.
			if m.Type != "bind" || m.Source == "" {
				continue
			}
			out = append(out, runtime.HostMount{
				Source:      m.Source,
				Destination: m.Destination,
				Stack:       stack,
			})
		}
	}
	return out, nil
}

// ScaleService sets a replicated service's desired replica count.
//
// A global service is refused rather than silently left alone: there is no
// replica count to set, and a caller that believes it paused the workload while
// the workload keeps writing is the worst possible outcome of a restore.
func (r *realClient) ScaleService(ctx context.Context, serviceID string, replicas uint64) error {
	svc, _, err := r.c.ServiceInspectWithRaw(ctx, serviceID, swarm.ServiceInspectOptions{})
	if err != nil {
		return fmt.Errorf("service inspect %s: %w", serviceID, err)
	}
	if svc.Spec.Mode.Global != nil {
		return fmt.Errorf("service %s is global — a global service has no replica count to scale", svc.Spec.Name)
	}
	if svc.Spec.Mode.Replicated == nil {
		svc.Spec.Mode.Replicated = &swarm.ReplicatedService{}
	}
	n := replicas
	svc.Spec.Mode.Replicated.Replicas = &n
	if _, err := r.c.ServiceUpdate(ctx, svc.ID, svc.Version, svc.Spec, swarm.ServiceUpdateOptions{}); err != nil {
		return fmt.Errorf("scale %s to %d: %w", svc.Spec.Name, replicas, err)
	}
	return nil
}

// ServiceExec runs a fixed argv non-interactively in the first running task
// whose container is reachable from this node. The daemon only has its own
// docker socket, so tasks running on other swarm nodes cannot be exec'd here;
// a clear error is returned in that case.
func (r *realClient) ServiceExec(ctx context.Context, serviceID string, argv []string) (*runtime.ExecResult, error) {
	svc, err := r.ServiceInspect(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	tasks, err := r.c.TaskList(ctx, swarm.TaskListOptions{
		Filters: filters.NewArgs(filters.Arg("service", svc.ID)),
	})
	if err != nil {
		return nil, fmt.Errorf("task list %s: %w", svc.Name, err)
	}

	var lastErr error
	for _, t := range tasks {
		if t.Status.State != swarm.TaskStateRunning || t.Status.ContainerStatus == nil {
			continue
		}
		cid := t.Status.ContainerStatus.ContainerID
		if cid == "" {
			continue
		}
		res, err := r.execInContainer(ctx, cid, argv)
		if err != nil {
			lastErr = err
			continue
		}
		return res, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("service %s: no running task reachable on this node: %w", svc.Name, lastErr)
	}
	return nil, fmt.Errorf("service %s: no running task on this node (tasks run on other nodes — use ssh + docker exec)", svc.Name)
}

// ServiceExecAttach starts an interactive (TTY, stdin-attached) exec session
// in the first running task of the service reachable from this node. The
// returned stream reads the raw TTY output and writes stdin; callers must
// Close it. rows/cols seed the terminal size (0,0 → 80x24).
func (r *realClient) ServiceExecAttach(ctx context.Context, serviceID string, argv []string, rows, cols uint) (runtime.ExecStream, error) {
	svc, err := r.ServiceInspect(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	tasks, err := r.c.TaskList(ctx, swarm.TaskListOptions{
		Filters: filters.NewArgs(filters.Arg("service", svc.ID)),
	})
	if err != nil {
		return nil, fmt.Errorf("task list %s: %w", svc.Name, err)
	}

	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}

	var lastErr error
	for _, t := range tasks {
		if t.Status.State != swarm.TaskStateRunning || t.Status.ContainerStatus == nil {
			continue
		}
		cid := t.Status.ContainerStatus.ContainerID
		if cid == "" {
			continue
		}
		st, err := r.execAttachContainer(ctx, cid, argv, rows, cols)
		if err != nil {
			lastErr = err
			continue
		}
		return st, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("service %s: no running task reachable on this node: %w", svc.Name, lastErr)
	}
	return nil, fmt.Errorf("service %s: no running task on this node (tasks run on other nodes — use ssh + docker exec)", svc.Name)
}

// ContainerExecAttach is execAttachContainer for callers outside this package: the on-demand shell
// execs into a container ID it resolved itself, not into a (stack, service) pair.
func (r *realClient) ContainerExecAttach(ctx context.Context, containerID string, argv []string, rows, cols uint) (runtime.ExecStream, error) {
	return r.execAttachContainer(ctx, containerID, argv, rows, cols)
}

// execAttachContainer creates a TTY exec with stdin attached and hijacks the
// connection. With Tty:true docker streams raw bytes (no stdcopy framing), so
// the hijacked conn is used directly as the duplex stream.
func (r *realClient) execAttachContainer(ctx context.Context, containerID string, argv []string, rows, cols uint) (runtime.ExecStream, error) {
	cfg := container.ExecOptions{
		Cmd:          argv,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
	}
	created, err := r.c.ContainerExecCreate(ctx, containerID, cfg)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	if rows > 0 && cols > 0 {
		if err := r.c.ContainerExecResize(ctx, created.ID, container.ResizeOptions{
			Height: rows,
			Width:  cols,
		}); err != nil {
			// Non-fatal: the session still works at the default size.
			_ = err
		}
	}
	hij, err := r.c.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{
		Tty: true,
	})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	return &execStream{
		conn:   hij.Conn,
		reader: hij.Reader,
		cli:    r.c,
		execID: created.ID,
		done:   make(chan struct{}),
	}, nil
}

// execStream adapts a hijacked TTY exec connection to runtime.ExecStream.
// Read comes from the (buffered) hijack reader, Write goes straight to the
// raw connection, Resize asks the engine to change the TTY size, and Wait
// polls the exec inspect until the session ends.
type execStream struct {
	conn   net.Conn
	reader *bufio.Reader
	cli    client.APIClient
	execID string

	mu       sync.Mutex
	closed   bool
	exitCode int
	waited   bool
	done     chan struct{}
}

func (s *execStream) Read(p []byte) (int, error) {
	return s.reader.Read(p)
}

func (s *execStream) Write(p []byte) (int, error) {
	return s.conn.Write(p)
}

func (s *execStream) Resize(ctx context.Context, rows, cols uint) error {
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	return s.cli.ContainerExecResize(ctx, s.execID, container.ResizeOptions{
		Height: rows,
		Width:  cols,
	})
}

func (s *execStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	err := s.conn.Close()
	select {
	case <-s.done:
	default:
		close(s.done)
	}
	return err
}

func (s *execStream) Wait(ctx context.Context) (int, error) {
	s.mu.Lock()
	if s.waited {
		s.mu.Unlock()
		return s.exitCode, nil
	}
	s.waited = true
	s.mu.Unlock()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-s.done:
			return s.exitCode, nil
		case <-ticker.C:
			insp, err := s.cli.ContainerExecInspect(ctx, s.execID)
			if err != nil {
				// Exec gone: treat as ended with an unknown-but-finished code.
				s.exitCode = 0
				return s.exitCode, nil
			}
			if !insp.Running {
				s.exitCode = insp.ExitCode
				return s.exitCode, nil
			}
		}
	}
}

// execInContainer creates + attaches + inspects a non-interactive exec.
func (r *realClient) execInContainer(ctx context.Context, containerID string, argv []string) (*runtime.ExecResult, error) {
	cfg := container.ExecOptions{
		Cmd:          argv,
		AttachStdin:  false,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
	}
	created, err := r.c.ContainerExecCreate(ctx, containerID, cfg)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	hij, err := r.c.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	defer hij.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, hij.Reader); err != nil {
		return nil, fmt.Errorf("exec read: %w", err)
	}

	insp, err := r.c.ContainerExecInspect(ctx, created.ID)
	if err != nil {
		return nil, fmt.Errorf("exec inspect: %w", err)
	}
	return &runtime.ExecResult{
		ExitCode: insp.ExitCode,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}, nil
}

func (r *realClient) NodeList(ctx context.Context) ([]runtime.Node, error) {
	nodes, err := r.c.NodeList(ctx, swarm.NodeListOptions{})
	if err != nil {
		return nil, fmt.Errorf("docker node ls: %w", err)
	}
	out := make([]runtime.Node, 0, len(nodes))
	for _, n := range nodes {
		var addr string
		if n.ManagerStatus != nil {
			addr = n.ManagerStatus.Addr
		}
		// Copy the spec labels so callers don't alias the SDK's response map.
		labels := make(map[string]string, len(n.Spec.Labels))
		for k, v := range n.Spec.Labels {
			labels[k] = v
		}
		out = append(out, runtime.Node{
			ID:            n.ID,
			Hostname:      n.Description.Hostname,
			Role:          string(n.Spec.Role),
			Availability:  string(n.Spec.Availability),
			Status:        string(n.Status.State),
			IsLeader:      n.ManagerStatus != nil && n.ManagerStatus.Leader,
			EngineVersion: n.Description.Engine.EngineVersion,
			Address:       addr,
			CreatedAt:     n.CreatedAt.Unix(),
			UpdatedAt:     n.UpdatedAt.Unix(),
			Labels:        labels,
		})
	}
	return out, nil
}

func (r *realClient) JoinTokens(ctx context.Context) (runtime.JoinTokens, error) {
	sw, err := r.c.SwarmInspect(ctx)
	if err != nil {
		return runtime.JoinTokens{}, fmt.Errorf("docker swarm inspect: %w", err)
	}
	return runtime.JoinTokens{
		Worker:  sw.JoinTokens.Worker,
		Manager: sw.JoinTokens.Manager,
	}, nil
}

// SwarmID returns the live Swarm cluster ID (the Raft cluster identity,
// swarm.ClusterInfo.ID). It changes whenever the Swarm is re-initialised
// (docker swarm leave --force + swarm init), which is exactly the signal
// `cluster update` uses to force-redeploy everything from the DB.
func (r *realClient) SwarmID(ctx context.Context) (string, error) {
	sw, err := r.c.SwarmInspect(ctx)
	if err != nil {
		return "", fmt.Errorf("docker swarm inspect: %w", err)
	}
	return sw.ID, nil
}

// SetNodeLabel adds or replaces a label on a swarm node. It inspects the node
// for its current version (optimistic concurrency) before updating the spec.
//
// An empty value REMOVES the key rather than storing "": every caller uses ""
// to mean "clear this label" (demoting a storage node, losing leadership), and
// a label that exists with an empty value still matches `node.labels.x == ""`
// in a placement preference — the opposite of what clearing is for.
func (r *realClient) SetNodeLabel(ctx context.Context, nodeID, key, value string) error {
	// "update out of sequence" is Swarm's optimistic-concurrency refusal: the node
	// changed between this inspect and this update. Measured on a live cluster — the
	// reconcile reported "could not label storage node node-4-m (node update: rpc
	// error: code = Unknown desc = update out of sequence)" and left the platform
	// running a step short. It is a RACE, not a bad label: two writers (a reconcile
	// pass, an adoption draining the node, an operator's `docker node update`), and the
	// loser has to re-read. Retrying is the whole fix, and the same one stacks.go
	// already applies to service updates.
	var lastErr error
	for attempt := 0; attempt < nodeUpdateAttempts; attempt++ {
		info, _, err := r.c.NodeInspectWithRaw(ctx, nodeID)
		if err != nil {
			return fmt.Errorf("node inspect: %w", err)
		}
		if value == "" {
			if _, ok := info.Spec.Labels[key]; !ok {
				return nil
			}
			delete(info.Spec.Labels, key)
		} else {
			if info.Spec.Labels == nil {
				info.Spec.Labels = map[string]string{}
			}
			info.Spec.Labels[key] = value
		}
		err = r.c.NodeUpdate(ctx, nodeID, info.Version, info.Spec)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isNodeUpdateRace(err) {
			return fmt.Errorf("node update: %w", err)
		}
		// Give the winner a moment to finish writing before re-reading; without this
		// the retry can collide with the same write again.
		select {
		case <-ctx.Done():
			return fmt.Errorf("node update: %w", ctx.Err())
		case <-time.After(nodeUpdateRetryDelay):
		}
	}
	return fmt.Errorf("node update: %w", lastErr)
}

// nodeUpdateAttempts is 3: the loss is a race with one other writer, so a second
// attempt almost always wins, and a third covers a reconcile pass and an operator
// click landing together. More than that is a loop, not a retry.
const nodeUpdateAttempts = 3

var nodeUpdateRetryDelay = 150 * time.Millisecond

// isNodeUpdateRace reports whether an update was refused because someone else wrote
// the node first. Anything else is a real error and must surface immediately.
func isNodeUpdateRace(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "update out of sequence")
}

// SetNodeRole promotes a node to manager or demotes it to worker. It inspects
// the node for its current version (optimistic concurrency) first, and is a
// no-op when the node already has the requested role.
//
// Swarm exposes no leadership-transfer API, so this is the only primitive that
// can force a new Raft leader: demote the leader, let the survivors elect one,
// then promote it back. `cluster leader` sequences exactly that, and refuses
// when the manager count cannot absorb the temporary demotion.
func (r *realClient) SetNodeRole(ctx context.Context, nodeID, role string) error {
	var want swarm.NodeRole
	switch role {
	case "manager":
		want = swarm.NodeRoleManager
	case "worker":
		want = swarm.NodeRoleWorker
	default:
		return fmt.Errorf("node role %q: must be \"manager\" or \"worker\"", role)
	}
	// Same optimistic-concurrency race as SetNodeLabel, and worse when lost: a refused
	// demotion leaves the quorum as it was while the caller believes it changed. Retry
	// by re-inspecting, which is the only way to get a version Swarm will accept.
	var lastErr error
	for attempt := 0; attempt < nodeUpdateAttempts; attempt++ {
		info, _, err := r.c.NodeInspectWithRaw(ctx, nodeID)
		if err != nil {
			return fmt.Errorf("node inspect: %w", err)
		}
		if info.Spec.Role == want {
			return nil
		}
		info.Spec.Role = want
		err = r.c.NodeUpdate(ctx, nodeID, info.Version, info.Spec)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isNodeUpdateRace(err) {
			return fmt.Errorf("node update: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("node update: %w", ctx.Err())
		case <-time.After(nodeUpdateRetryDelay):
		}
	}
	return fmt.Errorf("node update: %w", lastErr)
}

func (r *realClient) SecretList(ctx context.Context, labelKey, labelValue string) ([]string, error) {
	opts := swarm.SecretListOptions{}
	if labelKey != "" {
		opts.Filters = filters.NewArgs()
		opts.Filters.Add("label", labelKey+"="+labelValue)
	}
	secrets, err := r.c.SecretList(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("secret list: %w", err)
	}
	names := make([]string, 0, len(secrets))
	for _, s := range secrets {
		names = append(names, s.Spec.Name)
	}
	return names, nil
}

func (r *realClient) ConfigList(ctx context.Context, labelKey, labelValue string) ([]string, error) {
	opts := swarm.ConfigListOptions{}
	if labelKey != "" {
		opts.Filters = filters.NewArgs()
		opts.Filters.Add("label", labelKey+"="+labelValue)
	}
	configs, err := r.c.ConfigList(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("config list: %w", err)
	}
	names := make([]string, 0, len(configs))
	for _, c := range configs {
		names = append(names, c.Spec.Name)
	}
	return names, nil
}

func (r *realClient) ConfigInspect(ctx context.Context, name string) (runtime.ConfigInspectResult, error) {
	cfg, _, err := r.c.ConfigInspectWithRaw(ctx, name)
	if err != nil {
		return runtime.ConfigInspectResult{}, fmt.Errorf("config inspect: %w", err)
	}
	return runtime.ConfigInspectResult{Labels: cfg.Spec.Labels, Data: cfg.Spec.Data}, nil
}

// swarm attribute keys carried on event Actor.Attributes. Stack already has
// runtime.StackNamespaceLabel (com.docker.stack.namespace); the service name
// and node ID ride alongside it on swarm-scoped events.
const (
	swarmServiceNameLabel = "com.docker.swarm.service.name"
	swarmNodeIDLabel      = "com.docker.swarm.node.id"
)

// eventFromMessage maps a raw Docker events.Message to a neutral runtime.Event,
// enriching it with the swarm attribute labels the reconcile loop keys on.
func eventFromMessage(msg events.Message) runtime.Event {
	return runtime.Event{
		Type:      string(msg.Type),
		Action:    string(msg.Action),
		Stack:     msg.Actor.Attributes[runtime.StackNamespaceLabel],
		Service:   msg.Actor.Attributes[swarmServiceNameLabel],
		NodeID:    msg.Actor.Attributes[swarmNodeIDLabel],
		Timestamp: msg.Time,
	}
}

// Events streams the daemon's event stream from `since` onward, mapping each
// raw events.Message to a neutral runtime.Event. The returned event channel is
// closed when ctx is cancelled or the source stream ends; a non-cancellation
// error is delivered on the error channel first, then both channels close.
func (r *realClient) Events(ctx context.Context, since time.Time) (<-chan runtime.Event, <-chan error) {
	msgs, errs := r.c.Events(ctx, events.ListOptions{Since: since.Format(time.RFC3339)})

	evCh := make(chan runtime.Event)
	outErrs := make(chan error)

	go func() {
		defer close(evCh)
		defer close(outErrs)
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-msgs:
				if !ok {
					return
				}
				// Healthchecks and execs are not changes to what anything
				// converges to, and docker emits three events per healthcheck
				// probe (exec_create, exec_start, exec_die) for every container
				// that has one. Measured on the live cluster: without this drop,
				// the leader ran a full reconcile pass — re-rendering 18 stacks
				// — every ~3.1 s, and the same stream is what made the OTel
				// collector rebuild a filelog receiver roughly once a second.
				if isEventNoise(msg) {
					continue
				}
				ev := eventFromMessage(msg)
				select {
				case evCh <- ev:
				case <-ctx.Done():
					return
				}
			case err, ok := <-errs:
				if !ok {
					return
				}
				if err == nil {
					continue
				}
				// The SDK closes the stream with io.EOF once the daemon's
				// event feed ends; that is a clean stop, not an error.
				if errors.Is(err, io.EOF) {
					return
				}
				// Cancellation is expected on ctx teardown and already
				// handled by the ctx.Done() branch; swallow it here.
				if ctx.Err() != nil {
					return
				}
				// A genuine error: surface it once, then stop.
				select {
				case outErrs <- err:
				case <-ctx.Done():
				}
				return
			}
		}
	}()

	return evCh, outErrs
}

// isEventNoise reports the events that cannot change what the reconcile pass
// converges. A healthcheck is an exec inside a running container: it changes no
// image, no config, no replica count, no health of the SWARM — only the
// container's health field, which docker reports as `health_status: …`.
//
// Kept to the exact prefixes rather than "anything container-ish" so a real task
// death (die, oom, kill) still wakes the loop.
func isEventNoise(msg events.Message) bool {
	a := string(msg.Action)
	if strings.HasPrefix(a, "exec_") || strings.HasPrefix(a, "health_status") {
		return true
	}
	// Swarm refreshes every node's record continuously (measured: 11 `node update`
	// events in 8 seconds on a four-node cluster), and that is the rest of what kept
	// a pass running every ~3s. The pass lists and inspects the nodes itself, so a
	// node update carries nothing it would not read anyway; a node that genuinely
	// goes Down is picked up by the safety-net tick within a minute.
	if msg.Type == "node" && a == "update" {
		return true
	}
	return false
}

// isNotFoundString is a fallback for older daemons whose error doesn't
// satisfy errdefs.IsNotFound. Belt-and-braces.
func isNotFoundString(err error) bool {
	if err == nil {
		return false
	}
	var msg []byte
	msg = append(msg, err.Error()...)
	return bytes.Contains(bytes.ToLower(msg), []byte("not found")) ||
		bytes.Contains(bytes.ToLower(msg), []byte("no such")) ||
		errors.Is(err, errNotFound)
}

var errNotFound = errors.New("not found")
