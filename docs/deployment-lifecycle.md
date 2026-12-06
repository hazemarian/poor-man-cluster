# Deployment lifecycle and the control loop

Two cycles decide whether a stack runs: the **deploy** that pushes a revision, and the **control
loop** that keeps the cluster agreeing with the revisions it already has. They are deliberately
separate. A deploy is a one-shot command; the loop is what makes the cluster true again after a node
reboots, a task dies, or a manager is replaced. This document traces both, on the leader and on a
storage node, and names the state each one owns.

---

## 1. What each machine owns

| Machine | Owns | Never does |
| --- | --- | --- |
| Operator workstation | the manifest, the API token, `pmcluster deploy` | holds cluster state |
| Leader (a manager) | revisions, reconciliation, health, backoff, volume directories **on itself** | reach another node's filesystem |
| Standby manager | the same loops in read-only steadiness; takes over on failover | deploy while a leader is live |
| Storage node (worker) | its own `volume_root`, ownership of directories Swarm placed there, node stats | see other stacks' directories |

The rule that shapes everything below: **a deploy can only touch the machine it runs on.** Any other
node's directory is created by that node itself, on its own clock.

---

## 2. The deploy cycle

```mermaid
flowchart TD
    A["pmcluster deploy app.yaml"] --> B{"parse + validate"}
    B -->|invalid| B1["reject before any side effect"]
    B -->|valid| C["record revision"]
    C --> D["translate to compose<br/>volumes -> binds<br/>device = &lt;volume_root&gt;/&lt;app&gt;/&lt;vol&gt;"]
    D --> E{"placement resolved"}
    E -->|"stack_pin_&lt;stack&gt;"| F["pinned hostname"]
    E -->|"storage round-robin"| F
    E -->|"role constraint"| E1["rejected for stateful services"]
    F --> G["stamp io.pmcluster.node"]
    G --> H["create directories on THIS machine only"]
    H --> I["docker stack deploy"]
    I --> J{"tasks healthy?"}
    J -->|yes| K["revision marked applied"]
    J -->|"no"| L["backoff 2m 4m 8m 16m 30m<br/>keyed on CurrentRevision"]
    L --> I
    I --> M["storage node: first task REJECTED<br/>bind source missing"]
    M --> N["that node's sweep creates the directory"]
    N --> O["sweep forces the service"]
    O --> J
```

### The one rejected task

Docker does not create the host directory a bind names, and the leader cannot create it on another
machine. So a new volume's first task fails to start:

```
starting container failed: ... failed to populate volume: ... no such file or directory
```

That is the provisioning step, not a failure. The node's sweep creates the directory and forces the
service; the next task mounts and starts. Expect **exactly one failed task per new volume**, and read
`docker service ps <stack>_<service>` accordingly.

What would be a fault:

- the service never recovers (the sweep cannot create the path, or the node is down);
- a directory that existed and then disappeared — the sweep **refuses** to recreate it, because that
  is data loss and an empty database is worse than a stopped service.

### Health and backoff

`health_timeout` resolves in one chain: manifest → `deploy_health_timeout` → two minutes. Backoff is
keyed on the **revision**, not on `updated_at`, so a redeploy of the same content does not reset the
clock and a genuinely new revision does. Deploy serialization is a re-entrant `flock`: two operators
pushing at once queue rather than interleave.

---

## 3. The control loop

The leader reconciles; nodes report. Nothing pushes into a node.

```mermaid
sequenceDiagram
    autonumber
    participant L as Leader (control loop)
    participant S as Cluster state (mTLS)
    participant N as Storage node (agent)
    participant D as Docker on that node

    loop every interval
        L->>L: read desired revisions
        L->>L: compare with applied state
        L->>S: publish snapshot (revisions, placements, settings)
        N->>S: pull snapshot (If-None-Match)
        S-->>N: 200 document, or 304 unchanged
        N->>N: apply node policy (runners, busy box)
        N->>D: list services labelled with this host
        N->>D: inspect mounts, stat each volume device
        alt directory missing, parent missing too
            N->>D: mkdir 0755
            N->>D: force service update
        else directory missing, parent present
            N->>N: refuse, log path + service (data loss)
        else directory present
            N->>N: fix ownership to the image's user
        end
        N->>L: node report (stats, states)
        L->>L: fold into cluster view
    end
    Note over L: leader dies - a standby promotes<br/>and continues the same loop
```

### Why it is shaped this way

- **Pull, not push.** A node behind a firewall, or temporarily down, catches up on its next pull.
  Nothing in the leader has to remember what it already told whom.
- **Each node repairs only its own label.** `io.pmcluster.node` is stamped at placement, so a node
  can find the services it is responsible for without a registry — and cannot touch another's data.
- **Managers run the sweep, workers no-op.** A worker cannot list services, so it cannot discover
  what is pinned to it. Storage nodes are therefore managers, or are repaired by the pin rule before
  a task is placed.
- **Five minutes stale is acceptable.** The snapshot is a mirror, not a lease: a node acting on a
  five-minute-old document creates a directory that is still correct, and a new manager starts empty
  and fills at the next interval rather than waiting for a backfill.

### What the loop does *not* do

- It does not schedule anything on a timetable — Swarm has no clock
  ([scheduled jobs](scheduled-jobs.md)).
- It does not move a running stack between nodes. A stack moves when you move it, or when failover
  moves it.
- It does not recreate a vanished data directory.

---

## 4. Failover, in one paragraph

A standby manager holds the same loops and the same state. When the leader disappears, a standby
promotes, the state document keeps being served, and the nodes' next pull is answered by the new
leader — no re-registration, no ceremony. Deploys issued during the gap fail at the API and are
simply re-issued; the loop does not queue them, because a queued deploy from a dead session is a
worse surprise than a refused one.

---

## 5. Reading a stuck deploy

| Symptom | Where to look | Usual cause |
| --- | --- | --- |
| one `failed` task, then Running | `docker service ps` | normal: new volume, first task rejected |
| task `failed`, never recovers | node log, `pmcluster observability logs` | sweep cannot write the path; node down; wrong `volume_root` |
| deploy "refused to recreate a directory" | leader log | the directory was deleted after a successful run |
| deploy applies, tasks pending forever | `docker node ls`, placement | pin names a node that is down or lacks the volume |
| stack keeps re-deploying | backoff key | revision bumping without content change |
