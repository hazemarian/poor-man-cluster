# Security policy

pmcluster runs other people's applications and stores their secrets, so a vulnerability here is not
cosmetic. If you find one, please report it privately rather than in an issue.

## Reporting

Email **hazeem.arian@gmail.com** with:

- what you found and where (file, endpoint, command),
- the version (`pmcluster version`) and the cluster shape (single node / multi-manager),
- what an attacker gains, and the shortest reproduction you have.

A proof of concept is welcome; a described exploit path is enough to start. If you would rather encrypt,
say so in a first message with no technical detail and a key will be exchanged.

**Please do not** open a public issue, post a proof of concept, or test against a cluster you do not own.
There is no bug bounty — this is a single-maintainer project, and the honest trade is a fast fix and credit
rather than payment.

## What to expect

| Stage | Target |
|---|---|
| Acknowledgement | within 3 days |
| Initial assessment (severity, affected versions) | within 7 days |
| Fix or mitigation for a critical finding | as fast as is safe to ship — releases are cut per fix, not per quarter |
| Public disclosure | coordinated; you get credit unless you ask otherwise |

If a finding affects a deployed cluster and a fix needs a rotation (credentials, keys, tokens), that is
said explicitly rather than folded into "fixed in the next release".

## Supported versions

Pre-1.0, so the policy is deliberately blunt:

- **The latest release is supported.** Fixes ship as a new tag; there are no backports to older tags.
- Older tags are **not** patched. Upgrade with `pmcluster cluster upgrade <version>` — a binary swap that
  verifies checksums, gates every node on a `/health` answer carrying the new version, rolls a bad node
  back, and upgrades followers before the leader (see the README).
- A security fix that requires a rotation is announced in `CHANGELOG.md` under the release that ships it,
  with the rotation step named.

## Scope

In scope:

- The `pmcluster` binary: API (`/api/...`), console (`/web/...`), CLI, the manifest translator, authentication
  and authorisation (API keys, sessions, RBAC), secret handling, and the reconciliation loop.
- The rendered platform stacks this repository owns (`infra`, `edge`, `observability`, `backup`, `sso`) —
  their configuration and the credentials they handle.
- The install and upgrade scripts.

Out of scope:

- Vulnerabilities in upstream components (Traefik, Parseable, OpenObserve, oauth2-proxy, Docker itself).
  Report those upstream; if a default configuration here makes one exploitable, *that* is in scope and we
  want to hear it.
- A cluster you configured in a way the docs warn against (for example publishing an internal port, or
  placing a database on a shared ingress network).
- Findings that require an already-compromised host or root on a manager — at that point the cluster is
  gone by design, since managers hold the encryption key and the Docker socket.

## Hardening you can do today

Documented, and worth doing before you expose a cluster:

- Keep `EDGE_LOGIN_DISABLED` on only with SSO configured, and approve identities explicitly.
- Mint API keys per stack with the narrowest role and scope that works; `mcp` keys cannot reach the REST API.
- Read the shared-network consequences in [network-topology.md](docs/network-topology.md): anything exposed
  joins `traefik-net` and `monitoring-net`, where peers can reach each other without passing Traefik.
- Rotate managed credentials after any suspected exposure — the audit history in `CHANGELOG.md` records the
  cases where that was required.
