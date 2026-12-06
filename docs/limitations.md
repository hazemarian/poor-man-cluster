# What pmcluster does not do

Every platform has a boundary. This page states this one plainly, because the alternative is finding out
from an issue thread. Nothing here is a bug report — these are consequences of building on Docker Swarm,
and in a few cases of choices made deliberately and recorded in the ADRs.

## Scheduler and jobs

**There is no scheduler in the control plane.** Nothing in pmcluster wakes up at 03:00 to create a task.
Periodic work runs inside a long-lived container that owns its own clock, or as a one-shot task that
something outside triggers. Why that trade was taken, and how to implement both shapes:
[scheduled-jobs.md](scheduled-jobs.md).

Consequences: no run history as objects, no retries, no concurrency policy, and a missed window is missed
unless the job writes its own marker.

## Network isolation

**Swarm has no NetworkPolicy equivalent.** Reachability is network membership: two tasks on the same
overlay can reach each other on any port, and there is no ACL to change that.

What follows, concretely:

- Each stack gets a private network (`<stack>_net`), so a job or a web service reaches its own database and
  siblings by bare name.
- Exposing a service (`expose.host`) adds it to `traefik-net` **and** `monitoring-net`. Every other exposed
  service is then reachable from it, by `<stack>_<service>`, without passing Traefik — so the SSO gate is
  not in that path.
- Types that never expose (databases, workers) stay isolated on their stack network.
- There is no per-stack ingress network option and no service-to-service authorisation. If two services must
  not talk, the only available control is application-level authentication between them.

Details and the exact names that resolve where: [network-topology.md](network-topology.md).

## Scaling

**Replicas are what the manifest says.** No autoscaling, no HPA equivalent, no queue-depth or CPU-driven
replica changes. A service scales by editing `replicas:` and deploying, or `pmcluster service grow`.

There is also no autoscaler for nodes: adding capacity means adding a machine and `pmcluster cluster join`.

## Availability and failure

- **One leader.** Managers form a Raft quorum, so one manager may fail without losing the cluster API; the
  leader's daemons stop, and the control loop stops reconciling until a new leader is elected.
- **Stateful services are not zero-downtime.** A task pinned to a volume cannot be rescheduled on another
  node with its data, so a node loss means a gap while the volume is reattached or restored.
- **Single region.** No multi-cluster federation, no cross-region failover, no geo-routing. A stack lives in
  one swarm.
- **No pod-disruption budgets.** Draining a node moves tasks; nothing throttles how many move at once.

## Secrets and credentials

- Secrets are AES-256-GCM in SQLite on the manager, with the key on the manager's filesystem
  (`/root/.pmcluster/.encryption_key`, 32 bytes, mode 600). **There is no KMS, HSM or external key store.**
  Root on a manager can decrypt everything.
- There is no secret versioning beyond what Docker Swarm provides (rotated objects get a revision), and no
  audit log of who read a secret.
- API keys have no expiry. Revocation is instant, but a leaked key is valid until revoked.

## Data protection

- **Backups are volume snapshots**, hourly, verified, mirrored in-cluster and offsite. That is filesystem
  consistency, not application consistency: a database's snapshot is the state of its files at freeze time.
- **No point-in-time recovery** for application databases. WAL/binlog shipping is the app's job if it needs
  it; the manifest DSL has no notion of it.
- **No cross-region replication** of the backup store beyond the configured S3/R2 target.

## Observability

- Logs, metrics and traces land in **Parseable** via OTLP. There is no Prometheus endpoint, no PromQL, no
  Grafana, and no alerting engine inside the platform — alerts are yours to wire against the data
  (`job_last_success_timestamp_seconds` and friends).
- Log retention is whatever Parseable is configured with; there is no archival tier.

## Platform surface

- **Docker Swarm is in maintenance mode upstream.** It works, it is stable, and it is not receiving new
  features. This is a deliberate trade: Swarm is the reason this runs on cheap hardware with no control
  plane to babysit, and the DSL boundary is what makes an exit possible — a stack renders to Compose, so
  the application definition is not trapped in a proprietary format.
- **Linux only.** No Windows nodes, no mixed-architecture guarantees: a bind-mounted binary or a single-arch
  image will fail on a node of the other architecture.
- **Image signing is not implemented.** No cosign verification, no admission policy on images. The registry
  credential is a pull credential, nothing more.
- **The console is single-tenant.** RBAC roles and per-stack API keys scope *access*, not *tenancy*: two
  customers on one cluster share its managers, its secrets store and its network fabric. Hosting several
  customers means several clusters.
