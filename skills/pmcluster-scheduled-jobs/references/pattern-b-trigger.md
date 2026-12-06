# Pattern B — a one-shot task triggered on a schedule

Use when a run must start from a **clean container**: heavy dependencies, a job that leaks, or work whose
length is unpredictable. The trade is that the trigger needs a manager at fire time — so the schedule lives on
a node with systemd, which also gives you catch-up and failure notification.

## The manifest

```yaml
services:
  report:
    image: ghcr.io/acme/report:1.0.0
    run_once: true          # → restart_policy: condition: none; one task per service update
```

A finished one-shot sits at `0/1` with task state `Complete`. That is healthy.

## The trigger

```bash
pmcluster service restart housekeeping report      # ForceUpdate → a new task
```

From the API instead: `POST /api/services/housekeeping/report/restart` (same effect).

## systemd unit + timer (on a manager)

```ini
# /etc/systemd/system/housekeeping-report.service
[Unit]
Description=nightly report job (pmcluster one-shot)
After=docker.service

[Service]
Type=oneshot
ExecStart=/usr/local/bin/pmcluster service restart housekeeping report
SuccessExitStatus=0
```

```ini
# /etc/systemd/system/housekeeping-report.timer
[Unit]
Description=fire the nightly report

[Timer]
OnCalendar=*-*-* 03:00:00
# Catch-up: fire once on boot if the slot was missed while the node was down.
Persistent=true
# Spread load; several jobs at 03:00 otherwise start together.
RandomizedDelaySec=120
AccuracySec=30s

[Install]
WantedBy=timers.target
```

```bash
systemctl daemon-reload
systemctl enable --now housekeeping-report.timer
systemctl list-timers housekeeping-report.timer     # next fire time, and last fire
```

`Persistent=true` is the whole reason to prefer systemd over a hand-rolled loop here: it is the catch-up
policy, and it is already tested.

## Prove a run happened

A `restart` returning 202/200 proves the request was accepted, not that the job worked.

```bash
pmcluster service tasks housekeeping report | head -3      # DesiredState/CurrentState/ExitCode
pmcluster service logs housekeeping report                 # what it printed
pmcluster observability logs --service housekeeping/report --range 24h   # what the pipeline saw
systemctl list-timers housekeeping-report.timer            # the timer's view
journalctl -u housekeeping-report.service -n 20 --no-pager
```

## Alerts

- The **trigger** failing (systemd) → `OnFailure=` on the service unit, or an alert on the timer's last fire age.
- The **job** failing → it exits non-zero and its summary line says so; alert on
  `job_last_success_timestamp_seconds`, not on log absence.
- **Both at once is the dangerous case:** a timer firing into a task that fails every time looks like "the job
  runs" from outside. Check exit codes, not run counts.
