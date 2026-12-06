# Contributing

Small project, one maintainer, high bar on accuracy. The short version: build it, run the tests that can run
without a cluster, and don't let a doc claim something the code doesn't do.

## Build and test

```bash
cd pmcluster
go build ./...
go vet ./...
go test ./...            # unit + package tests; needs no cluster
golangci-lint run ./...  # CI runs a newer version than most laptops — a local pass is necessary, not sufficient
```

The **docs are tested too**:

```bash
go test ./internal/docscheck/...   # commands, flags, routes and DSL fields named in docs must exist in code
```

That check is strict on purpose: `README.md`, `agent.md`, `docs/*.md` and `pmcluster/docs/*.md` may only name
commands, flags and DSL fields that the code actually has. If you document a command you are about to write,
write it in the same commit or CI fails. Adding a doc under `docs/` also requires adding it to the index in
`docs/README.md` — the reverse is checked as well, so the index may not name a file that does not exist.

### The end-to-end suite needs a real cluster

`swarm-e2e` (`.github/workflows/swarm-e2e.yml`) deploys, fails over and restores against real nodes. It cannot
pass on a laptop, and it is not expected to: a red `swarm-e2e` from a fork means the runner has no cluster, not
that your change is wrong. If your change touches the deploy path, say in the pull request how you verified it
on a node — a transcript is worth more than a green badge.

## What CI enforces

| Workflow | Requires |
|---|---|
| `pmcluster` | `go vet`, build, unit + smoke tests, `golangci-lint` (newer than most local copies, so run it locally too) |
| `docs` | the docs-vs-code check above, including index completeness |
| `swarm-e2e` | a real swarm; self-hosted runner only |
| `release` | triggered by pushing a tag `v*`; builds darwin/linux × amd64/arm64, writes checksums, publishes the release |

## Conventions that will get a change sent back

- **A doc claim is a test.** If the docs say a command does X, X must be what it does. Verified claims only;
  "should work" is not a claim.
- **No absolutes about other platforms.** Comparisons are welcome when specific ("Swarm has no NetworkPolicy;
  k8s does"), not as marketing.
- **Explain the trade, not the feature.** The docs are read by people deciding whether to trust this thing, so a
  limitation stated plainly beats a benefit restated twice.
- **Keep the control plane thin.** Anything that makes cluster operation depend on a new background process, a
  new external service or a new state store needs an ADR first (`pmcluster/docs/adr/`).
- **Config over code for platform behaviour.** A platform service that needs a per-customer change gets a
  setting, not a code branch.
- **Commit messages carry the reason.** What changed and why it had to; the diff already says what the code
  looks like now.

## Where things live

| Path | What |
|---|---|
| `pmcluster/cmd/` | entry points (`pmcluster`, `edge`, `backup-agent`) |
| `pmcluster/internal/` | control plane, node runtime, server, CLI, console |
| `pmcluster/pkg/dsl/` | the public manifest schema |
| `docs/` | the reader-facing docs; `docs/README.md` is the index |
| `pmcluster/docs/adr/` | decision records, including rejected options |
| `skills/` | agent-facing runbooks shipped with the repo |

## Reporting a bug

Include the version (`pmcluster version`), the cluster shape (single node, or how many managers), and the
smallest reproduction. For anything security-related, follow [SECURITY.md](SECURITY.md) instead of opening an
issue.
