---
name: pmcluster-scheduled-jobs
description: "Use when adding a recurring job to a pmcluster stack."
version: 1.0.0
author: Hazem Arian
license: MIT
metadata:
  hermes:
    tags: [pmcluster, cron, scheduled-jobs, dsl, monitoring, run-once]
    related_skills: [pmcluster-app-deployment, pmcluster-observability, pmcluster-platform-conventions]
---

# Recurring jobs on pmcluster

Swarm has no scheduler. Nothing in it knows it is 03:00. So either the control plane watches the clock and
creates a container per run, or a container that is already running watches the clock itself.

**We do the second.** Not because the first is hard to write — it is a timer plus a `ForceUpdate` — but
because it makes every run depend on a manager being awake, puts a timetable in the leader-failover path, and
owes you catch-up, retries, history and a concurrency policy: a job controller inside a control plane whose
whole value is staying thin. And its failure is silent: a manager restarting at 03:00 fires nothing and
records nothing, so you learn about it from a customer.

The principle: **the control plane owns cluster state, the node runtime owns node work.** "Run this at 03:00"
is node work. Full reasoning, including why Kubernetes `CronJob` is not a counter-example, lives in
[`docs/scheduled-jobs.md`](../../docs/scheduled-jobs.md) — keep the two in step: a change to one is a change to
both, in the same commit.

## When to Use

- A stack needs work done periodically: backup, cleanup, digest, cache warm, polling an integration.
- A manifest has `run_once: true` and something must trigger it on a schedule.
- A "cron" container exists and fires twice, or at the wrong hour, or stopped after a deploy.
- Someone asks for a `schedule:` field in the DSL. There is not one, deliberately — this is why.

## Choose the shape

| | **A — service owns its clock** (default) | **B — one-shot task + trigger** |
|---|---|---|
| manager needed at fire time | no | yes |
| fresh container per run | no | yes |
| state leaks between runs | yes (process resets, filesystem does not) | none |
| catch-up after downtime | you implement it | systemd `Persistent=true` |
| retries | you implement them | trigger again |

**A unless a long-lived container would be a liability.** Backups, cleanups, emails, pollers → A. Migrations,
heavy batches, anything that leaks memory or temp files → B.

## Pattern A — the manifest

Copy `templates/scheduled-job.yaml`. The shape that matters:

```yaml
services:
  nightly:
    image: ${registry}/housekeeping:${version}
    replicas: 1                     # 2 replicas = 2 clocks = 2 runs
    command: ["/app/housekeeping", "--once"]
    env:
      TZ: Europe/Istanbul           # containers are UTC unless told otherwise
    secrets: [housekeeping_db_password]
    volumes: [housekeeping_state:/var/lib/housekeeping]
```

The scheduling lives in the image. Best to worst:

1. **The app schedules itself** — loop inside, run the work in a child process, log the outcome. It survives a
   restart because the next fire is computed from the wall clock, not from uptime.
2. **`crond` in the image** — `command: ["crond", "-f", "-l", "8"]` plus a baked crontab. Fine for shell
   jobs; `crond` has no memory, so a restart during the target minute simply misses that run.
3. **A sleep loop in the entrypoint** — `["sh", "-c", "while :; do /app/job; sleep 86400; done"]`. Drifts by
   the job's duration, so a "daily" job slowly walks around the clock.

A job is a service, so it inherits the stack's private network (reach the app as `api:8080`), the stack's
Swarm secrets (`/run/secrets/...`), and stdout collection. That is the part people expect to have to build
and do not.

## Pattern B — one-shot task plus trigger

```yaml
services:
  report:
    image: ${registry}/report:${version}
    run_once: true          # → restart_policy: condition none
```

```bash
pmcluster service restart housekeeping report      # bumps ForceUpdate → a new task
```

Put the timetable on a manager with systemd, so catch-up and failure notification are systemd's problem and
not yours: `references/pattern-b-trigger.md`.

## Monitoring

- **Logs are automatic.** The collector builds a filelog receiver per container, so the job's stdout is in
  Parseable with the container's identity attached — no sidecar, no config. Opt out only with
  `skip_filelog: true`.
- **Container metrics are automatic** (`docker_stats`): CPU/memory of the job.
- **Run-level truth is not.** A container printing nothing looks identical to a container that is idle. Emit
  one summary line per run, always the same shape:

  ```json
  {"event":"job_run","job":"nightly","slot":"2026-11-24T03:00:00Z","exit":0,"dur_ms":41312}
  ```

  `slot` is when the run was DUE, not when it started — that is what makes "did the 03:00 run happen"
  answerable. Emit it even on failure.
- **Metrics, three instruments, nothing else:** `job_runs_total{job,status}` (counter),
  `job_last_success_timestamp_seconds` (gauge), `job_duration_seconds` (histogram). Never label by slot or run
  id — cardinality kills the backend for everyone. OTLP goes to the collector by its **prefixed** name:
  `http://observability_otel-collector:4318`, which needs `networks: [monitoring-net]` on the service.
- **The alert that matters:** `job_last_success_timestamp_seconds < now - 26h`. One rule catches a crashed
  loop, a hung run, a skipped window and a wrong clock. Absence cannot be seen in a counter.

Commands: `pmcluster service logs <stack> <service>` for raw output;
`pmcluster observability logs --service <stack>/<service> --range 24h` through the pipeline. `pmcluster logs`
is NOT this — it prints the daemon's own log file.

## Pitfalls

- **`replicas` must be 1**, and `mode: global` is worse: one fire per node. Two replicas are two independent
  clocks with no coordination.
- **`TZ` is not inherited.** A 03:00 job meant for Istanbul fires at 06:00 local without `env: {TZ: ...}` (and
  tzdata in the image).
- **No `healthcheck` on a scheduler.** It is idle between fires; a probe on it fails by design.
- **The internal port needs no declaration.** A job reaching an app's internal `9000` just dials `api:9000`;
  ports are reachable between services on the same network whether or not the manifest mentions them. Do NOT
  list such a port under `ports:` — `PortSpec` publishes `target` when `published` is absent, which binds it
  on every node, a far wider door than Traefik-only routing.
- **Bind `0.0.0.0`, never `127.0.0.1`.** A loopback listener is unreachable from a sibling; this is the usual
  cause of "works with curl inside the container".
- **Bare service names are only safe inside the stack.** Each stack gets `<stack>_net`, where `api` is
  unambiguous. On a shared overlay (`traefik-net`, `monitoring-net`) only `<stack>_<service>` resolves
  reliably: a bare `web` on `monitoring-net` resolves to whichever stack registered that alias — verified on
  the live cluster, where four stacks all publish a `web` alias on the same network.
- **`expose.host` silently adds BOTH `traefik-net` and `monitoring-net`.** So exposed apps can already reach
  the collector, and each other, with no auth in between; a job or worker that is NOT exposed is on its stack
  net only and must be given `monitoring-net` explicitly to emit OTLP. Databases stay isolated — verified:
  a `_db` container carries only its `<stack>_net`.
- **A hung run skips the next fire.** The loop is sequential, so runs never overlap — but a job without a
  timeout stops firing silently. Bound every run.
- **A deploy restarts the clock.** Any `deploy` or `service restart` restarts the container; if the next fire
  is "now + interval" the schedule has just moved. Compute it from the wall clock.
- **A finished `run_once` service sits at 0/1 with task `Complete`.** That is healthy — the reconcile loop
  counts it as such. Do not "fix" it with replicas.

## Verify before reporting success

1. `pmcluster deploy show <stack>` — the service is 1/1 with the image you meant.
2. Trigger one run deliberately (a `--once` flag, or restart at a known time) and read the summary line in
   `pmcluster service logs <stack> <svc>` — exit code and duration, not just "it started".
3. Wait for one real scheduled fire and confirm a second summary line with the expected `slot`.
4. Prove the clock: check the container's timezone (`pmcluster service exec <stack> <svc> -- date`) against
   the manifest's `TZ`.
5. Confirm the alert is armed against `job_last_success_timestamp_seconds`, not against a log query.

## Support files

- `templates/scheduled-job.yaml` — a complete Pattern A stack, with OTLP wired and the traps annotated.
- `references/pattern-b-trigger.md` — systemd unit + timer for one-shot jobs, with catch-up and the commands
  to prove a run happened.
