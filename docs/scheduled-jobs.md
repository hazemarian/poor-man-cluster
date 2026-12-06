# Scheduled jobs

How to run periodic work on a pmcluster stack, and why the platform does not
schedule it for you.

There is no `schedule:` field in the manifest DSL, and this document explains the
reason rather than apologising for the gap: a cron scheduler in the control plane
is a small feature that quietly makes the whole platform depend on one process
being awake at 03:00.

---

## The decision: the control plane does not own your clock

Docker Swarm has no scheduler. Nothing in it knows what time it is. A container
appears only when a manager is told to create one, which means every design that
fires a **fresh container per run** needs a live manager at fire time.

There are two shapes:

| | Who decides it is 03:00 | Who creates the run | Manager down at 03:00 |
|---|---|---|---|
| control plane owns the clock | the daemon | the daemon | **nothing runs** |
| the service owns its clock | the container itself | already running | **the run happens** |

We chose the second. Not because the first is hard to write — it is roughly a
timer and a `ForceUpdate` — but because of what it drags in:

1. **The schedule becomes cluster state.** Stored in the daemon DB, migrated,
   backed up, restored, and reconciled against reality on every leader change.
   The lost-leader path is already the most delicate code in the platform; a
   timetable in it is another thing that can be wrong after a failover.
2. **Four jobs come with it.** A real implementation owes you catch-up after
   downtime, retries with backoff, a record of the last N runs, and a
   concurrency policy. That is a job controller. Kubernetes spends a whole
   component on it. Bolting one into a thin control plane is how a control
   plane stops being thin.
3. **The failure mode is silent.** A manager that is restarting, has lost
   quorum, or is mid-upgrade fires nothing, and nothing anywhere records that it
   *should* have fired. You find out when a customer asks where their nightly
   report is. A container that owns its own clock has the opposite failure mode:
   it keeps working while the control plane is unavailable, which is exactly
   when you want it to.
4. **It couples job latency to API latency.** Every fire is an API call, a DB
   write and a task placement. A busy cluster delays jobs; a job storm loads the
   API that operators need during an incident.

The principle is the one the platform uses everywhere else: **the control plane
owns cluster state, the node runtime owns node work.** "Run this at 03:00" is
node work. It belongs in the task.

Kubernetes is not a counter-example. A Kubernetes `CronJob` needs its control
plane at 03:00 exactly like the design we rejected — it simply assumes a control
plane reliable enough to be in that path (multiple API servers, etcd quorum).
Swarm has no `CronJob` controller at all, so the choice here is not "cron in the
control plane or not"; it is "cron in the control plane, or in the container".

The price is real and listed at the end: no run history, no retries, no clean
container per run. Everything below is about living inside that trade.

---

## Pattern A — a service that owns its clock

One container, created once at deploy, never exits. It wakes itself.

```yaml
app: housekeeping
env: production
domain: example.com
version: "1.4.0"
registry: ghcr.io/acme

services:
  nightly:
    image: ${registry}/housekeeping:${version}
    replicas: 1                    # two replicas fire twice — see "Traps"
    command: ["/app/housekeeping", "--once"]
    env:
      TZ: Europe/Istanbul          # without this the container thinks in UTC
    secrets:
      - housekeeping_db_password
    volumes:
      - housekeeping_state:/var/lib/housekeeping
```

The scheduling lives in the image. Three ways to do that, best first:

1. **The app schedules itself** — read `--interval`/`--at` from args, loop
   inside, run the work in a child process, log the outcome. Best because the
   app knows when a run is safe to start, and because the loop survives a
   restart by recomputing the next fire from the spec rather than from uptime.
2. **`crond` in the image** — `command: ["crond", "-f", "-l", "8"]` with a
   crontab baked in. Fine for shell-based jobs; note that `crond` has no memory,
   so a restart during the 03:00 minute simply misses that run.
3. **A sleep loop in the entrypoint** — `["sh", "-c", "while :; do /app/job; sleep 86400; done"]`.
   Simplest and the most fragile: the fire time drifts by the job's duration, so
   after a month a "daily" job is running an hour late, then skips a day.

What this pattern gets you for free: the job is a service, so it joins the
stack's private overlay (reach the app as `api:8080`), reads the same Swarm
secrets (`/run/secrets/...`), and has its stdout collected by the log pipeline.
That is the stuff you would otherwise copy into every job definition.

---

## Pattern B — a one-shot task plus a trigger

When a run must start from a clean container (heavy dependencies, a job that
leaks, work whose length is unpredictable), use a task instead of a loop:

```yaml
services:
  report:
    image: ${registry}/report:${version}
    run_once: true                 # restart_policy: condition none
```

`run_once` emits `restart_policy: condition: none`, so Swarm runs the task once
per service update and leaves it stopped. Trigger a run with:

```bash
pmcluster service restart housekeeping report     # bumps ForceUpdate → new task
```

Put the timetable wherever you like. On a manager, systemd is the honest choice
because it has catch-up and failure notification:

```ini
# /etc/systemd/system/housekeeping-report.service
[Unit]
Description=nightly report
[Service]
Type=oneshot
ExecStart=/usr/local/bin/pmcluster service restart housekeeping report

# /etc/systemd/system/housekeeping-report.timer
[Unit]
Description=nightly report timer
[Timer]
OnCalendar=*-*-* 03:00:00
Persistent=true          # fire once on boot if the slot was missed
RandomizedDelaySec=120
[Install]
WantedBy=timers.target
```

This is the control plane in the loop again — but only for jobs that genuinely
need a fresh container, and with systemd's catch-up rather than ours to
maintain. Choose it deliberately, not by default.

---

## Choosing

| | Pattern A (service owns clock) | Pattern B (one-shot + trigger) |
|---|---|---|
| Manager needed at fire time | no | yes |
| Fresh container per run | no | yes |
| State leaks between runs | yes | no |
| Catch-up after downtime | you implement it | systemd `Persistent=true` |
| Retries | you implement them | restart the service again |
| Run history | your log lines | your log lines + task state |
| `pmcluster service logs` | yes | yes |
| Survives control-plane outage | yes | no |

Rule of thumb: **A unless a single long-lived container would be a liability.**
Backups, cleanups, digest emails, cache warmers, polling integrations → A.
Data migrations, heavy batch jobs, anything with a growing memory footprint → B.

---

## Traps

- **`replicas` must be 1.** Two replicas are two clocks and two fires. There is
  no coordination, and `mode: global` is worse — one fire per node.
- **`TZ` is not inherited.** Containers run UTC. A 03:00 job meant for Istanbul
  fires at 06:00 local unless `env: {TZ: Europe/Istanbul}` is set (and the image
  has tzdata).
- **No healthcheck.** A scheduler is idle between fires; a liveness probe on it
  fails by design. Leave `healthcheck` off.
- **The internal port needs no declaration.** A job reaching an app's internal
  port (say `9000`) simply uses `api:9000`. Ports are reachable between services
  on the same network whether or not the manifest mentions them. Do **not** list
  such a port under `ports:` — `PortSpec` publishes `target` when `published` is
  absent, which binds it on every node, a much wider door than Traefik-only
  routing.
- **Bind `0.0.0.0`, not `127.0.0.1`.** A process listening on loopback is
  unreachable from a sibling, which is the usual cause of "it works with `curl`
  inside the container".
- **A hung run skips the next fire.** The loop is sequential, so it never
  overlaps — but a job with no timeout stops firing silently. Give every run a
  deadline.
- **Deploys restart the clock.** Any `deploy` or `service restart` restarts the
  container. If the next fire is computed from "now + interval", you have just
  moved the job. Compute it from the wall clock instead.

---

## Monitoring

### Logs are automatic

The collector creates a filelog receiver **per container** (docker observer →
receiver_creator), so a scheduler's stdout and stderr arrive in Parseable with
the container's identity attached — no configuration, no sidecar. The only
opt-out is `skip_filelog: true`, for services that ship their own logs over OTLP.

```bash
pmcluster service logs housekeeping nightly                 # raw container output
pmcluster observability logs --service housekeeping/nightly --range 24h   # through the pipeline
```

(`pmcluster logs` is not this — it prints the daemon's own log file.)

What the platform cannot infer is whether a *run* succeeded. A container that
prints nothing is indistinguishable from a container that is idle. So print one
summary line per run, in a fixed shape, and every job becomes queryable the same
way:

```json
{"event":"job_run","job":"nightly","slot":"2026-11-24T03:00:00Z","exit":0,"dur_ms":41312}
```

Field discipline: `slot` is the time the run was *due*, not when it started —
that is what makes "did the 03:00 run happen" answerable. Detail (row counts,
bytes written) goes in additional fields or separate lines; never in metric
labels.

### Metrics

Two sources, and they answer different questions.

**Container metrics — free.** The collector's `docker_stats` receiver reports
CPU, memory and network for every container, including the job's. Useful for
"the job is a memory hog now", useless for "did last night's run work".

**Run metrics — the job emits them.** Send OTLP to the collector, by its
*prefixed* name (the collector is in the `observability` stack; on a shared
overlay only `<stack>_<service>` is unambiguous):

```yaml
  nightly:
    networks: [monitoring-net]     # needed to reach the collector by name
    env:
      OTEL_EXPORTER_OTLP_ENDPOINT: http://observability_otel-collector:4318
```

Three instruments are enough:

| Instrument | Type | Why |
|---|---|---|
| `job_runs_total{job,status}` | counter | rate of runs; status is `ok`/`failed` |
| `job_last_success_timestamp_seconds` | gauge | the one that lets you alert on absence |
| `job_duration_seconds` | histogram | regression detection over weeks |

Never label metrics with the slot or a run id: cardinality explodes and the
backend slows down for everyone. That belongs in the log line.

`networks: [monitoring-net]` on the service is a real trade, not a formality:
every other member of that network can then reach the job, and the job can reach
them. See [network-topology](network-topology.md).

### Alerting on absence

The failure you care about is a run that never happened, and no counter can
express "nothing". Alert on the age of the last success:

```
job_last_success_timestamp_seconds < now - 26h
```

One alert per job, and it catches the scheduler being down, the loop having
crashed, the job hanging, and the clock being wrong — four failures with one
rule. Without the gauge, the alternative is a log-absence query, which depends
on the log pipeline being healthy at the same moment the job is not.

---

## What this does not give you

Written down so nobody is surprised by it later:

- **No run history as data.** There is no object that says "run #412 failed with
  exit 1 at 03:00:14". There are log lines, and whatever your job writes to its
  state volume.
- **No retries.** A failed run is a failed run; retry logic is yours (or
  systemd's in Pattern B).
- **No concurrency policy.** Sequential loop means runs never overlap — but a
  slow run delays the next one rather than replacing it, and nothing warns you.
- **No clean container per run.** In Pattern A the process state resets because
  each fire is a child process, but filesystem and memory of the container do
  not. Jobs that leak must be Pattern B.
- **No per-run resource envelope.** The job's CPU/memory limits apply to the
  scheduler and the run together.
- **A missed window is missed.** Unless the job writes its own last-run marker,
  downtime means the slot is simply gone. If that is unacceptable, that is
  Pattern B with `Persistent=true`.
