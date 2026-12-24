# The operator console

The console is a web UI (gin + HTMX) served by **`pmcluster-edge`** on the
`pmcluster.<domain>` origin. It is up as soon as DNS resolves after
`cluster up` — no separate install.

```text
https://pmcluster.<your-domain>          # the console (/web/* routes)
```

## CI board (`/web/ci`)

One row per repository: its newest workflow run, newest activity first, with the
counts at the top (`N queued · M running · K failed`) and the age of the data.

It exists because a queue you cannot see is indistinguishable from a broken
pipeline. With two ephemeral runners serving ten repositories, every failure meant a
trip to github.com to learn which step broke, and a cancelled run looked identical
whether a newer commit had replaced it, an operator had stopped it, or a script had
dispatched a competing run.

```text
read      GET /api/ci/runs → GitHub Actions through the App's existing actions:read
cached    runs 60 s · repo list 10 min · failing step 5 min (capped at 5 failures)
polls     nothing. No webhook subscription, no background loop: the call happens
          when the page is opened, and the cache is what keeps that cheap
```

Three rules the panel follows, each with a test behind it:

- **A repo the App cannot read is a row, not a gap.** `not readable` with the
  reason. Hiding it would make absent information look like a green build.
- **A cancelled run says why only as inference.** `superseded` means a newer run of
  the same workflow exists — which is the commonest cause and not the only one.
  GitHub does not report who cancelled a run; the asterisk and the footnote say so.
- **A failing run names the step.** The board makes the second call (cached longer,
  capped) because "red" without a step is the thing that sent you to github.com.

Nothing on the board acts on a run: cancelling, re-running and dispatching belong to
git and GitHub, and a console button would then have to explain which of three
triggers caused what.

Authentication: the Traefik `admin-auth` (htpasswd) or `sso-auth`
(forwardAuth) gate owns access — when gated, the console's own login page is
disabled (`EDGE_LOGIN_DISABLED=true`) and it runs as a synthetic admin
session. In standalone mode (no gate) the console authenticates its own users
(admin > operator > viewer RBAC) and the first admin account is created on
first run. See [the whitepaper](whitepaper.md) for the auth
model.

## The pages

- **Stacks** — deployed stacks and revision history, deploy new manifests,
  roll back, move a stateful stack to another node, acknowledge a storage
  failover; platform stacks (infra/edge/observability/backup/sso) are hidden
  — they are not user workloads.
- **Services** — live replica health, task/crash history, log tailing,
  restart, exec, and a browser terminal per service; customer app services
  only.
- **Platform** — a read-only page listing the platform-managed services
  (stacks, replica health, node placement), separate from customer apps.
- **Overview** — cluster info plus the swarm nodes table with a per-node
  **storage pill** and promote/demote buttons (the storage-node lifecycle).
- **Webhooks** — create/list/remove CI webhook sources (secrets shown once) +
  delivery history.
- **API keys** — issue and revoke bearer tokens for other users/CI systems. The
  create form takes three things beyond a name:
  - **Stack scope** — empty for a key that may touch every stack, or one stack so
    the daemon answers 403 on every other stack's routes.
  - **Tier** — `operator` (default: deploy and operate, no secrets),
    `viewer` (reads), or `master` (`admin`). A master key has the same reach as
    the token the platform mints for itself at bootstrap: it reads settings,
    secrets and rendered configs. The daemon refuses to mint one unless the
    caller is an admin, so an operator token cannot escalate itself here.
  - **Surface** — `api` (the full REST control plane) or `mcp`. An MCP key is a
    tool key for an AI client: `/api/mcp` is its whole surface, and every REST
    route answers 403, so it can drive tools without holding a credential that
    also reads secrets. The tools follow the API one-for-one, with two deliberate
    exceptions: the endpoint's own paths (health, the webhook ingress, badge SVGs,
    the exec websocket) are not tools, and four destructive writes are excluded
    outright — deleting a secret or a rendered config, and de-registering or
    un-adopting a storage node. Those stay operator actions in the console and
    the CLI, so a model can be told to look at a credential but never to delete
    it.

  The table shows scope, tier and surface for every key, because they are
  otherwise indistinguishable after the one-time token panel closes.
- **TLS** — rotate the cluster's own (main) certificate and manage per-host
  certificates for customer domains, with expiry warnings
  ([`tls.md`](tls.md)).
- **Backups** — trigger snapshots, browse archive contents, restore, and view
  the audit log (archives other nodes uploaded to the store included).
- **Roles** — named sets of permissions from a fixed catalogue: read, deploy,
  operate, secrets, backups, shells, platform configuration, settings, keys,
  users, roles. Accounts are assigned a role; a role can be created for a reach
  that is neither read-only nor full admin. The admin role is fixed (it always
  grants everything) and built-ins cannot be deleted, so a console can never be
  left with no way in. Permissions are enforced by one resolver that both the
  routes and the templates call, so the interface only offers what the server
  would accept.
- **Users** — manage console accounts, assign roles, approve or reject waiting
  identities, and revoke accounts; requires the `users.manage` permission, and is
  served even behind SSO (it is where identities are approved).

  Behind SSO the Add-user form is an **invitation**: name the address (or the GitHub
  login, for accounts that hide their email) and the role, and the account is active
  immediately — that person's first sign-in goes straight into the console with no
  approval step. An identity nobody named still lands in the approval queue, so the
  invite path narrows nothing. Each row shows status, source, role, last sign-in and
  creation time; "invited, has not signed in yet" marks an invitation that has not
  been used, which is the difference between a wrong address and somebody who simply
  has not logged in yet.

  With SSO, GitHub (through oauth2-proxy, restricted to the configured org) says
  *who* may reach the console; this table says *what they may do*. An identity the
  table does not know is created in the **pending** state on first login and sees a
  waiting page naming the account — nothing else. An admin approves it here with a
  role, or an operator approves it from the node with
  `pmcluster ui approve <email> --role <role>` when the console itself is the thing
  that is locked. Rejecting deletes the row, so the person's next login starts the
  request over.

  `EDGE_LOGIN_DISABLED` (the `edge_login_disabled` setting) no longer makes the
  console open. It only hides the password form on an SSO console. See ADR 0013.
- **Inventory** — every stored config and secret in two searchable tabs:
  **Stacks** (service-scope rows, by stack) and **Platform** (cluster-scope
  rows). Both tabs can move a row to another scope (retag), edit or delete it,
  and create a new one in the tab's own scope.
- **Runners** (`/web/runners`, linked from Settings) — the self-hosted GitHub
  Actions runners ([`runners.md`](runners.md)): a node picker (one row per node
  with role, current runner state and free memory; managers greyed out with the
  reason) and the runner table (scope, name, node, state, mode, age, last job)
  with a Kill per row and Restart per row plus "Restart stopped" at panel level.
  A busy runner's Kill asks first, in words, because it fails the running job.
  The kill's hold is persisted and travels to the owning node in its next
  runner assignment, so a kill on another node takes effect there instead of
  being recorded where it cannot act.
  Readable by any signed-in user; the picker's save, kill and restart are
  operator actions.
- **Settings** (`/web/settings`; the same page answers at `/web/settings/cluster`)
  — six groups, each with a heading, a one-line purpose and the prerequisites it
  needs before its fields ([`settings.md`](settings.md#the-console-settings-page)):
  **Connection** (this console's API URL and token state), **GitHub App**
  (registration, granted permissions, and one form that sets or rotates the
  **app id**, the **installation id** and the **private key** — pasted into a
  textarea or uploaded as a `.pem` — with the stored key's fingerprint, the probe
  targets and the last probe with its age), **Identity and sign-in**,
  **CI runners** (the enable switch first, then
  the org, runner group, memory and socket fields, a one-click **Pick worker
  nodes** link to `/web/runners`, and the App permission registration needs
  stated by its GitHub path), **Backups** (schedule and retention; the store and
  offsite bucket are daemon-environment settings) and **Advanced** (volume root,
  log level, admin e-mail and the rendered platform configs, collapsed).
  Identity/CI runners/Backups/Advanced are one form with one sticky save bar that
  reports dirty/clean and what a save covers; nothing autosaves. A save only
  stores — **Apply to swarm** is what re-renders the platform stacks. A refused
  save renders the daemon's message as the banner body and marks the group (and
  the field) that message names. Cluster-scope configs and secrets stay on
  Inventory → Platform; the rendered platform configs open from there
  (operator/admin only — they embed root credentials).
- **Preferences** — theme plus the brand palette picker (six accent palettes,
  persisted before first paint).
- **External** — nav links to `https://observ.<domain>` (Parseable) and
  `https://traefik.<domain>/dashboard/` (Traefik dashboard).

## Status badges

Every stack has a public, no-auth status badge endpoint at
`https://pmcluster.<domain>/api/public/badge/<stack>` (flat SVG: healthy /
in progress / degraded / error / unknown / **failover**) that reads the
control loop's `stack_status` DB snapshot; an unacknowledged storage failover
dominates the badge until `stack ack` or a move-back. Paste it into any
GitHub README — e.g.
`![stack services](https://pmcluster.<domain>/api/public/badge/<stack>/services)`
renders one badge with a segment per service. The console's stack page shows
the copyable markdown (single + combined), and `pmcluster stack badge
<stack>` prints it.

## Loading states

A page is a shell plus fragments, and every fragment reads the daemon. Two
consequences are visible in the console: the reads a page needs are issued at the
same time, and the page shows that it is waiting.

### One wave per page

Every independent read goes out in one wave rather than one after another, so a
page costs its slowest read instead of the sum of its panels. Two dependencies
are real and stay explicit: the evidence read waits for the inventory it resolves
service names against (and still fails closed on that error), and a node card is
projected after the inventory resolves. The distinct-service-name read runs only
on the observability logs tab, the one place its answer is rendered.

Measured against the live API through a local console, cold, before and after
that change:

| page / fragment | before | after |
| --- | --- | --- |
| `/web/overview` | 1.09–1.29 s | 0.42–0.60 s |
| `/web/observability` (cold) | 4.72 s | 1.83–2.43 s |
| — `observability/evidence` | 1.50 s | 0.45–0.59 s |
| — `observability/traces` | 1.29 s | 0.64–0.74 s |
| `/web/stacks` | 0.50–0.65 s | 0.13–0.16 s |
| `observability/summary` | 1.45–1.60 s | 1.45–1.60 s (unchanged) |

The observability page's 4.72 s was three reads run in series — 1.88 s + 1.50 s +
1.29 s = 4.67 s of backend work inside a page that rendered in 4.72 s, which is
why it read as "the page is slow" rather than "one panel is slow".

`summary` is the exception, and it is now the page's floor: it did not improve,
and the observability page cannot render faster than it until that query itself
gets cheaper. Ranges rather than single figures because a live cluster's link
moves; compare builds inside one window, never one page load against another
hours later. (`pmcluster/docs/observability.md` carries the complementary
measurement — the same pages against a stub that charges every call a fixed
250 ms, which isolates how many waves each page used to pay for.)

### The cues

Every cue is CSS-only, driven by the htmx `htmx-request` class and the
theme/palette tokens — no JavaScript, no per-request state to keep in sync:

- **Page progress bar.** A 2px `--accent` bar under the topbar animates for as
  long as any htmx request is running (`body:has(.htmx-request) .inflight`).
- **Panel reload.** A panel that replaces itself keeps its current content and
  dims it under a spinner overlay (`.load-overlay`, activated by `hx-indicator`).
  Reading the old numbers while the new ones load beats a blank panel — and the
  operator can tell "reloading" from "broken". Three panels carry one today: the
  observability summary's refresh, the evidence form and the traces form.
- **Skeleton on first paint.** The shell carries no data, so the first fragment
  lands after a round trip. Until then `#view` renders a page skeleton (title,
  stat strip, panel bodies) instead of an empty column.
- **Busy buttons.** A submitting control is disabled for the duration of the
  request (`hx-disabled-elt`; 54 `hx-post` triggers and 71 declarations of it, so
  some forms mark both the form and its buttons) and takes a busy look
  (`cursor: progress`, dimmed fill, spinning leading icon) rather than a dead
  one.

**None of it occupies layout space.** The bar is `position: fixed`, the overlay
is `position: absolute` inside its panel, the spinner has a fixed 16px box, and
the skeleton reserves `min-height: 62vh` so the page body does not jump when the
fragment lands. An indicator appearing must never move the control out from under
the operator's cursor. The bar and the overlay also wait 180–250 ms before
showing: a swap that lands in 50 ms should not flash a placeholder.

The rules live in the `loading states` section of
`internal/ui/views/static/components.css`; colour comes from `--accent`,
`--bg-card` and `--text-secondary`, so all twelve theme × palette combinations
are covered without a rule per palette.

```text
htmx-request  →  .inflight            (page-wide bar)
              →  .load-overlay        (the panel named by hx-indicator)
              →  [disabled] on submit (hx-disabled-elt)
```

### What was measured, and what was not

The table above is wall-clock rendering of each page, before and after — the
thing the change was for. It says nothing about the indicators.

The indicators were verified only in part, and this document says so rather than
implying a browser pass that did not happen. The hooks exist in the templates and
the stylesheet — three `hx-indicator` targets each with a matching
`.load-overlay`, `hx-disabled-elt` on every template that posts, the skeleton in
the shell — and the CSS relies on `:has()`, so it needs a browser that supports
it (current Safari, Chrome, Firefox; not an old embedded webview). What was not
done is a browser-by-browser walk asserting that the bar appears for each kind of
request, that the skeleton's reserved height matches the content that replaces
it, or that an overlay clears correctly when a swap comes back as an error.
Treat them as shipped and partly verified, not as measured.

## Static assets and caching

The console's stylesheets, scripts, favicon and fonts are embedded in the
binary and served under `/web/static/`. Every URL is content-addressed: the
templates never write a bare path, they call `{{static "components.css"}}`,
which expands to `/web/static/components.css?v=<hash of the served bytes>`.

That version is the whole cache story. A matching `?v=` is answered with
`Cache-Control: public, max-age=31536000, immutable` — a year, no
revalidation, safe because a changed file is a different URL. A bare URL, or
one carrying a version this build no longer has, is answered with
`Cache-Control: no-cache` and the current bytes: a stale hash is a cache
buster, never a 404 and never an hour of the previous deploy's CSS. Every
response also carries the content's `ETag`, so an ordinary revalidation is a
304.

The hash is taken over the bytes actually served, not the file on disk.
`fonts.css` embeds `@font-face` URLs for the woff2 files; those URLs are
rewritten with the font's own version when the assets are loaded, and the
stylesheet's version is computed over the rewritten body. A font change
therefore busts the font URL, the stylesheet URL and every page that links it.

`internal/ui/views/assets.go` owns the table (built once at startup, so the
daemon and the edge render identical URLs from the same embedded FS);
`StaticHandler` in the same file owns the policy. The `static` helper is
registered in `render.go` and is the only supported way to reference an asset —
a test fails if any template hardcodes `/web/static/`.

HTML is the opposite: a page can carry one operator's data, so `Page()` sends
`Cache-Control: no-store`, and a fragment route (the same URL answers both a
full page and an htmx fragment) sends `no-cache` with
`Vary: HX-Request, HX-History-Restore-Request`. API responses are not cached by
the console; they are the live cluster state.

## Installable PWA

The console is installable from Chrome, Edge and Safari. The manifest is served
at `/web/manifest.webmanifest` and the worker at `/web/sw.js`. The console itself
asks for no login on them, but on a cluster they sit behind the same SSO or
basic-auth gate as every other `/web/` path. That is why the manifest link carries
`crossorigin="use-credentials"`: browsers fetch a manifest without cookies by
default, and the gate would answer with its sign-in redirect. Both files carry an
`ETag` and revalidate, and the worker is allowed to control `/web/` only. The reverse proxy and the daemon API
are outside its scope.

What the worker caches is deliberately narrow:

- **Static assets only**, cache-first. They are already content-addressed and
  immutable, so offline CSS/JS/fonts cost nothing in correctness.
- **No HTML and no API responses.** A page or a JSON body can hold one
  operator's data; keeping it on disk outlives the logout and leaks between
  accounts on a shared machine. Navigations are network-only and fall back to a
  small offline document (English or Arabic, chosen from the browser's
  language).

The icons (`/web/static/icons/`) include 192 and 512 px "any" icons, a 512 px
maskable icon and a 180 px Apple touch icon; `login.html` and `app.html` also
carry the iOS standalone meta tags and light/dark `theme-color` values.
`pwa.js` registers the worker only in a secure context (HTTPS, or localhost for
a developer), and failure to register never breaks the page.

Installation needs HTTPS: the deployed console sits behind Traefik and meets
that; a plain-HTTP LAN address will render the console but not install it.
There is no custom install button — the browser's own install affordance (the
icon in the address bar, or Share → Add to Home Screen on iOS) is the entry
point.


## What the console does NOT cover

Service-level operations beyond the whitelisted set are CLI territory —
`pmcluster service list|ps|tasks|logs|restart|exec` (locally or off-node
via `--api-url`). There is no Portainer; the console + `pmcluster service`
cover its role. Raw `docker` passthrough is deliberately absent.
