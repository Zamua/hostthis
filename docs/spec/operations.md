# Operations

Part of the [hostthis spec](../SPEC.md).

## Health endpoints

The HTTP listener serves two process-health endpoints ahead of Host-based routing:

- **`/healthz`** returns `200 ok` whenever the HTTP server responds and echoes
  `X-Backend-Color` when the replica is color-labeled. Kubernetes uses it for
  startup, readiness, and liveness.
- **`/readyz`** is a compatibility endpoint returning `{"ready":true}`. The
  metadata adapter has no application-side activation phase: the runtime
  activates cells on demand.

Both answer on any Host without authentication. They expose no metadata, storage
counters, or operator controls. The Worker's public router answers both on every
public host with the same bodies and headers (it has no color to echo); its
internal router keeps its own `/healthz`.

## Metrics

The service publishes Prometheus metrics on a **separate listener**,
`HOSTTHIS_METRICS_ADDR` (default `:9091`).

Separate, not a path on the public mux, and that is a security boundary
rather than a style choice. `/healthz` and `/readyz` answer on any Host
without authentication; a `/metrics` route beside them would publish
request rates, verb mix and failure counts to anyone who asked. The
metrics port is never routed by the ingress.

The same listener serves Go's pprof endpoints under `/debug/pprof/`.
Wait-dominated latency is invisible to counters and to CPU profiles
alike; a goroutine dump taken during a slow command shows exactly which
call it is blocked in, which is the question a latency investigation
actually asks. pprof exposes stacks and heap contents, so it inherits
the same rule as `/metrics`: private listener only, never the public
mux.

### Why the SSH surface needs this

SSH is the primary interface, and it is the one an operator cannot see
from outside. A reverse proxy handles SSH as plain TCP, so it can report
how many connections are open and nothing more: no command counts, no
durations, no failures. Every question about what users actually do -
which verbs run, how long an upload takes, how often the gate refuses a
key - can only be answered from inside the process.

### What is exported

| metric | type | labels |
| --- | --- | --- |
| `hostthis_ssh_commands_total` | counter | `verb`, `outcome` |
| `hostthis_ssh_command_duration_seconds` | histogram | `verb` |
| `hostthis_ssh_panics_total` | counter | none |

Plus the standard Go runtime and process collectors.

A panic while serving a connection is recovered and logged at error level
(`ssh: panic ...`, with the stack), and the other connections carry on.
Nothing restarts, so `hostthis_ssh_panics_total` is what makes it visible:
any increase is a bug. A session that panicked is not counted in
`hostthis_ssh_commands_total`.

`outcome` is one of `ok`, `refused` (the Sybil gate), `incomplete` (the
session ended without reporting an exit code, i.e. the client hung up),
or `error_<code>` for a structured exit code.

`incomplete` is deliberately distinct from `ok`. Both are "not an error",
and collapsing them would hide clients dropping mid-command.

### Label cardinality is a correctness property

`verb` is derived from the first SSH argument, which is entirely
attacker-controlled. It is mapped through the verb registry: recognised
names pass through, everything else becomes `unknown`. Without that
mapping, anyone could grow the series count without limit by sending
random verbs - a memory-exhaustion path on the metrics server, reachable
by an unauthenticated stranger.

An empty command maps to `upload`, since piping content with no verb is
the service's primary path and deserves its own series.

### Where it is measured

Instrumentation lives in a middleware wrapping the whole SSH chain, not
inside any verb. Two consequences: no verb carries observability code,
and sessions the gate refuses are counted too - they never reach the
dispatcher, and a rising refusal rate is exactly the kind of thing worth
seeing.

---

## Self-hosting

The public `hostthis.dev` is the default deploy, but the same Go binary
runs on any box. Minimal runtime config (env vars or single TOML):

All operator knobs are flags or env vars on the binary (no config
file). Defaults in parens:

```
--ssh-addr               / HOSTTHIS_SSH_ADDR                listen for ssh                          (:2222)
--http-addr              / HOSTTHIS_HTTP_ADDR               listen for http (landing, health)       (:8080)
--apex-domain            / HOSTTHIS_APEX_DOMAIN             public apex                             (hostthis.dev)
--mode                   / HOSTTHIS_URL_MODE                subdomain (prod) | path (dev)           (path)
--slug-host-suffix       / HOSTTHIS_SLUG_HOST_SUFFIX        what follows the slug in an app's host  (.<apex>)
--scheme                 / HOSTTHIS_PUBLIC_SCHEME           https | http                            (https)
--data-dir               / HOSTTHIS_DATA_DIR                where the ssh host key lives            (./data)
--landing                / HOSTTHIS_LANDING                 path to landing.html                    (web/landing.html)
--fresh-keys-per-subnet  / HOSTTHIS_FRESH_KEYS_PER_SUBNET   sybil-gate threshold                    (20)
--fresh-keys-window      / HOSTTHIS_FRESH_KEYS_WINDOW       sybil-gate rolling window               (24h)
                         / HOSTTHIS_LOG_FORMAT              text | json                             (text)

# Storage (metadata and blobs)
                         / HOSTTHIS_WORKER_ENDPOINT          Worker base URL                  (required)
                         / HOSTTHIS_WORKER_TOKEN             bearer token for Worker calls          (unset)

# Limits
                         / HOSTTHIS_CREATE_ADMISSION_WIDTH  same-identity create admission width    (2)
                         / HOSTTHIS_WORKER_PUT_BUDGET_BYTES  in-flight Worker write bytes per process (16777216)
                         / HOSTTHIS_WORKER_PUT_WAIT          max wait for Worker write admission      (30s)
                         / HOSTTHIS_UPLOAD_CONCURRENCY      concurrent uploads per process          (8)
                         / HOSTTHIS_UPLOAD_PER_KEY          concurrent uploads per key per process  (4)
                         / HOSTTHIS_UPLOAD_WAIT             max wait for an upload slot              (30s)
                         / HOSTTHIS_SSH_IDLE_TIMEOUT        close a silent SSH connection after      (5m)
                         / HOSTTHIS_SSH_MAX_SESSION         longest an SSH connection may last       (2h)

# CDN / cache purger
                         / HOSTTHIS_CACHE_BACKEND           noop | worker (the Worker's purge queue) (noop)
                         / HOSTTHIS_CACHE_SKIP_OWNERS       owners whose writes purge nothing        (unset)

# Admission and screening
                         / HOSTTHIS_SSH_ALLOW               keys/CIDRs a private instance admits    (unset: public)
                         / HOSTTHIS_SCREEN_URL              pre-publish screening service base URL  (unset: off)
                         / HOSTTHIS_SCREEN_TOKEN            bearer token for the screening service  (unset)
                         / HOSTTHIS_SCREEN_EXEMPT           key fingerprints that skip screening     (unset)
```

The runtime container reads the same env vars. The operator supplies
a docker-compose (or equivalent) file out of band; this repo ships no
sample production compose.

The Worker reads its own variables (wrangler `vars` and secrets, or the
runtime's equivalent), separate from `hostthisd`'s:

```
HOSTTHIS_APEX_DOMAIN   public apex; turns on the public/internal host split     (unset: off)
HOSTTHIS_WORKER_TOKEN   bearer token for the internal routes; required with an apex   (unset)
HOSTTHIS_URL_MODE      path also serves /p/<slug> on the apex host (dev only)   (subdomain)
HOSTTHIS_SLUG_HOST_SUFFIX  what follows the slug in an app's host           (.<apex>)
HOSTTHIS_APEX_ALIASES  comma-separated hosts answered exactly as the apex       (unset)
HOSTTHIS_SITE_NAMES    <name>=<slug>,... fixed app hosts <name><suffix>          (unset)
ASSETS                 static assets binding for /_hostthis/; absent serves them from PAYLOADS
HOSTTHIS_EDGE_CACHE_TTL_S      edge TTL of cached read responses; 0 is off      (0)
HOSTTHIS_EDGE_CACHE_MAX_BYTES  largest read response the edge cache stores      (8388608)
HOSTTHIS_BLOB_CACHE_MAX_BYTES  largest decoded payload cached; 0 is off         (0)
HOSTTHIS_WATCHER_TOKEN         the abuse watcher's token, /watcher/* only        (unset)
HOSTTHIS_WORKER_TOKEN_NEXT     a second full token, accepted during a rotation    (unset)
HOSTTHIS_READ_TOKEN_NEXT       likewise for the read token                        (unset)
HOSTTHIS_ADMIN_TOKEN_NEXT      likewise for the admin token                       (unset)
HOSTTHIS_WATCHER_TOKEN_NEXT    likewise for the watcher token                     (unset)
HOSTTHIS_INTERNAL_HOSTS        the only hosts the internal router answers on      (unset: any non-public host)
HOSTTHIS_INTERNAL_ALLOW        addresses and CIDRs the full token is accepted from (unset: any)
HOSTTHIS_READ_TOKEN            read-only token for operator tools                (unset)
HOSTTHIS_ROOMS_ALLOW           addresses and CIDRs a private rooms API serves     (unset: public)
HOSTTHIS_ROOMS_TOKEN           token that opens a private rooms API               (unset)
HOSTTHIS_ROOM_DENY             room value rules (JSON)                           (unset)
HOSTTHIS_CLIENT_IP_SOURCE      cf-connecting-ip | xff-rightmost                  (unset: one bucket)
HOSTTHIS_ADMIN_TOKEN           abuse-admin token for operator tools              (unset)
HOSTTHIS_PROTECTED_OWNERS      owners the watcher may not act on, and owners
                               the default room rules skip                       (unset)
HOSTTHIS_DEFAULT_ROOM_RULES    on: small-text rules for other apps' rooms        (off)
HOSTTHIS_CF_PURGE_TOKEN        cache-purge token of the purge queue              (unset: no purge)
HOSTTHIS_CF_ZONE_ID            zone that token purges                            (unset)
HOSTTHIS_PURGE_BUDGET          purge calls: "<per min>/<burst>,<per min>/<burst>",
                               ordinary then urgent                              (3/15,1/5)
```

See "Public and internal hosts". A deployment runs the bundled Worker,
`worker/dist/index.js`: run `make bundle` before `wrangler deploy`.

### Process shutdown

`SIGINT` and `SIGTERM` start one bounded shutdown sequence. The HTTP listener
and private metrics drain concurrently with SSH.

SSH stops accepting new connections at the same time and receives at most 20
seconds for existing sessions. The server then force-closes every remaining SSH
connection. Session drain covers command handlers, not just sockets: a handler
whose connection was force-closed or lost may still be inside metadata work, so
both graceful shutdown and force close return only after every admitted handler
has finished. A handshake accepted before shutdown that completes afterward is
refused before its command dispatches. CDN purges still queued are sent last, since
the drain before them can still queue some. The whole sequence has a
35-second hard bound. Work still blocked at that point is left to the
documented startup recovery protocols (a purge still queued
is dropped, bounded by the edge TTL). The 20-second and 35-second limits are
product constants, not operator knobs.

### What's hardcoded

Everything not in the table above is a product opinion, not a knob: the
per-paste cap (10 MiB compressed), the per-identity quota (1 GiB
compressed), the raw-input fast-fail (100 MiB, prevents unbounded reads),
blob compression (zstd level 3, all blobs), the sandbox headers
(X-Frame-Options, Referrer-Policy, Permissions-Policy), and the slug
alphabet (`abcdefghijkmnpqrstuvwxyz23456789`). There is no service-wide
total-bytes cap; space returns as owners delete content. Per-IP rate
limiting on top of the Sybil gate is a reverse-proxy concern.

---

## Logs and events

### 5xx observability on the read surface

Every 5xx returned by the paste/site read path (a metadata read failure,
a blob read failure, an unsupported stored kind) logs one warn-level line
carrying the slug and the underlying error before the generic
"internal error" body is written. The response carries that text and
`Cache-Control: no-store` and nothing else from the content response it
replaced: no `ETag`, `Last-Modified`, cacheable `Cache-Control` or sandbox
headers, whether the failure came before or after they were chosen, so no
cache stores the error or revalidates it against the content. The body stays
generic (no internal detail leaks to clients), but the operator can always
attribute a read 500 from the logs - a read canary failure with no matching
log line means the request never reached this process. The line names the
slug and, on the Worker, the client's address (`addr=`); no headers and no
payload are logged.

### Activity events

Optional, and off unless the Worker has an Analytics Engine dataset bound as
`ACTIVITY`. The Worker then writes one data point per event, for counting
active publishing keys and usage without keeping who did what:

| event | written when | index | blobs |
| --- | --- | --- | --- |
| `active` | with every `publish` that has an owner | owner hash | `hostthis`, `active`, empty |
| `publish` | a paste or site first turns ready, or a new version of one is published | owner hash, then `:publish` | `hostthis`, `publish`, `paste` or `site` |
| `publish` | a room is created for the first time | `-:publish` | `hostthis`, `publish`, `room` |
| `page_read` | the Worker answers a page view on a public host | `-:page_read` | `hostthis`, `page_read`, empty |

Every point carries one double, `1`. The dataset samples per index value, so
only `active`, which is counted by distinct owners, has the bare owner hash as
its index; every other event appends its name, and a burst of one event
cannot sample another away. A directory upload (a site or a
knowledge base) is a `site`; every other kind is a `paste`. A replayed create
or a repeated status change writes nothing.

The owner hash is the first 16 hex characters of HMAC-SHA256 keyed by the
`ACTIVITY_SALT` secret over `hostthis:` followed by the owner identity. The
identity itself, a slug, a room id, a path and a client address are never
written. Without the salt no owner event is written; events with no actor
still are. A room's creator is a visitor with no key, so that event has no
actor and writes no `active`.

A page view is a GET by a browser that the Worker answered with a paste's
HTML (200), or revalidated on a navigation (304). Status pages, subresources,
HEAD requests, a request with no User-Agent and one naming an automated client
are not counted. Only reads the Worker answers directly are counted: a
forwarded read is not.

Test traffic writes nothing. A read that carries `X-Activity-Skip: 1` is not
counted; the header is no secret, it only hides the caller's own reads. A
publish arrives over SSH and can carry no header, so
`HOSTTHIS_ACTIVITY_SKIP_OWNERS` lists, comma separated, the owner identities
(`key:SHA256:...`) whose publishes write no event: the keys a deploy check
publishes with. `scripts/smoke.sh` sends the header on every read.

A write is never awaited and its failure is dropped, so an event can be lost
and none can fail or delay the request it describes.

### Abuse log on the Worker's public surface

The Worker logs one JSON line per abuse event on the rooms surface, and
nothing for normal traffic: `{"event","route","status","subnet","country","asn"}`
via `console.log`. The events are a created room (201 on the collection), a
rate or connection limit (429), a capacity refusal (507), an authentication or
origin refusal (401, 403) and an oversize write (413). `route` is the room
route kind (`collection`, `ws`, `push`, ...), never a path, so no slug, room id
or key reaches the line.

The line names the client twice: `addr` is its address in canonical text
(an IPv4-mapped IPv6 address reads as IPv4, and an address that does not
parse is `unknown`), and `subnet` is the IPv4 /24 or IPv6 /40 that address
groups under (`203.0.113.0/24`, `2001:db8:ab00::/40`), so lines from one
network can be found together. Headers and bodies are not parameters of the
logging function, so a caller cannot add them. `country` and `asn` are the
edge's classification of a direct request (null on a forwarded one).

### Abuse log on hostthisd

`hostthisd` logs the same events for its SSH surface, and nothing for normal
traffic: one `abuse` record carrying `event`, `route`, `status`, `addr` and
`subnet`, with no `country` or `asn` (see "Log format on hostthisd"). The subnet grouping is the Worker's (IPv4 /24, IPv6 /40,
IPv4-mapped IPv6 as IPv4, `unknown` for anything that does not parse), held to
the same vectors (`testdata/abuse-subnet-vectors.json`). The events are an SSH
key seen for the first time on its subnet (`created`, status 0, only when the
fresh-key cap is wired; a transport-failure replay can read a fresh key as
known and skip the line), a session refused by the fresh-key cap or by the
same-identity create gate, an upload refused by screening, and an
authentication refusal (a session refused by the allow-list or the
denylist, or without a usable key). `route` is `ssh`, and `status` is the SSH
exit code.

### Log format on hostthisd

`hostthisd` writes its log to stderr through `log/slog`, one record per line,
with `time` (UTC), `level`, `msg` and the record's own fields. The default is
`key=value` text; `HOSTTHIS_LOG_FORMAT=json` writes one JSON object per line,
and any other value but `text` or unset refuses to start. `WARN` is a degraded
or failed step the process carries on from, a refusal while the screening
service is unavailable included. `ERROR` is an SSH session that failed on an
internal error, a server or shutdown failure, or a refusal to start.

Boot logs `hostthisd starting` with a `version` field: the release tag the
image was built from, `dev` for any other build. The image is built only from
a tag whose commit is on `main` and passed CI there.

### Command log on the SSH surface

Every SSH session logs one `ssh: command` record when it ends: the verb, the slug it targets
(`-` for none), its outcome, and its duration, followed by who ran it and
from where: `key` (the first 16 hex digits of the SHA-256 of the identity,
the short owner hash the operator tools and the audit log use, or `-` for a
session that authenticated without a key), `auth` (`publickey`, `password`
or `keyboard-interactive`), `addr` (the client's address) and `subnet` (the
/24 or /48 the fresh-key limit counts it under). The verb is the registry name
(`upload` for the implicit upload, `update` for the bare-slug shortcut,
`unknown` otherwise) and the slug is logged only when the argument parses as
one, so no free-form client input reaches the log: no names, labels, flags,
payload, or key material beyond that hash. These lines are kept as long as
the deployment keeps its logs.
