# Go Load Balancer — xDS-style control plane + L4/L7 data plane

A small, hybrid-cloud-aware load balancer split into a control plane and
data plane, the same architectural pattern real service meshes (Envoy's
xDS, Istio) use:

- **Control plane** (`cmd/controlplane`) watches a backend pool source and
  streams backend list updates to connected data planes over gRPC. It never
  touches traffic itself.
- **Data plane** (`cmd/dataplane`) is a "dumb" proxy that runs in one of two
  modes, selected by `-protocol`:
  - **`http`** (default): an L7 reverse proxy. Every instance has a default
    backend group (`-group`), but a global route table can send different
    requests (by host, path prefix, method, and/or request header and
    query-parameter matches) to other groups —
    including weighted **canary splits** — and per matched route can
    **rewrite** the request (strip/add a path prefix, set/remove headers)
    and the backend's response headers, answer directly with an HTTP
    **redirect**, restrict clients by **IP allow/deny (CIDR)**, and
    require **edge authentication** (API key or JWT) before proxying.
    It also does cookie-based sticky sessions and per-client rate limiting
    per group, handles **WebSocket upgrades and SSE/streaming** natively,
    proxies **gRPC/HTTP2 (h2c)** backends, and can emit **OpenTelemetry**
    traces.
  - **`tcp`**: an L4 raw proxy that forwards bytes bidirectionally to a
    single backend group, for non-HTTP protocols (databases, custom TCP
    services, TLS passthrough). No routing or sticky sessions — a TCP
    proxy has no visibility into what's inside the connection.

  Either way, the data plane has no knowledge of where backends come
  from — it just proxies to whatever backend list the control plane most
  recently pushed for the resolved group, using whichever load-balancing
  algorithm (weighted round robin, least connections, or random) the
  control plane has selected for that group. Health checking (TCP
  connect or HTTP probes), passive outlier detection, TLS termination
  (with SNI + hot-reload), health reporting to the admin UI, and the
  control plane's push model work identically in both modes, since they're
  protocol-agnostic to begin with.

This split means the control plane's backend-discovery logic is completely
decoupled from the proxying logic. Real providers are included today —
**Azure VMSS**, **Kubernetes** (EndpointSlices), and a **file** (YAML)
provider — alongside a fake provider for local testing; swapping in another
source (vCenter, a different cloud, a service registry) means implementing
one small interface (`pool.Provider`), and nothing else changes. The
control plane's own admin state persists to local JSON by default, or to a
shared **Postgres** database so multiple control-plane replicas can run HA.

## Why this design

- **Push, not poll.** Data planes subscribe once via a gRPC stream and
  receive updates as they happen. No data plane ever polls the control
  plane, and the control plane doesn't need to know how many data planes
  exist to fan updates out to them.
- **Data plane failure is independent of control plane failure.** If the
  control plane goes down, existing data planes keep proxying with the last
  backend list they received — they just stop getting updates until the
  control plane comes back, at which point they reconnect automatically
  with exponential backoff.
- **Versioned updates.** Every backend set has a monotonically increasing
  version. Data planes ignore any update that isn't newer than what they
  already have, so a reconnect that briefly replays state can't move a data
  plane backwards.

## Running locally

Requires Go 1.26+.

### 1. Start some fake backends

```bash
go run ./scripts/fake_backend.go -port 8081
go run ./scripts/fake_backend.go -port 8082
go run ./scripts/fake_backend.go -port 8083
# For L4/TCP testing instead, use ./scripts/echo_backend (a plain TCP echo
# server) rather than fake_backend.go (which speaks HTTP):
#   go run ./scripts/echo_backend -port 8081
```

Each just responds with "hello from backend on port <port>" — enough to
visibly confirm requests are being distributed across them.

### 2. Start the control plane

```bash
go run ./cmd/controlplane -simulate-scaling=false
```

By default it manages two fake groups: `web-tier` (3 backends) and
`api-tier` (2 backends), matching the ports the fake backends above are
listening on. Pass `-simulate-scaling=true` (the default when the flag is
omitted) to have it randomly add/remove backends on a timer, simulating
real scale-out/scale-in events.

### 3. Start a data plane instance

```bash
go run ./cmd/dataplane -listen-addr :8080 -group web-tier
```

### 4. Send traffic

```bash
curl http://localhost:8080/
curl http://localhost:8080/debug/backends   # current backend count + version
curl http://localhost:8080/healthz
```

Repeated requests will round-robin across the backends the control plane
currently reports for `web-tier`.

## Project layout

```
cmd/controlplane/   entrypoint for the control plane binary
cmd/dataplane/       entrypoint for the data plane (proxy) binary
internal/pool/       backend pool Provider interface + fake, azure-vmss,
                     kubernetes, and file (YAML) implementations
internal/controlplane/  gRPC server: reconciliation loop + subscriber
                     fan-out, admin web UI + state stores (JSON/Postgres)
internal/dataplane/  gRPC client, weighted backend list, HTTP reverse proxy,
                     L7 router/rewrite, edge auth, health checking
internal/grpcauth/   bearer-token auth for the control-plane gRPC API
internal/tracing/    OpenTelemetry (OTLP) tracing setup + middleware
internal/config/     startup configuration validation (fail-fast)
internal/{logging,tlsutil,envflag}/  shared logging, TLS, env-flag helpers
proto/               gRPC service definition + generated Go stubs
scripts/             manual-testing helpers, not part of the main build:
                     fake_backend.go (plain HTTP), echo_backend/ (plain TCP,
                     for exercising -protocol=tcp)
```

## Admin web management UI

The control plane serves a small password-protected web dashboard (default
`:9091`) showing live backend group state — which groups exist, their
current version, backends, per-backend health status, and how many data
plane instances are subscribed. The dashboard auto-refreshes every 5
seconds. All admin state (password hash, session secret, audit log) lives
in local JSON files inside the container (default
`/var/lib/go-loadbalancer/`) — no external database.

**Per-backend health status.** The control plane has no direct visibility
into whether a backend is actually healthy — that's only known locally by
whichever data plane instance is proxying to it. Each data plane
periodically reports its own health checker's view back to the control
plane over gRPC (`LB_HEALTH_REPORT_INTERVAL`, default 10s), which the
dashboard then displays per backend as **Healthy**, **Unhealthy**, or
**Unknown** (no data plane has reported on that address recently — e.g. no
data plane is currently subscribed to that group). Each data plane probes
its backends with either a plain **TCP connect** check (the default) or an
**HTTP** check that GETs a path and requires a matching status class —
see [Health checking](#health-checking) below. If multiple data planes
report on the same backend and disagree, it's shown as unhealthy — a
single instance seeing a backend as down is a real signal worth surfacing,
even if others can still reach it. Reports older than 30 seconds are
treated as stale and revert to Unknown, so a dead/disconnected data plane
doesn't leave misleadingly "healthy" state on the dashboard forever.

**Fleet.** Available at **Fleet** in the nav bar — every data plane
instance that has opened a `StreamBackends` gRPC connection to this
control plane, whether currently streaming or disconnected. Shows the
instance ID, which group it serves, connection state, how long it's been
connected (or how long since it disconnected), and its most recent
`ReportHealth` call (time and backend count). An instance's entry is kept
even after it disconnects, so "this one dropped 20 minutes ago and hasn't
come back" stays visible rather than silently vanishing — it's only
cleared by a control plane restart.

**Audit log.** Available at **Audit Log** in the nav bar — records login
successes/failures, rate-limit lockouts, password changes, password resets
(via `-admin-force-reset-password`), logouts, pool overrides, algorithm
changes, and sticky-session / request-rate-limit configuration changes,
each with a timestamp and client IP. Kept as a bounded (last 500
events) local JSON file — this is meant for "did someone lock themselves
out this morning" debugging, not a permanent compliance record.

**Pool control (weight overrides and draining).** Each backend row on the
dashboard has a weight field and a Drain/Undrain button. Draining a backend
excludes it from what's sent to data planes immediately (no waiting for
the next reconcile tick), without needing the underlying pool provider to
report it as gone — useful for taking one instance out of rotation for
maintenance. A drained backend stays visible on the dashboard (marked
"drained") so it can be un-drained later. Setting a weight override
replaces whatever weight the pool provider reports for that backend until
it's cleared. Both are stored in a local JSON file
(`-admin-overrides-path`, default
`/var/lib/go-loadbalancer/overrides.json`) keyed by group and address, so
they survive a control plane restart as long as that path is on a
persistent volume.

**Load-balancing algorithm selection.** Each group on the dashboard has an
algorithm dropdown — **round_robin** (weighted, the default),
**least_connections** (weighted by outstanding in-flight requests per
backend), or **random** (weighted). Changing it takes effect immediately
across every data plane subscribed to that group. The selection is stored
in a local JSON file (`-admin-algorithms-path`, default
`/var/lib/go-loadbalancer/algorithms.json`), per group, and defaults to
round_robin for any group with no explicit selection.

**First run:** a random password is generated and printed exactly once to
the process log, in a clearly marked block:

```bash
docker compose up
docker compose logs controlplane | grep -A6 "initial password"
```

or, running directly:

```bash
go run ./cmd/controlplane
```

```
=========================================================
 Go Load Balancer — admin web UI initial password

   Password: C9mtwMTp0xHrhplLstAIdSpapNZQGLMX

 This password is shown ONLY ONCE and is not stored in
 plaintext anywhere. Save it now. You can change it from
 the web UI after signing in, or recover a lost password
 by restarting with -admin-force-reset-password.
=========================================================
```

Sign in at `http://localhost:9091` with that password, then change it from
**Change Password** in the nav bar — this rotates the session secret,
signing out any other active sessions.

**Lost your password?** Restart the control plane once with
`-admin-force-reset-password` (or `LB_ADMIN_FORCE_RESET_PASSWORD=true`) to
generate and print a fresh one, then unset the flag again.

**Persistence:** if you don't mount a volume over the store path (the
Docker Compose setup in this repo does, via `controlplane-admin-data`), a
new random password is generated every time the container restarts — the
store file only exists inside that container's writable layer otherwise.

**Security notes:**
- Sessions are signed cookies (HMAC, `HttpOnly`, `SameSite=Strict`) with no
  server-side session store — changing the password or restarting with a
  fresh store invalidates all of them at once.
- Login attempts are rate-limited per IP (5 failures locks out for 15
  minutes) to slow down password brute-forcing.
- The admin UI serves plain HTTP by default, same as the gRPC/data-plane
  listeners — set `-admin-tls-cert`/`-admin-tls-key` for anything beyond
  local development. If it's placed behind a reverse proxy that terminates
  TLS and sets `X-Forwarded-For`, pass `-admin-trust-forwarded-for` so rate
  limiting keys on the real client IP rather than the proxy's.
- Disable it entirely with `-admin-disable` if you don't want the web UI
  running at all.

## Control-plane API authentication

The gRPC control API (`-grpc-addr`, default `:9090`) is what data planes
connect to for backend lists, the L7 route table, health reporting, and
metrics reporting. Transport can be secured with TLS/mTLS (see
`-control-plane-tls-*` on the data plane and `-tls-*` on the control
plane), but transport security alone only proves *who* the peer is at the
TLS layer — it does not gate the API. **Control-plane API authentication**
adds an application-layer bearer token so that only clients presenting the
right token get backend/route/config streams, independent of whether TLS
is in use.

Set the same token on both sides:

- **Control plane:** `-control-plane-auth-token`
  (`LB_CONTROL_PLANE_AUTH_TOKEN`). When set, every RPC must present a
  matching `Authorization: Bearer <token>` metadata value or it is rejected
  with gRPC `Unauthenticated`. The token is compared in constant time
  (`crypto/subtle`).
- **Data plane:** `-control-plane-auth-token`
  (`LB_CONTROL_PLANE_AUTH_TOKEN`). When set, the token is attached to every
  RPC on all of the data plane's connections to the control plane
  (backend-list stream, route-table stream, health reports, metrics
  reports).

**Off by default.** With no token configured the API is unauthenticated —
any client that can reach `:9090` (and pass TLS, if enabled) gets full
access — so a deployment that never sets the flag is unchanged, and the
control plane logs a warning at startup when it is running unauthenticated.

**Send it over TLS.** The bearer credential works over a plaintext
connection (so it can be used in local development), but on a plaintext
connection the token travels in the clear. In any real deployment pair it
with transport TLS (`-control-plane-tls` on the data plane, `-tls-cert`/
`-tls-key` on the control plane) so the token is encrypted in transit. The
token gates the gRPC API only — the metrics (`:9100`), ops (`:9101`), and
admin web UI (`:9091`) listeners are unaffected and keep their own
independent auth (the admin UI remains password/session protected).

## Control-plane state store (local JSON or shared Postgres)

The control plane's admin state — pool overrides, per-group algorithm,
sticky and rate-limit config, and the L7 route table — is persisted through
a pluggable **store backend**, selected by `-store-backend`
(`LB_STORE_BACKEND`):

- **`file`** (default) — the original behaviour: local JSON files under the
  admin store paths. Zero external dependencies; state lives in the
  container/volume. Fine for a single control plane.
- **`postgres`** — admin state is stored in a shared PostgreSQL database
  (table `jbalance_admin_state`, created on first use), so **multiple
  control-plane replicas pointed at the same database share one source of
  truth**. This is the basis for running the control plane HA (more than
  one replica behind the gRPC listener) without the replicas diverging on
  admin state. Set the connection string with `-store-dsn`
  (`LB_STORE_DSN`), e.g.
  `postgres://user:pass@host:5432/jbalance?sslmode=require`.

```bash
export LB_STORE_BACKEND=postgres
export LB_STORE_DSN='postgres://lb:secret@db:5432/jbalance?sslmode=require'
go run ./cmd/controlplane
```

The `file` backend remains the default, so a deployment that never sets
`-store-backend` is unchanged and needs no database. (The route table reads
and writes through the shared backend today; the remaining admin stores use
the same `BlobStore` interface and adopt the shared backend the same way.)

## L7 routing

By default, a data plane instance is pinned to a single backend group
(`-group`) for its entire lifetime — every request it proxies goes to that
one group. **Routes**, in the admin web UI, lets a global L7 route table
send different requests to different groups from that same instance and
listener, without running a separate data plane per group.

Each rule matches on:
- **Host** — exact match; blank or `*` matches any host.
- **Path prefix** — a literal prefix (e.g. `/api/`); blank or `/` matches
  every path. Not a pattern language — deliberately simple for a first cut.
- **Methods** — a comma-separated list (e.g. `GET, POST`); blank matches
  any method.
- **Header / query matches** — optional extra conditions that must *all*
  hold on top of host/path/method (see below); blank means no such
  condition.

and, if matched, sends the request to the rule's **target group** instead
of the instance's default. Rules are evaluated top to bottom; the first
match wins, and the routes editor's row order is that evaluation order.
An empty table — or a request matching no rule — falls back to the
instance's own `-group`, so upgrading to a version with L7 routing changes
nothing for a deployment that never configures a route.

**Weighted traffic splitting (canary).** A rule can send its matched
traffic to a *weighted set* of groups instead of a single target — for
canary rollouts and blue/green shifts. In the routes editor's **Split
(canary)** field, enter `group:weight, group:weight` (e.g.
`web-stable:90, web-canary:10`) and each matching request is sent to one
of those groups chosen by weight — here ~90% to `web-stable`, ~10% to
`web-canary`. Leave the field blank to use the row's single target group
as before. A split group is discovered and subscribed to lazily, exactly
like any other routed group, so pointing 10% of traffic at a brand-new
canary group needs no restart. To shift the rollout, just change the
weights and save; to finish it, blank the split and point the target
group at the promoted version.

**Header / query-parameter matching.** Beyond host/path/method, a rule can
require specific request **headers** and/or **query parameters**, entered
in the routes editor's **Match (header/query)** field — one condition per
line. All conditions on a rule (including its host/path/method) must hold
for the rule to match (AND semantics), so this is how you route two
requests to the *same* path to different groups based on a header or a
flag. Syntax:

| Line | Matches when |
|------|--------------|
| `header:X-Api-Version: 2` | request header `X-Api-Version` equals `2` |
| `header:X-Debug` | request header `X-Debug` is present (any value) |
| `query:canary=true` | query parameter `canary` equals `true` |
| `query:debug` | query parameter `debug` is present (any value) |

A bare `Name: value` line with no `header:`/`query:` prefix is treated as a
header condition. Header-name matching is case-insensitive (per HTTP);
header values and all query comparisons are case-sensitive. Typical uses:
send `X-Api-Version: 2` callers to a new backend group while everyone else
falls through to the current one, or gate a canary group behind a
`?canary=true` flag. Like every other route field, these conditions live
in the global route table and take effect the moment the table is saved —
no restart, no per-instance config.

The route table is global (not per-group) and pushed to every connected
data plane instance the moment it's saved, over its own gRPC stream
(`StreamRoutes`, alongside each group's `StreamBackends` stream). A data
plane instance discovers additional groups referenced by a route lazily —
the first request that actually resolves to a group it isn't already
subscribed to triggers that group's subscription, health checking, and
health reporting to start, exactly as if `-group` had named it from the
start. Stored in a local JSON file (`-admin-routes-path`, default
`/var/lib/go-loadbalancer/routes.json`), same pattern as overrides and
algorithm selection.

**Request rewriting.** A rule can also transform a matched request before
it is proxied, configured in two extra fields on each row of the routes
editor:

- **Strip prefix** — a literal path prefix removed before proxying, so a
  request to `/api/v1/orders` matched by a rule with strip prefix `/api`
  reaches the backend as `/v1/orders`. (A backend that expects to be
  mounted at root doesn't need to know about the `/api` gateway prefix.)
- **Req headers** — one `Name: value` per line to **set** a request header
  sent to the backend (e.g. `X-From: edge`), or `-Name` on its own line to
  **remove** an incoming header before it reaches the backend (e.g.
  `-X-Debug`).

A rule can also rewrite the **backend's response** on the way back to the
client: `set_response_headers` (a `Name: value` map applied to the
response) and `remove_response_headers` (a list of header names stripped
from the response) on the route's `RouteRewrite`. Applied via the reverse
proxy's `ModifyResponse` hook — e.g. inject an `X-Served-By: jbalance`
header, or strip a backend's `Server` header before it reaches the client.
Response-header rewriting is set through the route API (`RouteRewrite`
proto / control-plane route store); unlike the request-side fields it has
no dedicated admin-editor column yet.

Rewrites are part of the same global route table, pushed to every data
plane with the rest of the route, so they take effect immediately on save
with no restart. A rule with no rewrite fields behaves exactly as before.

**Current limitation:** the admin UI's Fleet view shows one group per
instance ID, taken from its most recently opened `StreamBackends` stream —
an instance now proxying to multiple groups via routing will show
whichever group it subscribed to last, not the full list. Fixing this
would mean tracking group per-stream rather than per-instance in the
Fleet view; noted as a follow-up rather than blocking this feature, since
it's a display-only gap and doesn't affect actual routing/proxying
behavior.

**Redirect action.** Instead of proxying to a backend, a matched rule can
answer the client directly with an HTTP redirect — configured in the
routes editor's **Redirect** field. When set, the matched request is
answered with a `Location` response and **never reaches a backend group**
(so the row's target group is ignored for redirected requests). Syntax:

| Redirect field | Result |
|----------------|--------|
| `/new-path` | 302 redirect to `/new-path` (relative) |
| `https://example.com/new` | 302 redirect to the absolute URL |
| `https://example.com/new 301` | 301 (permanent) redirect |

A trailing status code is optional; leave it off for the default `302`
(Found). Only 3xx redirect codes are honoured (`301`, `302`, `303`, `307`,
`308`); any other value falls back to `302`, so a misconfigured route can
never emit a non-redirect status here. The location must be an `http(s)`
URL or a path starting with `/` (no control characters, no `javascript:`
or `//host`); set `-redirect-allowed-hosts` (`LB_REDIRECT_ALLOWED_HOSTS`) on
the control plane to restrict absolute URLs to specific hosts. A redirect
is served before edge authentication, so a rule with both a redirect and an
auth mode is rejected on save. Leave the field blank to proxy
normally. Typical uses: force `http`→`https`, retire an old path with a
permanent `301`, or point a vanity host at its real destination — all
without standing up a backend for it. Like every other route field, the
redirect lives in the global route table and takes effect the moment the
table is saved (no restart). Backed by the `RouteRedirect` proto message
(`location`, `status_code`) on each `Route`.

**Per-route IP allow/deny (CIDR ACL).** A rule can restrict which client
IPs may use the route, evaluated **at the edge** like edge auth — a
rejected client gets `403 Forbidden` and never reaches a backend.
Configured in the routes editor's **IP ACL** field. Syntax:

| IP ACL field | Result |
|--------------|--------|
| `allow 10.0.0.0/8 192.168.1.5` | only clients in those CIDRs/IPs are permitted; everyone else is `403` |
| `deny 203.0.113.0/24` | clients in that range are `403`; everyone else is allowed |

Entries are CIDR blocks (e.g. `10.0.0.0/8`) or bare IPs (treated as a
single-host `/32` or `/128`), space-separated after the `allow`/`deny`
mode word. The client IP is the **TCP peer address**; a client-supplied
`X-Forwarded-For` is ignored unless the peer is listed in the data plane's
`-trusted-proxies` (`LB_TRUSTED_PROXIES`, default empty). Behind a load
balancer, set it to the balancer's CIDR; the right-most hop that is not a
trusted proxy is then used as the client. Invalid ACL config (unknown mode,
no entries, a bad CIDR) is **rejected on save**, and the data plane fails
closed: an `allow` ACL with no usable entries denies every client, and an
unparseable client IP against an ACL is rejected. Leave the
field blank for no IP restriction (all clients allowed). Because it's
per-route, different paths/hosts from the same instance can carry different
(or no) IP restrictions. Backed by the `RouteIPACL` proto message (`mode`,
`cidrs`) on each `Route`; part of the global route table, so it takes
effect on save with no restart.

**Header and query matches are not a security boundary.** The client
chooses which route it matches by sending or omitting a header or query
parameter, so a request that omits it falls through to a later or default
route. Put IP ACLs and auth on the catch-all route too.

## Edge authentication (per-route)

A route can require callers to **authenticate before the request is
proxied** — checked at the edge, so an unauthenticated request is rejected
with `401` and never reaches a backend. Configured per rule in the routes
editor's **Auth** field (open by default). This is distinct from
[control-plane API authentication](#control-plane-api-authentication),
which secures the data-plane↔control-plane gRPC link, not real client
traffic.

Two modes:

- **API key** — `apikey:KEY1,KEY2` requires the request to carry one of the
  listed keys in the `X-API-Key` header. Keys are compared in constant time.
- **JWT** — `jwt:hmac:SECRET` requires a `Authorization: Bearer <token>`
  whose JWT validates against the HMAC secret (HS256/384/512) and is
  unexpired. Append `:issuer:audience` (`jwt:hmac:SECRET:my-iss:my-aud`) to
  also require those claims. RSA-signed tokens (RS256/384/512) are supported
  in the route policy via a configured public key.

A failed check returns `401` with an appropriate `WWW-Authenticate`
challenge; an unknown/misconfigured mode fails closed (rejects) rather than
silently allowing. Auth is part of the global route table, pushed to every
data plane, so it takes effect on save with no restart. Because it's
per-route, different paths/hosts from the same instance can have different
(or no) auth.

## Sticky sessions

By default, every load-balancing algorithm (round robin, least
connections, random) picks a backend independently per request — nothing
ties a client to the same backend across multiple requests. **Sticky
sessions**, configurable per group from the dashboard, changes that: once
enabled for a group, the data plane pins each client to whichever backend
it was first sent to, via a cookie, and keeps sending that client's
subsequent requests to the same backend as long as it stays healthy.

Per-group settings:
- **Enabled** — on/off. Disabled by default, and disabling it takes
  effect immediately for new requests (existing affinity cookies simply
  stop being honoured).
- **Cookie name** — defaults to `jb_affinity` if left blank.
- **TTL** — how long the affinity cookie lives, refreshed on every
  request that uses it. Defaults to 30 minutes if left blank or zero.

**Failover behavior:** if a client's pinned backend becomes unhealthy or
is removed from the group entirely, the very next request from that
client falls back to the group's normal load-balancing algorithm and the
client is re-pinned to whatever backend that selects — a client is never
stuck failing because its original backend went away.

**How pinning works:** the affinity cookie's value is the backend's own
address. This is deliberately simple, with a real (if minor) tradeoff:
the client can see the internal address of the backend it's pinned to.
Forging or tampering with the cookie value can't route a client to an
address outside the group, though — every incoming cookie value is
checked against the group's actual current healthy backend list before
being honoured, and anything else falls back to normal selection.

Like the load-balancing algorithm, sticky-session configuration is
pushed to every data plane instance as part of its `BackendSet` update —
no separate round trip, no data plane restart required. Stored in a
local JSON file (`-admin-sticky-path`, default
`/var/lib/go-loadbalancer/sticky.json`), same pattern as the other
per-group settings.

**Interaction with L7 routing:** sticky sessions are configured per
*backend group*, not per route. If a route table sends different
requests from the same client to different groups, each group's affinity
(if enabled) is tracked independently via its own cookie.

## Rate limiting

Each group can enforce a **per-client request rate limit**, configured
from the dashboard like the load-balancing algorithm and sticky-session
settings (not a startup flag). Enable it per group and set:

- **req/s** — the sustained per-client rate (requests per second).
- **burst** — the token-bucket depth: how many requests a client may make
  in a burst above the sustained rate before being limited. Defaults to
  the rate (a one-second burst) when left blank.

Each data plane keeps an independent token bucket per client IP within
each group; a client that outpaces its bucket gets **HTTP 429**. The limit
is pushed to every subscribed data plane as part of the group's
`BackendSet` — no separate round trip, no data plane restart. Stored in a
local JSON file (`-admin-ratelimit-path`, default
`/var/lib/go-loadbalancer/ratelimit.json`), same pattern as the other
per-group settings.

Rate limiting applies to **L7 (`http`) mode only** — it's request-scoped,
and an L4/`tcp` proxy has no request boundaries within a connection. A
client IP behind a trusted proxy is taken from the left-most
`X-Forwarded-For` entry when present, otherwise the direct connection
address.

## L4 (raw TCP) mode

Pass `-protocol=tcp` (or `LB_PROTOCOL=tcp`) to run a data plane instance
as a raw TCP proxy instead of the default HTTP reverse proxy:

```bash
go run ./cmd/dataplane -protocol=tcp -group=web-tier -listen-addr=:8080
```

Each accepted TCP connection selects a backend from `-group` using the
same weighted algorithm (round robin / least connections / random) and
health-checking the control plane already applies in HTTP mode, then
pipes bytes bidirectionally between the client and that backend for the
connection's entire lifetime — no re-selection happens partway through a
connection, since a raw TCP proxy has no concept of "request" within one.

Use this for anything that isn't HTTP: a database's wire protocol, a
custom TCP service, or terminating nothing and passing TLS straight
through to backends that handle it themselves.

**What doesn't apply in `tcp` mode:**
- **L7 routing** — a TCP proxy has no visibility into what's inside the
  bytes it forwards, so there's no host/path/method to route on. A `tcp`
  instance is pinned to its `-group` for its entire lifetime, the same
  way an HTTP data plane instance was before L7 routing existed.
- **Sticky sessions** — these work via an HTTP cookie, which doesn't
  exist at this layer. Ordinary TCP connection semantics already provide
  a form of "stickiness" for the life of one connection, since every
  byte on a connection goes to the same backend by construction.

**What still works exactly the same:** health checking, the admin web
UI's Fleet view (a `tcp` instance shows up there identically, since it
uses the same control-plane subscription and health-reporting machinery
as an `http` instance), weight overrides, drain, and algorithm
selection — all of it is backend-group-level state that both proxy
modes read from the same `BackendList`.

`-http-tls-cert`/`-http-tls-key` (despite the flag name, shared with
`tcp` mode) terminate TLS at the listener in either mode; leave them
unset to accept plaintext TCP. See [TLS termination](#tls-termination-sni--hot-reload)
below for serving multiple hostnames (SNI), hot-reloading a rotated
certificate without a restart, and requiring client certificates (mutual
TLS).

## TLS termination (SNI + hot-reload)

A data plane instance can terminate TLS at its own listener in both
`http` and `tcp` modes. The simplest form is a single certificate:

```bash
go run ./cmd/dataplane -http-tls-cert=/certs/web.crt -http-tls-key=/certs/web.key
```

Beyond that single pair, three production capabilities are available:

- **SNI (multiple hostnames on one listener).** Pass additional
  `certfile:keyfile` pairs via `-http-tls-certs`
  (`LB_HTTP_TLS_CERTS`), comma-separated. On each connection the right
  certificate is chosen by matching the client's requested server name
  against each certificate's DNS names (wildcard SANs like
  `*.example.com` are honoured). A client that sends no SNI, or an
  unrecognised name, gets the first configured certificate as a fallback.

  ```bash
  go run ./cmd/dataplane \
    -http-tls-cert=/certs/web.crt -http-tls-key=/certs/web.key \
    -http-tls-certs=/certs/api.crt:/certs/api.key,/certs/admin.crt:/certs/admin.key
  ```

- **Hot-reload (rotate a cert without a restart).** Set
  `-http-tls-reload-interval` (`LB_HTTP_TLS_RELOAD_INTERVAL`) to poll the
  certificate files for changes and reload them in place — so a renewed
  certificate is picked up live. A `SIGHUP` to the process forces an
  immediate reload regardless of the interval. Reloads are **atomic and
  fail-safe**: if a reload can't parse (a half-written file mid-rotation,
  say), the previously-loaded certificates keep serving rather than the
  listener breaking.

- **Mutual TLS (require client certs).** Set `-http-tls-client-ca`
  (`LB_HTTP_TLS_CLIENT_CA`) to a CA certificate to require and verify
  client certificates against it. This is distinct from the control-plane
  mTLS (`-control-plane-tls-*`), which secures the data-plane↔control-plane
  gRPC link rather than real client traffic.

Like the other listener settings, TLS is a per-instance startup
configuration (flags/env), not admin-UI runtime state.

## gRPC and HTTP/2 backends

By default the L7 proxy connects to backends over HTTP/1.1 (HTTP/2 is
still negotiated via ALPN when a backend is reached over TLS). To proxy
**gRPC** — or any HTTP/2-only backend — that does not terminate TLS, set
`-backend-protocol=h2c` (`LB_BACKEND_PROTOCOL=h2c`):

```bash
go run ./cmd/dataplane -backend-protocol=h2c -group=grpc-tier
```

This does two things:

- **To the backend:** the proxy speaks **h2c** (prior-knowledge HTTP/2
  over cleartext), which is what a gRPC server without TLS expects. gRPC
  is HTTP/2 by construction, so this is what lets gRPC calls flow through
  end to end.
- **On the listener:** h2c is enabled on the instance's own traffic port,
  so a plaintext gRPC/HTTP2 client can connect to the proxy. Ordinary
  HTTP/1.1 clients still work on the same port (the h2c handler upgrades
  only connections that send the HTTP/2 preface).

When the listener terminates TLS (see [TLS termination](#tls-termination-sni--hot-reload)),
HTTP/2 is negotiated with clients via ALPN automatically; `-backend-protocol`
still controls how the proxy talks to the backends behind it.

All the group-level machinery — load-balancing algorithm, health checks,
outlier detection, weight overrides, and drain — applies to gRPC-tier
groups exactly as it does to HTTP/1.1 ones. Note that per the retry rules
under [Timeouts, retries, and connection draining](#timeouts-retries-and-connection-draining),
requests with a body (which includes gRPC calls) are never retried, so a
connection-level failure surfaces to the client rather than being silently
replayed.

## WebSocket and streaming (SSE)

The L7 proxy handles **protocol upgrades** (WebSocket, and any
`Connection: Upgrade` handshake) and **streaming responses** (Server-Sent
Events, chunked/streaming bodies) natively:

- An upgrade request is proxied over a hijacked, bidirectionally-piped
  connection for its whole lifetime, and is explicitly excluded from the
  buffered retry path (an upgrade is a stateful handshake that can't be
  replayed or buffered) — so WebSocket traffic flows straight through to
  the resolved group's backend.
- Responses are flushed to the client as they are produced
  (`FlushInterval = -1`), so an SSE stream or any long-lived streaming
  response reaches the client incrementally rather than being held until
  the backend closes it.

Both work through the same group resolution, health checking, and
load-balancing as ordinary requests; a backend is selected once per
connection (as with L4/TCP), since an upgraded connection has no
per-request boundary to re-balance on.

## Health checking

Every data plane instance probes each of its backends on a timer and takes
unhealthy ones out of rotation locally, reporting its view back to the
control plane for the admin dashboard (see **Per-backend health status**
above). A backend must fail `LB_UNHEALTHY_THRESHOLD` (default 3)
consecutive probes before being removed and succeed `LB_HEALTHY_THRESHOLD`
(default 2) consecutive probes before being returned — hysteresis that
avoids flapping over a single transient blip.

Two probe modes are available, selected by `LB_HEALTH_CHECK_MODE`:

- **`tcp`** (default): a plain TCP connect probe. Protocol-agnostic and
  good enough to detect a backend that's down or unreachable, but it marks
  a backend healthy as long as it *accepts* connections — even if the
  application behind it is returning errors.
- **`http`**: issues an HTTP `GET` to a configured path and treats the
  backend as healthy only if the response status matches the expected
  class. This catches a backend that accepts TCP connections but is
  actually serving errors (e.g. HTTP 500s) — a failure mode a connect
  probe silently treats as healthy.

Shared settings (both modes): `LB_HEALTH_CHECK_INTERVAL` (default 5s) and
`LB_HEALTH_CHECK_TIMEOUT` (default 2s per probe).

HTTP-mode settings:

- `LB_HEALTH_CHECK_PATH` — path to GET (default `/`).
- `LB_HEALTH_CHECK_EXPECT_STATUS` — exact status code required for healthy;
  `0` (default) means any `2xx`.
- `LB_HEALTH_CHECK_SCHEME` — `http` (default) or `https` for the probe.
- `LB_HEALTH_CHECK_HOST` — override the `Host` header sent with the probe
  (useful when a backend routes by virtual host); defaults to the backend
  address.

The health-check configuration is global to the data plane instance and
applies to every group it proxies to (the default `-group` and any group
discovered via an L7 route), in both `http` and `tcp` proxy modes.

## Passive outlier detection (circuit breaking)

Active health checks (above) probe each backend on a fixed timer. Between
those probes a backend can start failing real requests, and active
checking won't notice until the next tick. **Passive outlier detection**
closes that gap: it watches the outcome of actual proxied traffic and
ejects a backend that is *currently* returning errors, then automatically
re-admits it after a cooldown.

Enable it with `-outlier-detection` (`LB_OUTLIER_DETECTION=true`). It works
in both `http` and `tcp` modes — in `http` a connection-level failure or a
`5xx` response counts as an error; in `tcp` a failed dial to the backend
counts.

- `LB_OUTLIER_CONSECUTIVE_ERRORS` (default 5) — consecutive errors against
  one backend before it is ejected. A single success resets the counter,
  so an occasional error never accumulates into an ejection.
- `LB_OUTLIER_EJECT_DURATION` (default 30s) — how long an ejected backend
  stays out of rotation. Repeated ejections of the *same* backend back off
  linearly (2×, 3×, …) up to `LB_OUTLIER_MAX_EJECT_DURATION` (default 5m),
  so a persistently-bad backend isn't re-admitted every few seconds only
  to fail again.
- `LB_OUTLIER_MAX_EJECT_PERCENT` (default 50) — a safety cap: passive
  detection will never eject more than this percent of a group at once. If
  a shared dependency fails and every backend starts erroring, ejecting
  them all would take the service fully down; past the cap, backends stay
  in rotation (still failing, but reachable) rather than the group going
  empty. An ejection is granted again as soon as headroom frees up.

Re-admission is **automatic and timer-free**: the moment an ejection
window lapses, the next backend selection returns that backend to
rotation. This is complementary to, not a replacement for, active health
checks — a backend that's genuinely down is still caught by the active
checker and reported to the admin dashboard; passive detection just reacts
faster to errors that only show up under real traffic.

Like the health-check settings, outlier detection is a per-instance
startup configuration (flags/env) applied uniformly to every group the
instance proxies to, not a per-group admin-UI runtime control.

## Timeouts, retries, and connection draining

The data plane bounds how long it waits on a backend, retries around a
dead one where it's safe to, and drains in-flight work on shutdown rather
than cutting it off.

**L7 (HTTP) mode:**

- `LB_PROXY_CONNECT_TIMEOUT` (default 5s) — bounds establishing the TCP
  connection to a backend.
- `LB_PROXY_RESPONSE_TIMEOUT` (default 30s; `0` disables) — bounds waiting
  for the backend's response headers after the request is written.
- `LB_PROXY_MAX_RETRIES` (default 1) — additional backends to try after a
  **connection-level** failure. A retry only happens for **bodyless,
  idempotent** requests (`GET`/`HEAD`/`OPTIONS`/`TRACE`) and only **before
  any response byte has reached the client** — the failed attempt's output
  is buffered and discarded, so a retry can still respond cleanly. Requests
  with a body, and non-idempotent methods (`POST`/`PUT`/…), are never
  retried.
- `LB_PROXY_RETRY_BACKOFF` (default 50ms) — base delay between retries
  (linear: each successive retry waits one more multiple of it).

**L4 (TCP) mode:**

- `LB_TCP_DIAL_TIMEOUT` (default 5s) — bounds connecting to the selected
  backend before the client connection is closed. (There is no
  request-level retry at this layer — a raw TCP proxy has no concept of a
  "request" within a connection.)

**Connection draining (both modes):** on shutdown the instance stops
accepting new work and then waits up to `LB_SHUTDOWN_GRACE` (default 5s)
for in-flight requests (L7) or connections (L4) to complete before forcing
them closed.

## Resource limits and panic recovery

L7 (HTTP) mode hardens the request path against a buggy backend request, a
runaway client, and a latent code-path bug — none of which should be able
to take the whole instance down or exhaust its memory.

**Panic recovery.** Every L7 request passes through a recovery middleware:
if the handler chain panics (a bug in the proxy, a middleware, or the
stdlib), the panic is **recovered**, logged at `error` with the request's
`request_id`, method, path and a stack trace, counted in
`jbalance_http_panics_total`, and turned into a `500` — the process keeps
serving every other request instead of crashing. (The stdlib's deliberate
`http.ErrAbortHandler` stream-abort sentinel is intentionally *not*
swallowed.) A non-zero `jbalance_http_panics_total` is always worth
alerting on: it means real requests are hitting a bug.

**Resource limits** (all default to off/unlimited except the header caps):

- `LB_MAX_CONNS` (default `0` = unlimited) — maximum requests served
  **concurrently**. A request arriving while the limit is saturated is
  rejected **immediately** with `503` and `Retry-After: 1` rather than
  queued, so a connection flood cannot grow the process's memory without
  bound (each queued request otherwise pins a goroutine, its buffers, and a
  backend connection).
- `LB_MAX_HEADER_BYTES` (default `1048576` = 1 MB) — maximum size of the
  request headers the server will read (`http.Server.MaxHeaderBytes`).
- `LB_MAX_BODY_BYTES` (default `0` = unlimited) — maximum request body
  size in bytes; a larger body is rejected before it is streamed to (and
  buffered by) a backend.
- `LB_READ_HEADER_TIMEOUT` (default 10s) — how long the server waits to
  read a request's headers before timing out the connection
  (`http.Server.ReadHeaderTimeout`); guards against slowloris-style
  header-drip attacks that hold a connection open by trickling headers.

These act only on the L7 traffic listener. The metrics (`:9100`) and
ops/health (`:9101`) listeners keep their own fixed 10s header-read
timeout and are unaffected.

## Monitoring and metrics

Every data plane instance exposes traffic metrics two ways at once, kept
in sync by construction (both read from the same underlying counters):

**Prometheus.** Each instance serves `GET /metrics` on its own listener
(`-metrics-addr`, default `:9100`) — deliberately separate from the
traffic port, so a Prometheus scrape can never compete with (or be
mistaken for) an actual proxied request or TCP connection. Metrics
exposed, all labelled by `group`:

- `jbalance_http_requests_total{group,status}` — counter, `status` is a
  response class (`2xx`/`4xx`/`5xx`/etc), L7 mode only
- `jbalance_http_request_duration_seconds{group}` — histogram, L7 mode only
- `jbalance_active_connections{group}` — gauge, in-flight requests, L7 mode only
- `jbalance_http_retries_total{group}` — counter, retry attempts against a
  different backend after a connection-level failure (excludes the initial
  attempt), L7 mode only
- `jbalance_http_panics_total{group}` — counter, panics recovered by the L7
  panic-recovery middleware (each turned into a 500 rather than crashing the
  process), L7 mode only; a non-zero value is always worth alerting on
- `jbalance_tcp_connections_total{group}` — counter, L4 mode only
- `jbalance_tcp_bytes_total{group,direction}` — counter, `direction` is `in`/`out`, L4 mode only
- `jbalance_tcp_active_connections{group}` — gauge, L4 mode only
- `jbalance_backends_healthy{group}` / `jbalance_backends_total{group}` /
  `jbalance_backends_ejected{group}` — gauges, read live from the current
  backend list on every scrape (not cached); `ejected` is the count of
  backends passively removed from selection by outlier detection (circuit
  breaking). Present in both modes

Point an existing Prometheus/Grafana setup at `<instance>:9100/metrics`
on every data plane instance for full histograms, long-term retention,
alerting rules, and whatever dashboards you'd build for any other
service — this is the integration path for real production monitoring.
Set `-metrics-disable` (or `LB_METRICS_DISABLE=true`, or
`-metrics-enabled=false` / `LB_METRICS_ENABLED=false`) to turn the
endpoint off entirely.

**Built into the admin console.** The Dashboard's **Traffic** section
works without any of the above — no Prometheus server required. Each
data plane instance also pushes a small traffic summary straight to the
control plane (`-metrics-report-interval`, default 10s), the same push
model `ReportHealth` already uses for backend health, since the control
plane has no route back to reach a data plane instance directly to scrape
it. This gives you:
- A live chart (requests/sec, active connections, 5xx errors/sec, average
  latency) aggregated across every group, polling `/metrics.json` every
  3 seconds — switch what it plots with the tabs above the chart.
  Bounded to roughly the last 10 minutes of history, kept in memory only
  (consistent with this project's no-external-database pattern
  everywhere else).
- A **Traffic by group** table: cumulative requests/errors, current
  active connections, and average latency, summed/averaged across every
  data plane instance currently (or recently) reporting for that group.

A group with no data plane instance reporting on it yet simply doesn't
appear in either view, rather than showing misleading all-zero values —
the same "no data yet" distinction the health-status display already
makes.

## Liveness and readiness probes

Each data plane instance serves two orchestrator health probes on a
dedicated ops listener (`-ops-addr`, default `:9101`, set via
`LB_OPS_ADDR`) — deliberately on its own port, separate from both the
traffic listener and the metrics listener, so a kubelet/load-balancer
probe never competes with proxied traffic. Because it is its own HTTP
server, the probes work in **tcp (L4) mode** too, which otherwise stands
up no HTTP server of its own. Set `LB_OPS_ADDR=` (empty) to disable it.

- `GET /healthz` — **liveness.** Always returns `200 ok` while the process
  is running. A failing liveness probe tells the orchestrator to *restart*
  the pod, so this reports only that the process itself is alive — never a
  transient lack of backends, which a restart would not fix.
- `GET /readyz` — **readiness.** Returns `200 ready` when configuration has
  loaded *and* at least one backend is healthy across every group this
  instance is tracking; otherwise `503 not ready: no healthy backends`. A
  failing readiness probe pulls the instance *out* of the service's
  endpoints (it stops receiving traffic) without restarting it, and it
  rejoins automatically once a backend goes healthy again. The check reads
  the live backend lists on every request — no caching.

```bash
curl http://localhost:9101/healthz   # -> 200 "ok"
curl http://localhost:9101/readyz    # -> 200 "ready" or 503 "not ready: no healthy backends"
```

Kubernetes probe example for a data plane Pod (ops port `9101`):

```yaml
livenessProbe:
  httpGet:
    path: /healthz
    port: 9101
  initialDelaySeconds: 5
  periodSeconds: 10
readinessProbe:
  httpGet:
    path: /readyz
    port: 9101
  initialDelaySeconds: 5
  periodSeconds: 5
```

## Structured logging

Both binaries log through the standard library's structured logger
(`log/slog`), so every application log line is emitted as a consistent,
machine-parseable record instead of an ad-hoc `printf` string. Two
settings, shared by the control plane and the data plane, control it:

| Flag | Env | Default | Values |
|---|---|---|---|
| `-log-level` | `LB_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `-log-format` | `LB_LOG_FORMAT` | `text` | `json`, `text` |

`text` is the default so local runs stay human-readable; select `json` in
production for a log-aggregation pipeline. Every record carries a
`component` field (`controlplane`, `dataplane`, `pool`, `tlsutil`, …) so
you can tell where a line came from, and application logs are written to
**stderr** (keeping stdout free). Setting the level to `debug` turns on the
most verbose output; `warn`/`error` quieten a noisy environment to only
the lines that matter.

The same `LB_LOG_FORMAT` choice also governs the per-request **access log**
below, so you pick a format once and both the application log and the
access log agree. While serving an HTTP request, the data plane threads
that request's `X-Request-Id` (see request tracing below) into every
application log line it emits, so an error logged deep in the proxy path
can be correlated to the exact request that triggered it.

## Startup configuration validation

Both binaries validate their entire `LB_*` configuration **once, at
startup, before anything else happens** — before a listener is opened, a
provider is built, a credential is loaded, or a background goroutine is
started. An invalid setting causes the process to print a clear error and
**exit non-zero immediately**, instead of surfacing later as an obscure
runtime failure (a listener that never binds, a TLS handshake that fails on
the first connection, a negative timeout that silently means "no timeout").

The validator reports **every** problem it finds in one pass, not just the
first, so an operator fixing a bad config sees the whole list at once
rather than restarting repeatedly:

```
$ LB_PROTOCOL=udp LB_LOG_LEVEL=trace LB_HEALTH_CHECK_TIMEOUT=-1s dataplane
ERROR startup configuration invalid component=dataplane error="invalid configuration (3 problem(s)):
  - -protocol (LB_PROTOCOL) "udp" is invalid (must be one of: http, tcp)
  - -log-level (LB_LOG_LEVEL) "trace" is invalid (must be one of: debug, info, warn, error)
  - -health-check-timeout (LB_HEALTH_CHECK_TIMEOUT) must be positive (got -1s)"
# exit status 1
```

What is checked:

- **Enumerations** — `-protocol`, `-health-check-mode`, `-health-check-scheme`,
  `-backend-protocol`, `-access-log-format`, `-log-level`, `-log-format`,
  and `-provider` must each be one of their documented values.
- **Addresses** — every listen address (`-listen-addr`, `-metrics-addr`,
  `-ops-addr`, `-grpc-addr`, `-admin-addr`) and dial target
  (`-control-plane-addr`) must be a well-formed `host:port` with a valid
  port. (`-ops-addr` may be empty to disable the ops listener.)
- **Timeouts and counts** — durations that must be positive (health-check
  interval/timeout, connect and TCP dial timeouts, reconcile interval,
  `-read-header-timeout`) are rejected when zero or negative; documented
  "disabled" sentinels (`-proxy-response-timeout=0`, `-shutdown-grace=0`,
  `-proxy-max-retries=0`, `-max-conns=0`, `-max-body-bytes=0`) are still
  accepted. `-max-header-bytes` must be positive. Thresholds, percentages,
  and ports are range-checked.
- **TLS material** — cert/key flags must be set together; a client-CA
  (mTLS) requires a server certificate; and every configured cert/key/CA
  file must exist **and actually load** — the same load the process would
  otherwise attempt on its first connection, done up front instead.
- **Provider requirements** — the `azure-vmss` provider requires a
  subscription ID, resource group, and at least one group spec; the
  `kubernetes` provider requires at least one group spec.
- **Mutually-exclusive / no-op flags** — e.g. control-plane client-TLS
  material passed without `-control-plane-tls` (which would silently do
  nothing) is rejected rather than ignored.

No new flags are introduced by this validation — it only tightens how the
existing configuration is checked.

## Access logging and request tracing

Metrics tell you how much traffic there is and how fast it is in
aggregate; an **access log** tells you what happened to one specific
request. The two are complementary, and read by different audiences (a
Prometheus scrape or the admin chart vs. a human tailing logs or a
log-aggregation pipeline), so access logging is a separate, opt-in output
on the data plane's L7 (HTTP) mode.

Enable it with `-access-log` (`LB_ACCESS_LOG=true`). Each proxied request
then produces one line capturing the method, host, path, response status,
bytes written, latency, client IP, resolved backend group, the backend
the request was finally sent to, how many retries it took, and the
request's trace ID. Choose the line format with `-access-log-format`
(`LB_ACCESS_LOG_FORMAT`): `json` (default — one JSON object per request,
ready for structured querying) or `text` (a compact human-readable line).

**Request tracing.** Every request is stamped with an `X-Request-Id`: an
inbound one is honoured (so an ID assigned by an upstream edge/CDN flows
through unchanged and correlates across every hop), otherwise a fresh
random 128-bit ID is generated. The ID is echoed back to the client on the
response and forwarded to the backend, and it appears in every access-log
line — so a single request can be traced client → proxy → backend by
grepping one value. Tracing runs **even when `-access-log` is off**, since
propagating a correlation ID is cheap and useful on its own; the flag only
controls whether a per-request log line is also written.

Access logging is a per-instance startup setting (like the health-check
mode and proxy timeout flags), not a per-group runtime control, so it is
configured by flag/env rather than from the admin UI. It applies to `http`
mode only — an L4/`tcp` proxy has no request boundaries to log within a
connection (the existing connection-level metrics cover that layer).

## Distributed tracing (OpenTelemetry)

Where the access log records one line per request and metrics aggregate
traffic, **distributed tracing** follows a single request across hops —
client → this proxy → backend — as one correlated trace in Jaeger, Tempo,
Datadog, or any OTLP-compatible backend. It is **opt-in** and `http`-mode
only; disabled, it adds negligible overhead.

Enable it with `-tracing` (`LB_TRACING=true`). Each proxied request then
becomes a span. An inbound **W3C `traceparent`** header is honoured (so a
trace started at an upstream edge/CDN continues through this hop), and the
context is propagated to the backend — complementary to the always-on
`X-Request-Id` correlation, not a replacement for it.

Settings (all flags/env, per-instance):

- `LB_TRACING_ENDPOINT` — OTLP collector `host:port` (e.g. `localhost:4317`
  for gRPC, `localhost:4318` for HTTP). Unset uses the OTLP SDK's own
  default/`OTEL_EXPORTER_OTLP_*` environment.
- `LB_TRACING_PROTOCOL` — `grpc` (default) or `http`.
- `LB_TRACING_INSECURE` — send OTLP over plaintext (no TLS) to the collector.
- `LB_TRACING_SAMPLE_RATIO` — head-based sampling ratio in `[0,1]` (default
  `1` = every request; parent sampling decisions are always respected).
- `LB_TRACING_SERVICE_NAME` — the `service.name` on emitted spans (default
  `jbalance-dataplane`).

```bash
go run ./cmd/dataplane -tracing -tracing-endpoint=localhost:4317 -tracing-insecure
```

## Azure VMSS provider

A real backend pool provider is included: `pool.AzureVMSSProvider` reports
the running instances of one or more Azure VM Scale Sets as backends,
using their private IP addresses.

```bash
export LB_PROVIDER=azure-vmss
export LB_AZURE_SUBSCRIPTION_ID=<your-subscription-id>
export LB_AZURE_RESOURCE_GROUP=<resource-group-containing-the-scale-sets>
export LB_AZURE_VMSS_GROUPS=web-tier:vmss-web:8080,api-tier:vmss-api:8081

go run ./cmd/controlplane
```

`LB_AZURE_VMSS_GROUPS` maps each control-plane group name to the scale set
that backs it and the port the application on each instance listens on:
`group:scaleSetName:port[:weight]`, comma-separated for multiple groups.

**How it works:** on each reconcile tick, the provider makes two Azure API
calls per group — one to list the scale set's VM instances with their
instance view expanded (to check `ProvisioningState` and
`PowerState/running`), and one to list the scale set's network interfaces
(to get each running instance's private IP). This is a fixed two-call cost
regardless of instance count, so it scales to large scale sets without an
N+1 call pattern. Only instances that are both successfully provisioned
and currently running are reported as backends.

**Authentication** uses `azidentity.DefaultAzureCredential`, which tries
(in order) environment variables for a service principal
(`AZURE_CLIENT_ID`, `AZURE_CLIENT_SECRET`, `AZURE_TENANT_ID`), workload
identity, managed identity, and Azure CLI credentials. None of these are
specific to this tool — see [Azure SDK for Go authentication
docs](https://learn.microsoft.com/en-us/azure/developer/go/azure-sdk-authentication)
for how to configure whichever applies to your environment. When running
as an Azure resource (a VM, AKS pod, Container App, etc.), a managed
identity with **Reader** access on the resource group is the simplest and
most secure option — no secrets to manage at all.

## Kubernetes provider

Another real backend pool provider is included: `pool.KubernetesProvider`
reports the ready endpoints of one or more Kubernetes `Service`s as
backends, read from their `EndpointSlice`s.

```bash
export LB_PROVIDER=kubernetes
export LB_K8S_GROUPS=web-tier:default:web:8080,api-tier:default:api:8081
# optional: point at an explicit kubeconfig for local (out-of-cluster) use
# export LB_K8S_KUBECONFIG=/path/to/kubeconfig

go run ./cmd/controlplane
```

`LB_K8S_GROUPS` maps each control-plane group name to the namespace,
`Service`, and port that back it: `group:namespace:service:port[:weight]`,
comma-separated for multiple groups.

**How it works:** on each reconcile tick, the provider lists the
`Service`'s `EndpointSlice`s (`discovery.k8s.io/v1`) and reports each
**ready, non-terminating** endpoint as `<endpoint-ip>:<port>`. Using
EndpointSlices rather than the legacy `Endpoints` API means per-endpoint
readiness/terminating conditions are available directly, so a pod that is
still starting, failing its readiness probe, or being drained is excluded
— the same "only serve traffic to things actually ready for it" principle
the Azure provider applies with running/provisioned state. Endpoint
addresses are de-duplicated across slices.

**Authentication** uses in-cluster config when the control plane runs as a
pod (a `ServiceAccount` with permission to list `EndpointSlice`s in the
target namespaces — no secrets to manage), falling back to a kubeconfig
file for local development: an explicit `LB_K8S_KUBECONFIG` path if set,
otherwise the standard loading rules (`KUBECONFIG` env, then the default
kubeconfig location).

## File backend provider

For a deployment that isn't on Azure or Kubernetes — a fixed fleet, a
service registry that can render a file, or anything you'd rather manage by
hand or by config management — `pool.FileProvider` reads the backend list
from a local YAML file.

```bash
export LB_PROVIDER=file
export LB_FILE_PROVIDER_PATH=/etc/go-loadbalancer/backends.yaml
go run ./cmd/controlplane
```

The file maps each group to its backends:

```yaml
groups:
  web-tier:
    - address: 10.0.0.1:8080
      weight: 2          # relative weight; omit for the default (1)
    - address: 10.0.0.2:8080
  api-tier:
    - address: 10.0.1.1:9090
```

**Hot-reload.** The file's modification time is checked on every reconcile
tick; when it changes, the file is re-read and the new backend set is
pushed to data planes just like a scaling event from a cloud provider — no
restart. Reloads are **fail-safe**: if a reload can't parse (a half-written
file mid-edit), the previously-loaded backends keep serving rather than the
group going empty. A missing or malformed file at startup fails fast with a
clear error.

## Adding a different backend pool provider

To back the control plane with something other than the fake, Azure VMSS,
or Kubernetes providers (vCenter, a different cloud, a service registry,
etc.), implement `pool.Provider`:

```go
type Provider interface {
	Groups(ctx context.Context) ([]string, error)
	Snapshot(ctx context.Context, group string) (Snapshot, error)
}
```

`Groups` should return the pool/group names you want the control plane to
manage. `Snapshot` should return the current set of running instance
IP:port pairs for that group. Wire it in alongside the
`fake`/`azure-vmss`/`kubernetes` cases in `buildProvider`
(`cmd/controlplane/main.go`) — nothing else in the control plane or data
plane needs to change.

## Testing

```bash
go test ./... -race
```

Covers weighted round-robin selection, stale-version rejection, the control
plane's change-detection (only publishes when a backend set actually
differs), and the fake provider's scaling bounds.

## Running via Docker / Docker Compose

```bash
cp .env.example .env
# edit .env as needed — see comments in the file for every available setting
docker compose up --build
```

This starts both the control plane and a single data plane instance, wired
together via Compose's internal DNS (`controlplane:9090`). All settings can
be provided via `.env` — see `.env.example` for the full list, or run
either binary with `-h` to see the equivalent CLI flags (flags always
override the environment).

**Important:** the built-in fake backend provider reports addresses like
`127.0.0.1:8081`, which only resolve correctly when the control plane and
data plane share a network namespace (e.g. both running directly on your
host, as in the "Running locally" section above). Inside separate Docker
containers, `127.0.0.1` refers to *that container*, not the host or other
containers — so the fake provider's backends will correctly show up as
unreachable/unhealthy under Compose. This is expected: the fake provider
exists to exercise the control-plane/data-plane wiring, not to simulate a
real deployment. For a real Docker Compose deployment, wire in a
`pool.Provider` that reports actually-routable addresses (a real cloud
provider, or other containers on the same Compose network by service
name).

**Container hardening.** Both images are built to production-hardening
defaults:

- **Non-root user.** Each container creates an unprivileged `app` user and
  runs the binary as it (`USER app`) rather than as root. The control
  plane's admin store directory (`/var/lib/go-loadbalancer`) is chowned to
  that user so the process can still persist the admin password.
- **Static, stripped binaries.** `CGO_ENABLED=0` with `-ldflags="-s -w"`
  produces a static binary with no symbol table, keeping the runtime layer
  small.
- **`HEALTHCHECK`.** The data plane's healthcheck probes its own ops
  listener (`/healthz` on `:9101`, works in both `http` and `tcp` modes).
  The control plane exposes no unauthenticated HTTP probe surface (its
  admin UI is login-gated), so its healthcheck is a TCP connect check
  against the gRPC listener (`:9090`) — the process is healthy while it is
  accepting connections.

**Published images.** A `Publish images` GitHub Actions workflow
(`.github/workflows/publish.yml`) builds both images and pushes them to the
GitHub Container Registry (`ghcr.io`) — no Docker Hub account or manually
managed registry secret needed, it authenticates with the workflow's
automatic `GITHUB_TOKEN`. Cutting a version tag publishes release images:

```bash
git tag v1.0.0
git push origin v1.0.0
```

produces, for each binary:

```
ghcr.io/<owner>/jbalance-controlplane:v1.0.0   (also :1.0, :1, :latest)
ghcr.io/<owner>/jbalance-dataplane:v1.0.0      (also :1.0, :1, :latest)
```

A manual run (Actions → Publish images → *Run workflow*) instead publishes
an ad-hoc image tagged with the branch name and short commit SHA, without
applying `:latest` — handy for a test build off a branch. Pull with
`docker pull ghcr.io/<owner>/jbalance-dataplane:v1.0.0`.

## Known limitations (by design, for now)

- No connection draining delay when a backend is removed by the pool
  provider itself (as opposed to a manual drain via the admin UI, or a
  data plane shutting down — both of which do drain in-flight work) —
  in-flight requests to a backend the provider stops reporting will fail
  once it's gone rather than being allowed to complete first.
