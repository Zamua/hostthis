# The read surface

Part of the [hostthis spec](../SPEC.md).

## Apex landing page

`https://<apex>/` serves a single static HTML page styled as a
roff(1)-shaped manpage. Its job: explain what to type to get a URL,
in 10 seconds. Not a marketing page, not a dashboard, not interactive.

The bytes shipped on the public instance live in
[`web/landing.html`](../../web/landing.html); the binary loads them at
startup (`HOSTTHIS_LANDING` path) and a reverse proxy in front can
serve the same bytes directly for efficiency. Single file, no JS,
no external assets. Its style is `web/manpage.css`, the look the tab page
shares, copied inline by `make styles` (a test fails while they differ). It
is a template, so a deployment never advertises a domain, scheme or URL shape
it does not serve: `{{APEX}}` stands wherever a hostname appears,
`{{SCHEME}}` before each URL on the apex, and `{{PASTE_URL}}` for a paste's
URL with `<slug>` as its slug, in the deployment's URL mode
(`<scheme>://<slug><suffix>`, or `<scheme>://<apex>/p/<slug>` in path mode),
the same rule hostthisd prints URLs by. `hostthisd -render-pages DIR`
writes the filled-in pages and the agent notes (`index.html`, `apps.html`,
`llms.txt`) to a
directory and exits, for a front that serves them as static files.

The landing page is about pastes and sites. What a hosted page can use at its
own URL (rooms, WebSockets, WebRTC, push), who can read a room, and a worked
example are on a second page, `https://<apex>/apps.html` (also `/apps`)
([`web/apps.html`](../../web/apps.html), a template filled in the same way, with
the same text in [`APPS.md`](../APPS.md)). The landing page, the README and
`llms.txt` each link to it once.

The pages and the agent notes carry a strict policy of their own, since they
are the operator's copy rather than uploaded content:
`Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline';
base-uri 'none'; form-action 'none'; frame-ancestors 'none'`,
`X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and
`Referrer-Policy: strict-origin-when-cross-origin`. A front serving the
rendered files should send the same.

### Notes for agents

`https://<apex>/llms.txt`, and the same bytes at `/AGENTS.md`, is a Markdown
note in the llms.txt shape for AI agents: what hostthis is, how to use it, and
its acceptable-use terms (personal and commercial content are welcome, a tip or
donation link included; no page that takes payment or personal data from its
visitors through a working checkout or a form, no search-ranking link
placement, nothing illegal, deceptive or harmful). It is `web/llms.txt` beside the landing page, filled in the
same way, served `text/markdown; charset=utf-8` with the landing page's cache
lifetime, on the apex and every host that is not a slug's. The landing page
points to it for agents that read raw HTML (`<link rel="alternate"
type="text/markdown">`, `<link rel="help">`, and a visually hidden,
`aria-hidden` line), so it shows neither on screen nor to a screen reader. The
SSH banner, `help`, upload answers and refusals do not mention it.

## Edge caching

hostthis has two scaling cliffs that a CDN solves:

- *Egress bandwidth*: a 10 MiB paste served at 100 req/s = ~2.5 PB/month.
  Origin egress is finite; one viral paste could exhaust an allowance
  in days. A CDN that stores responses absorbs nearly all of it: it
  revalidates with the origin, and an unchanged response's 304 carries
  no body.
- *Render CPU*: a markdown GET no longer renders on the server - it
  streams the raw bytes or the fixed shell, and the browser runs marked
  + DOMPurify. So a hot URL no longer pegs a server CPU core; the CDN
  still absorbs the egress for the raw bytes and the shell.

### Cache-Control posture

Every response that serves a paste's or site's content sets the following
(a site file under a declared prefix differs, see "Immutable paths"):

```
Cache-Control: public, no-cache
ETag: "<validator>"
Last-Modified: <RFC1123 from the paste's updatedAt>
```

That covers an HTML paste, a render shell, `?raw` bytes, a site or knowledge
base file, a knowledge base's shell and its `?files=1` list. The validator is
the served file's object key for stored bytes (a key never names different
bytes), the shell version for a shell page (with a digest of its title when
it has one, so a version with another title revalidates to the new page),
and `files-<upload id>` for a file list.

`no-cache` lets a browser or shared cache store the response but makes it
revalidate before every reuse, so a reader always sees the version the slug
serves now: a reload after an update, pin, unpin or delete shows the change,
and a reload of an unchanged paste costs a bodiless 304. A `max-age` window
would let a browser show its own stored copy, without asking, for the length
of the window after an update; for a site it would keep serving cached js and
css sub-resources after a redeploy until each expired.

A request whose `If-None-Match` lists the ETag (or is `*`), or that has no
`If-None-Match` and an `If-Modified-Since` at or after `updatedAt` (to the
second), is answered 304 before any payload byte is read. A present
`If-None-Match` decides alone (RFC 9110 section 13.2.2): one listing only other
tags gets the full response whatever its `If-Modified-Since`. An empty header
counts as absent. The failed page is `no-store` (see "Paste creation
and status").

A site file's name is never taken as proof that its bytes are fixed: a name
that looks content-hashed can carry different bytes after a redeploy, and a
browser's stored copy cannot be recalled. Only the owner can declare it (see
"Immutable paths").

The versioned renderer assets under `/_hostthis/` are
`public, max-age=31536000, immutable`: their URLs carry the shell version.

The Worker's public surface can also keep whole responses in the edge's own
cache for a TTL, purged with the slug's host on every write (see "The public
surface"); browsers still revalidate every load.

Apex landing page is `Cache-Control: public, max-age=300` (5 min) so
content updates propagate quickly without becoming a no-cache origin
hammer.

The rooms API (`/api/rooms`, see "Rooms (app persistence)") is never
cacheable: every response it writes, success or error, carries
`Cache-Control: no-store`. A room key's value changes under one fixed URL,
so any stored copy is a stale one. Errors matter as much as successes: when
the origin says nothing, a CDN applies its own default and can hold a 404
for minutes, so a key read before it is written would keep answering 404
after the PUT that creates it.

#### The bare URL always serves the shell (no `Accept` negotiation)

A client-rendered kind (Markdown, Diff - any kind that ships a
client-render shell) is served at its **bare URL** (no `?raw` query) as a
*single representation*: the render shell, to **every** client - a browser,
`curl`, a link-unfurl bot, any `Accept`. The bare URL does **not** content-
negotiate. Raw bytes come only from the explicit `?raw=1` URL (over HTTP,
which the shell itself fetches) and from `ssh hostthis.dev get <slug>`
(over SSH). "`curl` gets the raw bytes at the bare URL" was never a
requirement - the intended model is that the bare URL serves what a browser
gets, and raw is an explicit opt-in.

Because the bare URL is one representation, it is safe to keep in a shared
cache: there is no per-`Accept` variant to mis-pin. A CDN keys its cache on the
URL, not on `Accept` (Cloudflare honors only `Vary: Accept-Encoding`, never
`Vary: Accept`), but whichever client primes a cache, every later client gets
the same shell. Like every content response it is `public, no-cache`, and a
shell change (a version bump in `web/shells/shells.json`) changes its ETag, so
it shows on the next revalidation after the deploy that ships it. The
Worker's edge cache keys every entry on the build, so a deploy that changes
shells takes effect there at once too (see "The public surface").

### Active invalidation: CachePurger interface

When the bytes served at a paste's URL change, the cached version at
the CDN edge (and in browsers) becomes stale. hostthis fires a purge
call so the next reader fetches fresh from origin.

Every write that changes what a slug serves fires a purge:
- `update` - content for the latest version changes.
- `delete` - URL should return 404, not the cached body. This covers a
  site or knowledge base deleted through the site-delete fallback as well
  as through the paste delete.
- `pin` - the served version changes (e.g. pinning v1 hides v2 again).
- `unpin` - when a pin was holding the URL on an older version,
  unpinning re-exposes the latest; without a purge, a cache that keeps
  responses for a TTL of its own holds the old pinned bytes.
- a site or knowledge base deploy to an existing slug (re-deploy in
  place) - every file of the slug may change, and the shape itself can
  (adding a root `index.html` turns a knowledge base into a site).

`rename` does NOT purge - the name is owner-only metadata, not part of
the public response. Same with `versions`/`list`/`whoami`/`get`. A new
upload or deploy mints a slug nothing has cached, so it does not purge
either.

**A write purges even when it reports failure.** A write can report an
error *after* it committed - a transport error that loses the cell's
answer, a transient storage error partway through a delete - and then the
URL serves the old state (or deleted content) from the edge until the
edge's own TTL ends. Since purging a slug that did not change is harmless
(the next reader simply re-fetches it), every purging write purges unless
its error proves nothing was touched.

"Nothing was touched" means the rejections raised before any write is
attempted: `ErrNotFound` from the ownership pre-check,
and the refusals of an update's body while it is staged
(`ErrRawTooLarge`, `ErrCompressedTooLarge`, an empty upload, a local
staging failure). Excluding them is not an optimisation - it is what stops
an unrelated caller from forcing purges on slugs they do not own: an
update stages its body before it checks ownership, so without the staging
refusals in the list, an empty or oversized update of any slug would spend
the CDN's finite purge budget on request.

The interface lives in the service layer; no production code - not even
the verb service that performs the mutation - knows which CDN is in
front, or that one is in front at all:

```go
type CachePurger interface {
    PurgePaste(slug domain.Slug) error   // the slug's content changed
    PurgeRemoved(slug domain.Slug) error // the slug no longer serves
}
```

`PurgeRemoved` is a delete's purge. Where purges queue it goes ahead of
every `PurgePaste`: a stale edge entry of a changed paste shows old
content, one of a deleted paste shows content its owner removed.

Invalidation is **transparent to the business logic.** The verb service
(`Manage`) performs the mutation and knows nothing about caching - it has
no `CachePurger` field and no purge calls. A thin `CacheInvalidating`
decorator wraps the verb service at the composition root
(`cmd/hostthisd`): it delegates every verb to the inner service and,
after an `Update` / `Delete` / `Pin` / `Unpin` that succeeded or may have
(see above), fires `PurgePaste(slug)`, or `PurgeRemoved(slug)` for a
`Delete`. A `SiteCacheInvalidating` decorator
does the same around the site deploy service for `DeployToSlug` and its
`Delete`, by the same rule. The mutation use-cases stay pure; cache
invalidation is a cross-cutting concern layered on by composition, not
woven into the domain logic. `rename` / `versions` / `list` / `whoami` / `get` /
`deleteVersion` are delegated without a purge - they don't change the
bytes served at the public URL (`deleteVersion` is refused outright when
the target is the currently-served version).

A purge never fails the underlying operation (the paste IS updated or
deleted on origin), and a write never waits for its purge.

**Exempt owners.** `HOSTTHIS_CACHE_SKIP_OWNERS` lists owner identities
(`key:SHA256:...`, comma separated) whose writes purge nothing. It is for
test traffic whose reads are all conditional, so nothing of theirs is ever
stored at the edge: `scripts/smoke.sh` reads that way, and a deployment that
lists the smoke key spends no purge budget on a smoke run. Do not list an
owner whose pastes anyone reads unconditionally.

Two implementations ship:

| Impl | When used | Behavior |
| --- | --- | --- |
| `noop` (default) | No CDN, or one that revalidates every request | No-op |
| `worker` | The Worker's edge cache, or a CDN, in front | Hands the slug to the Worker's purge queue |

The `worker` backend (`internal/cache.Queue`) POSTs slugs to the Worker's
`/purge/enqueue` with the Worker token, removals ahead of changes, at most
100 a call. It holds a purge only until the Worker has stored it: an enqueue
the Worker refuses or that fails is offered again, with backoff doubling
from 1 second to 30, until it is taken. At shutdown what is waiting is sent
within the process's shutdown bound (see "Process shutdown"); what is left
at the deadline is logged and dropped. That in-memory hop is the only place
a purge can be lost, and the edge TTL bounds it.

### Purge queue

Every edge-cache purge of a deployment goes through one queue, the `Purge`
cell (`worker/src/cells/purge.js`): `hostthisd`'s writes and an operator's
takedown through `/purge/enqueue` (`{"slugs": [...], "urgent": bool}`, at
most 100 slugs, answered `{configured, queued, sent}`), and the Worker's own
quarantine, release and ban paths directly. The purge API admits only a few calls a minute for a whole
account (5 a minute with a burst of 25 on the smallest plan), shared by
every deployment and tool that purges with it, so the queue's job is to
make that budget cover every purge without losing one.

- **Durable, and never dropped.** A queued slug is a row in the cell's
  storage. It stays until a purge call carrying it succeeds, however often
  the API refuses; a restart of `hostthisd` or of the Worker loses nothing
  the cell has acknowledged. The queue holds at most 5,000 slugs; past
  that an enqueue is refused with 507 `purge-queue-full` and the caller
  keeps it.
- **Batched by host.** One call names up to 100 hosts,
  `{"hosts": ["<slug>.<apex>", ...]}`, the API's limit, so a burst of
  changes costs one call. Calls are at least 1 second apart. Purging the
  host covers every cache key the slug answers at (the bare URL, `?raw=1`,
  `?files=1`, every site file) and everything the Worker stored under that
  host, so no list of variants has to stay in step with the shells. The
  queue purges hosts only: a path-mode deployment (dev) has no edge cache.
- **Paced under a budget of its own.** `HOSTTHIS_PURGE_BUDGET` is two token
  buckets, `<per minute>/<burst>,<per minute>/<burst>`: ordinary, then
  urgent (default `3/15,1/5`). A call is made only when a bucket can pay for
  it. Deployments that share an account each get their own budget, and the
  budgets must sum to less than the account's limit, so one deployment's
  traffic cannot starve another's.
- **Urgent first.** A purge is urgent when it follows a delete, a
  quarantine, a release, a ban or an unban. Urgent slugs fill a call before
  ordinary ones, oldest first within each, and the urgent bucket pays only
  for calls that carry an urgent slug: republishes can empty the ordinary
  bucket and a takedown still goes out at once.
- **Purged twice.** A read that started before a change can resolve with
  the old state and store it in the edge cache after the first purge went
  out. The Worker abandons any such store that ends more than 10 seconds
  after its read began, so each slug is purged again 15 seconds after its
  first purge went out. Second purges that fall due together share a call,
  and one with nothing else to ride with waits up to 3 seconds for company.
- **Refusals.** A 429 means the account's budget is spent, by this queue or
  by something else purging on the account: both buckets are emptied and
  the queue waits for the `Retry-After` the API names. Any other failure
  (a server error, a rejected credential, no answer within 10 seconds)
  waits 15 seconds. Nothing leaves the queue either way.

The bound this gives: with budget in hand, **a change is purged from the
edge within about a second, and whatever raced that purge within about 18
seconds more**. With the buckets empty, a purge waits for the next token:
at most a minute divided by the bucket's rate.

`GET /purge/status` (the read token suffices) answers
`{configured, writtenAt, pending, urgent, second, oldestAt}`: slugs whose
first purge has not gone out, how many of those are urgent, second purges
not yet out, and when the longest-waiting purge became due (ms since the
epoch, or null). A monitor alerts when `oldestAt` is older than its
threshold. The cell rewrites the answer to the payload bucket
(`internal/purge/<cell id>.json`) whenever the queue changes, and the route
serves that copy while it is under 5 minutes old, so polling costs no cell
request.

The purge credential lives only in the Worker (`HOSTTHIS_CF_PURGE_TOKEN`,
`HOSTTHIS_CF_ZONE_ID`); `hostthisd` holds none. It is narrowly scoped
(zone-level cache purge only), so its leak costs at worst purges of our own
cache. A deployment that names no credential queues nothing and answers an
enqueue `{"configured": false}`. An urgent one (a takedown, a ban or a
delete) then logs an error naming the slugs, which the edge keeps serving
until its TTL; `/purge/status` answers `configured: false` for a monitor to
alert on.

### Switching CDN providers

Replacing Cloudflare with Fastly / Bunny.net / a different provider is:

1. Teach the purge queue's one call (`Purge.call`) the provider's purge API,
   or add an `internal/cache/<provider>.go` implementing `CachePurger` and
   extend the `HOSTTHIS_CACHE_BACKEND` switch in `cmd/hostthisd/main.go`.
2. Set the queue's budget to the provider's rate limit.
3. Change nameservers / DNS at the registrar.
4. Reconfigure cache rules in the new provider's dashboard.

Total: ~100 lines of Go + dashboard work. The service layer is
unchanged; this is hexagonal-architecture portability in action.

### Apex must stay DNS-only when a CDN is in front

A subtle but critical setup detail: only the wildcard `*.<apex>` DNS
record is proxied through the CDN. The apex `<apex>` itself must remain
DNS-only (CF terminology: gray cloud) so the SSH listener on the origin
remains reachable. CDNs proxy HTTP/HTTPS only; they don't forward SSH.
The two surfaces don't overlap (ssh is always on apex, paste reads
are always on subdomains), so the split is clean.

---

## HTML sandboxing

**Origin isolation is the security boundary, not CSP.** Subdomain-per-paste
means each user-uploaded HTML lives on its own origin. Browsers enforce
the same-origin policy: cookies, storage, and JS from `abc12345.hostthis.dev`
cannot reach `xyz67890.hostthis.dev` or the apex. The apex `hostthis.dev`
never sets a `Domain=.hostthis.dev` cookie, so subdomain pastes cannot
read apex cookies either. This is the same model major user-content hosts
(codepen, jsfiddle, codesandbox, gh-pages) rely on.

Within a paste's own origin, the policy imposed is

```
default-src 'self' https: data: blob: 'unsafe-inline' 'unsafe-eval';
connect-src 'self' https: wss:; form-action 'self'
```

JS can do anything any same-origin script can do: load libraries from any
HTTPS CDN, fetch any HTTPS endpoint, open WSS sockets, render WebGL, talk to
APIs. What a page cannot do:

- load or connect over plain `http:` or `ws:`, which is how a hosted page
  probes the visitor's own machine, LAN or a cloud metadata address
  (`http://127.0.0.1`, `http://169.254.169.254`);
- submit a form to another origin, which is how a hosted page is turned into
  a cross-site request forgery or credential-harvesting relay against a third
  party.

A `srcdoc` iframe inherits the policy, so a page cannot nest its way around
it.

The policy rides every full response of stored bytes (an HTML paste, a site
or knowledge-base file, any `?raw` body) and never a 304: a cache applies a
304's headers to the response it stored, and a client-rendered shell's own,
stricter policy (`form-action 'none'`) must not be replaced by it.

Because a 304 cannot refresh them, those headers are folded into the
validator instead: a stored file's ETag is its object validator plus
`-p<8 hex>`, an FNV-1a hash of the policy text, a newline and the
`X-Robots-Tag` value. When the policy changes, every cached copy's validator stops
matching, so the next revalidation answers 200 with the new headers rather
than a 304 that would keep the old ones.

### Search engines

Pastes and sites are link-only: nothing lists them, and they are kept out of
search indexes. Every response that carries the framing headers (an HTML
paste, a render shell, `?raw` bytes, a site or knowledge base file, a file
list, a single-page fallback, the failed page) also carries
`X-Robots-Tag: noindex, nofollow`, on a 200 and a 304
alike. An uploaded page cannot turn it off: crawlers take the most
restrictive rule they see, whatever the page's own markup says. A bare 5xx
does not carry it.

There is no platform `robots.txt` on a paste host, by design. A crawler that
`robots.txt` turns away never fetches the page, so it never sees `noindex`,
and a URL it learned from a link can stay listed. Leaving crawling open is
what lets the header remove a page. A site that uploads its own `robots.txt`
is served it like any other file; the header applies whatever it says. The
apex landing page carries no such header and stays indexable.

The header binds only crawlers that honor it, and takes effect as each
recrawls.

Response headers on paste reads:

- `X-Frame-Options: DENY` - no embedding the paste in iframes elsewhere
  (clickjacking defense)
- `Referrer-Policy: no-referrer` - visiting a paste leaks nothing about
  who sent it
- `X-Robots-Tag: noindex, nofollow` - see "Search engines" above
- `X-Content-Type-Options: nosniff` - a stored file is the type its
  extension says and is never sniffed as anything else
- `Clear-Site-Data: "cache", "storage"` on the 404 for a slug with nothing
  to serve (never made, deleted or quarantined), on the slug's own origin
  only: a service worker an earlier upload registered would otherwise keep
  answering for a taken-down page. Path mode shares the apex, so it never
  sends it.
- `Content-Security-Policy` (https/wss only, forms same-origin) on stored
  bytes, as above
- `Permissions-Policy: camera=(self), microphone=(self), display-capture=(self), geolocation=(), usb=(), payment=()`
  on stored bytes and their 304s, so a page can capture for WebRTC (see
  "WebRTC (peer-to-peer data, audio and video)"), and
  `camera=(), microphone=(), geolocation=(), usb=(), payment=()` everywhere
  else; both deny the rest outright

### What this means for the visitor

A paste's HTML can:

- Load JS, CSS, fonts, images from any CDN
- Fetch any HTTPS API
- Render WebGL, Canvas, Web Audio, anything browsers support
- Open WebRTC connections to other visitors, and capture the camera,
  microphone or screen once the visitor accepts the browser's prompt
- Inline `<script>`, `<style>`, modules
- Run user-supplied JS that does anything that JS can do

A rendered markdown or diff page loads remote images too, so a linked image's
host sees each viewer's IP address and user agent (not the paste's URL,
under `Referrer-Policy: no-referrer`).

A paste's HTML cannot:

- Read cookies from `hostthis.dev` apex or other paste subdomains
- Touch the visitor's filesystem, camera, mic, or screen without the
  explicit prompt the browser shows, nor geolocation, USB or payment at
  all (Permissions-Policy denies those outright)
- Be embedded in another site's iframe (X-Frame-Options: DENY)
- Tell other sites where the visitor came from (Referrer-Policy)
- Submit a form to another origin, from the page or a `srcdoc` iframe
  (`form-action 'self'`)
- Load or connect to anything over plain `http:` or `ws:`, including the
  visitor's localhost and LAN (WebRTC's ICE checks are the browser's own,
  outside CSP, and reach only peers that answer them)

Treat any URL on hostthis.dev as untrusted user content - same as you'd
treat a codepen, a gist, or a github.io page.

### Markdown and diff rendering

Markdown and diff pastes render in the visitor's browser. A read returns
a fixed, content-independent HTML shell that loads a vendored client-side
renderer served from `/_hostthis/...` (no runtime CDN): `marked` plus
`DOMPurify` for Markdown, `diff2html` plus `highlight.js` for diffs. A
fenced block that names a language `highlight.js` knows is syntax-highlighted
in Markdown too; the markdown shell loads that library (about 42 KB
compressed, plus a theme) **only when the document has such a fence**. The
shell fetches the raw bytes via `?raw` and renders them; the server never
renders on the read path and streams those bytes with `io.Copy`, so its
memory stays constant regardless of paste size. DOMPurify strips event
handlers, `javascript:` URLs and dangerous tags, so uploaded Markdown
cannot execute JS even though uploaded HTML can. Both shells run under the
same `Content-Security-Policy` (`script-src 'self'`, `connect-src 'self'`,
no inline script). The diff view defaults to line-by-line with a
side-by-side toggle persisted in `localStorage`, is syntax-highlighted,
and follows `prefers-color-scheme`.
