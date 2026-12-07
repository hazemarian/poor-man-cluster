<!-- moved out of the SKILL.md body on the 2026-11 docs pass; content verbatim -->

## Pre-Deploy Backups

Add `backup_before_deploy: true` to a manifest to take a snapshot backup before deployment. By default the deploy proceeds even if the backup fails (best-effort semantics).

To abort the deploy on backup failure, also set `strict_backup: true`:

```yaml
backup_before_deploy: true
strict_backup: true   # abort the deploy if the backup fails
```

The daemon flushes the SQLite WAL before triggering each backup so the snapshot captures a consistent database state.

```bash
pmcluster backup list                      # audit log of every triggered run
pmcluster backup create                    # on-demand snapshot
```

### Control-plane backups (pmcluster's own state)

The backup stack ships the in-cluster store and nothing else. The control-plane archiver (`control-plane-backup`, `pmcluster-ctlplane-` prefix) is **deleted** (ADR 0005): cluster state reaches every manager by the mTLS mirror, so there is no control-plane backup to take. **Backups are service volumes only.** `pmcluster cluster mirror verify` is the drill that replaced `cluster kit verify`.

This closes the "lost manager disk = full re-bootstrap" gap: app volumes AND the control plane are both archived daily. The `backup` stack is rendered with the daemon's data dir (`${DATA_DIR}`), so the bind mount points at the real `~/.pmcluster` on the manager.


## Cluster Management

```bash
pmcluster cluster status                   # health overview
pmcluster cluster update                   # content-aware reconcile (DB is source of truth)
pmcluster cluster down --yes               # remove all stacks (infra, edge, observability, backup, sso)
pmcluster cluster down --yes --purge       # also remove secrets, configs, networks
pmcluster node list                        # Swarm nodes
pmcluster node join-token worker           # get join token for new workers
```

`cluster up` is init-only — it refuses to run on an already-initialised cluster (run `cluster update` instead). `cluster update` is the content-aware reconcile: the DB is the source of truth for all platform configs (there are no `~/.pmcluster/config/*.yml` disk files). It compares `rendered_hash` to decide which platform stacks (observability / infra / edge / backup / +sso) need re-deploying. Drift-prune removes services that were dropped from a compose. It is idempotent.

The summary reports **stack redeploys and config replacements on two separate axes**, and must be read literally:

- `Stacks re-deployed     : [...]` — stacks whose rendered compose moved (or that drifted out of band in the live swarm).
- `Configs replaced       : [...]` — rendered configs replaced **without** a stack redeploy (e.g. the OTel collector config or the observability provisioner), printed only when non-empty.

The no-op line is printed only when **neither** axis moved:

```
  (no stacks redeployed and no configs replaced — nothing to redeploy)
```

A TLS cert/key rotation with no stack or config change is called out separately rather than folded into that sentence (`… only the TLS cert/key secret rotated`). Before v0.2.212 the summary tracked stack redeploys only, so a replaced rendered config was reported as "nothing changed" while the OTel config and the provisioner were in fact swapped. On an older binary, verify a suspected config replacement with `docker service inspect <svc>` and read the mounted config back instead of trusting the summary.

### Upgrading pmcluster / the edge service

Two binaries are involved: the `pmcluster` binary on each node (the control plane) and the version-pinned `pmcluster-edge` image the platform deploys. `cluster update` reconciles the second — it does **not** replace the binary on the nodes, and there is no `upgrade` subcommand.

#### 1. Build + publish the release first

Push a `v*` tag; the release workflow cross-compiles the binaries and pushes the new edge image to GHCR:

```bash
git tag v0.2.213 && git push origin v0.2.213
```

#### 2. Replace the binary on every node — `pmcluster cluster upgrade`

```bash
pmcluster cluster upgrade <version> --nodes <ip>,<ip>,<ip> --key ~/.ssh/<key>
```

The command downloads `pmcluster-<version>-linux-amd64.tar.gz` + `SHA256SUMS.txt`, **verifies the
checksum**, copies the binary to each node over the SSH exec channel (`ssh … "cat > /tmp/pmcluster.new"`,
so SFTP is not required), installs it to `/usr/local/bin/pmcluster`, restarts the unit, and **waits for
`/health` to answer with the new version in the body**. The previous binary is kept as
`/usr/local/bin/pmcluster.<version>.prev`.

A node that does not come up healthy is **rolled back** to the binary it was running, and the rollout
stops there — nodes it had not reached are left alone. The rollout is resumable: a node already on the
target version is skipped, so a failed run is continued by re-running the same command. Once every node
agrees, run `pmcluster cluster update` on the leader so the re-render is done by the new version
everywhere.

| Flag | Env default | Meaning |
|---|---|---|
| `--nodes` | `PMCLUSTER_NODES` | Comma-separated addresses you can SSH to. **Pass the public IPs** — see the caveat below. |
| `--key` | `PMCLUSTER_SSH_KEY`, else `~/.ssh/pmcluster_ed25519` | SSH private key. |
| `--user` | `PMCLUSTER_SSH_USER`, else `root` | SSH user; a non-root account needs `sudo -n`. |
| `--arch` | `amd64` | Artifact architecture. |
| `--dry-run` | — | Print the plan and touch nothing. |

**Ordering:** workers, then follower managers, then the **leader last**, derived from the swarm. Where
the swarm's role lookup cannot match a stated address (it compares against each node's internal
`Status.Addr`), your stated order is used as-is — so put the leader last in `--nodes`.

**Failure semantics:** every step that can fail is fatal and the run exits non-zero — a partial upgrade
never passes silently, and a node that fails its health gate is rolled back rather than left half-done.
A half-upgraded cluster is treated as worse than an un-upgraded one.

**The two deployment shapes** (the access facts are general; the inventory is not):

Node lists, key paths and account names are **per-deployment and belong in a private file, never in the repo**. The addresses below use the documentation range (RFC 5737) and are not real hosts.

- **Multi-node managers** — several nodes behind one leader; key under `~/.ssh/`, user `root`.
- **Single node, non-root account** — one manager, a regular account, `sudo -n` over SSH.

```bash
# multi-node (followers first; the leader is listed last)
pmcluster cluster upgrade <version> \
  --nodes 203.0.113.11,203.0.113.12,203.0.113.13,203.0.113.10 \
  --key ~/.ssh/id_ed25519_cluster

# single node, non-root user (needs passwordless sudo)
PMCLUSTER_NODES=203.0.113.20 PMCLUSTER_SSH_USER=deployer \
  PMCLUSTER_SSH_KEY=~/.ssh/id_ed25519_solo \
  pmcluster cluster upgrade <version> --dry-run
```

> **Always pass the reachable addresses.** The swarm reports each node's `Status.Addr`, which on these
> clusters is the swarm-**internal** address (`10.7.224.x`) — unreachable from outside. The command
> discovers that list happily and then cannot SSH to a single host. Pass the public IPs explicitly.

#### Traps that cost real time — read before debugging a failed upgrade

1. **A wrong account and a wrong key produce the same error.** A single-node deployment often accepts only its own account and refuses `root` entirely. Sending the correct key to the wrong user fails as `Permission denied (publickey)` — **indistinguishable from a missing or wrong key**, so the obvious move is to re-check the key path when the real problem is the username.
2. **`scp` needs the SFTP subsystem.** Where sshd disables it, a copy over `scp` fails with `scp: Connection closed`. On OpenSSH 9.x that message also looks like an auth refusal or a fail2ban ban — it is neither, and it sends you into `sshd_config` and firewall rules that were never the problem. The script's **primary copy path is `ssh "$host" "cat > /tmp/pmcluster.new" < "$BIN"`** (the exec channel only, so it works wherever `ssh` works); `scp -O` (legacy SCP protocol, also skips SFTP) is a **fallback only**. `scp` is never the primary path.
3. **A shell indirection is not the problem any more.** The old shell script lost a `SUDO="sudo -n"; $SUDO install …` to zsh's no-word-splitting rule, so the non-root install silently never ran. The command runs the privileged step itself and cannot depend on any remote shell's splitting behaviour — if a non-root node still fails, suspect `sudo -n` (it must not prompt) rather than quoting.

#### 3. Reconcile the platform

```bash
pmcluster cluster update
```

On a **single node**, `install.sh` is the alternative to steps 1–2: it installs the new binary and, because `~/.pmcluster/config.yaml` exists, automatically runs `pmcluster cluster update`:

```bash
curl -fsSL https://raw.githubusercontent.com/hazemarian/poor-man-cluster/main/install.sh | VERSION=v0.2.213 bash
# or simply: | bash   (resolves latest release)
```

`cluster update` **re-syncs the platform config templates** from the new binary's embedded copies into the store (the DB is the source of truth; operator edits are preserved), then re-renders. Because the `edge-stack.yml` content changed, the **edge stack is re-deployed** automatically and pulls the new version-pinned image. OTel/Traefik/cert are re-applied content-aware as usual. A second `cluster update` with no changes reports `(no stacks redeployed and no configs replaced — nothing to redeploy)`.

Manual `docker service update --image ... edge_pmcluster-edge` is NOT the supported path — always use the tag → binary upgrade (`pmcluster cluster upgrade` on a multi-node swarm, `install.sh` on a single node) → `cluster update` flow. On a fresh box, install.sh runs `cluster up` instead (when `PMCLUSTER_DOMAIN` is set). Set `CLUSTER_APPLY=none` to skip the auto apply.


## Upgrading a multi-node deployment (`pmcluster cluster upgrade`)

```bash
pmcluster cluster upgrade <version> \
  --nodes <ip>,<ip>,<ip> \
  --key $HOME/.ssh/<key>
```

The command downloads the release, verifies its checksum, copies the binary over `ssh … "cat > /tmp/x"`
(SFTP is not required), installs it, restarts the unit, gates on `/health` carrying the new version,
and rolls a bad node back. Then run `pmcluster cluster update` on the leader.

### Two traps, both silent

**1. A public IP list defeats the role ordering.** The command sorts your list by the swarm's roles, but
it matches entries against `docker node inspect … {{.Status.Addr}}` — the *internal* address
(`10.7.224.x` here). Public IPs match nothing, so every node is treated as a plain worker and your
stated order is used as-is. "Leader last" is then **your** job: put the leader at the end of
`--nodes`. (Same caveat as discovery: internal addresses are right for ordering and wrong as
SSH targets.)

**2. A timeout on port 22 is usually a stale address, not a down host.** Before concluding a node is
unreachable, ask the node itself, through one that is reachable:

```bash
# from a reachable node, jump to the suspect node's INTERNAL address
ssh -i $KEY -o "ProxyCommand=ssh -i $KEY -W %h:%p root@<reachable-node>" root@10.7.224.x '
  hostname; ip -4 -o addr show scope global | awk "{print \$2, \$4}"; ss -ltnp | grep ":22"'
```

Full `ping` loss plus a port-22 timeout, while the swarm reports the node `Ready`, means the swarm is
fine and the address you typed is not the node's current public IP (rebuilt hosts get new IPs from the
provider). Re-run with the address the node reports; do not touch its firewall.

### Recovering a node reachable only on the internal network

Mirror the command's own steps over a jump host when a node is only reachable on the internal network — never `docker service update` your way around it:

```bash
gh release download <version> -R hazemarian/poor-man-cluster -p '*linux-amd64.tar.gz' -p 'SHA256SUMS.txt'
shasum -a 256 -c want.txt && tar -xzf pmcluster-<version>-linux-amd64.tar.gz
ssh -o "ProxyCommand=ssh -i $KEY -W %h:%p root@<reachable-node>" root@10.7.224.x \
  'cat > /tmp/pmcluster.new' < pmcluster-<version>-linux-amd64
ssh -o "ProxyCommand=…" root@10.7.224.x '
  cp -a /usr/local/bin/pmcluster /usr/local/bin/pmcluster.<old>.prev
  install -m 0755 /tmp/pmcluster.new /usr/local/bin/pmcluster && rm -f /tmp/pmcluster.new
  systemctl restart pmcluster && sleep 6
  pmcluster version | head -1; systemctl is-active pmcluster'
```

Then run `pmcluster cluster update` on the leader once every node reports the new version — a mixed
cluster is worse than an un-upgraded one.
