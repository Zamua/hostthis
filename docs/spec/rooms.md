# Rooms, relay, WebRTC and push

Part of the [hostthis spec](../SPEC.md).

## Rooms (app persistence)

Static sites can SHIP, but a static site has no backend: it can render,
not remember. **Rooms** add the missing piece - a small persistence tier
so a deployed static-site app can store and load state without an account
system and without any server-side app code: a per-app KV store fronted
by a thin HTTP layer over the metadata backend, in its no-auth,
capability-based form (the auth tier is under "Future directions").

The deliberately-scoped commitment for this tier is **a key-value store keyed
by an unguessable room UUID, with strict per-room isolation, plus a generic
same-room WebSocket relay under the deployed app's own origin.** No accounts,
JWTs, or server-side app functions ship with it. This is enough to build a
collaborative app with no signup: a when2meet, shared list, poll, or retro board.

### The model: an app, a room, a namespace

Three nouns, in a strict containment hierarchy:

- An **app** is a deployed static site (the "Static site archives"
  feature above) or a paste. It is identified by its **slug** - the same
  8-char slug the site/paste is served at - so `<slug>.hostthis.dev` is
  both where the app's files live and where its rooms API is served. An
  app's identity is that slug; there is no second registration step. There
  IS, however, an existence requirement: the slug must name a live (non
  site or paste. `POST /api/rooms` against a slug that names no
  live app is a **404**, so rooms can only ever be created under a slug an
  operator-facing upload actually provisioned. This ties the per-app
  caps (creation rate limit + aggregate byte cap) to a finite, provisioned
  set of apps: an attacker cannot rotate through the ~10^12 well-formed
  slug space to mint a fresh per-app budget under each one, because almost
  all of those slugs name nothing. The read/write verbs do NOT repeat this
  check - a room only exists under a slug that passed it at creation time,
  and the per-room UUID is the access capability from there on.
- A **room** is a `(app, UUIDv4, KV namespace)` triple created under an
  app. The UUIDv4 is minted server-side on creation and is the room's
  **capability**: holding it grants full read / write / delete to that
  room's data, and nothing else grants it. UUIDv4 is 122 bits of
  randomness, computationally infeasible to guess, so a room is private to
  whoever has the link - exactly the same "the identifier IS the secret"
  property the 8-char paste slug already relies on, scaled up to a UUID
  because room URLs are shared more widely and held longer than a paste
  link.
- A **namespace** is the room's flat key-value space. A value is a small
  opaque blob (JSON or bytes the app chose); a key is an app-chosen
  string. hostthis never parses the value - it is app STATE, stored and
  returned verbatim.

There is no login, no password, no per-user account anywhere in this
tier. The UUID grants full access. The host may invite players as described below.

**Collaborative on refresh.** Because a room is one shared namespace keyed
by `(app, room-uuid)` and every participant addresses that same namespace,
two participants who hold the same room link see each other's writes on
their next read: A writes a value, B scans the room (its "join") and
observes it, B writes back, and A sees that on its next scan. This is the
consistency model the KV verbs ship - request/response KV, so the
propagation is "on the next read," not pushed by the KV path itself. An
app that wants near-real-time either re-scans on an interval OR opens the
room's WebSocket relay (see "Real-time room relay (WebSocket)" below),
which pushes one participant's message to the others live. The names
participants attach to their writes are cosmetic
attribution, not access control (see "In-room identity" below): any holder
of the UUID can write under any key.

### Strict room isolation (the security property)

Every value is namespaced by the triple `(app-slug, room-uuid, key)`. The
isolation guarantees that fall out of that key shape:

- **Cross-room**: one room's UUID can never read or write another room's
  data, even within the same app. The UUID is part of the key, so a
  request carrying room A's UUID can only ever address keys under room A.
- **Cross-app**: one app's rooms are separate from another app's. The app
  slug is the outermost key segment, so even an identical room-UUID-shaped
  string under a different app addresses a different keyspace. (Room UUIDs
  are unique in practice, but the app segment makes the isolation
  structural, not probabilistic.)
- **Existence is not leaked on the per-key path**: a *per-key* request
  (`GET`/`PUT`/`DELETE /api/rooms/<uuid>/<key>`) to a
  well-formed-but-nonexistent room UUID returns **404**, the same shape as
  a request for a missing key in a real room, so a per-key probe cannot
  distinguish "no such room" from "no such key in this room." This mirrors
  the paste / site rule where a cross-owner read surfaces as not-found
  rather than forbidden. The *whole-room scan* (`GET /api/rooms/<uuid>`)
  does draw a 200-vs-404 line: an existing-but-empty room scans to `200 {}`
  while a nonexistent room scans to `404`. That distinction is an
  intentional existence signal scoped to a party who *already holds* the
  122-bit UUID - it is not a probing oracle, since guessing a live UUID is
  computationally infeasible and the per-key path (the only surface a
  brute-force scan would hammer) never leaks the distinction. A holder of a
  real UUID learning "this room exists but is empty" reveals nothing they
  could not already write into existence.

The UUID is the storage capability. Hosts opting into full room invites
allow a short, guessable code to disclose it while the invite is active.

### In-room identity is the APP's concern, not hostthis's

hostthis does **not** authenticate participants in a room. There is no
notion of "user A" versus "user B" at the storage layer - only "whoever
holds the room UUID." If an app wants participant names (a when2meet needs
to label availability by person; a retro board needs to attribute cards),
the app stores those names AS room data: a `participants` key, or
per-participant keys like `participant/<browser-id>`. The browser
generates or types the name, keeps it in `localStorage`, and writes it
into the room like any other value.

This is **cosmetic attribution, not access control**. Anyone with the room
UUID can write under any participant key, so the names are a display
convenience, not an identity boundary. That is the correct trade for this
tier: the room UUID is the access boundary, and finer-grained per-user
access control (one participant cannot overwrite another's record) is the
job of the LATER auth tier (see "Scope fence"), which adds verifiable
end-user identity on top. Until then, a room is a shared space where the
link is the key, exactly like a shared Google Doc link.

### The HTTP API

Rooms are served by the same HTTP surface that serves pastes and sites,
under the app's own subdomain (`<app-slug>.hostthis.dev`), at the
reserved `/api/rooms` path prefix. Because the app and its API share an
origin, the app's own JavaScript can call the API with same-origin fetch
and no CORS dance. The `/api/` prefix is carved out of the site's path
space: a site's manifest lookup never serves a file at `/api/rooms/...`,
so the API path and the static-file path do not collide. (In dev path
mode the same routes live under `<apex>/p/<app-slug>/api/rooms/...`.)

The Worker's public router answers these routes once the Worker has
`HOSTTHIS_APEX_DOMAIN` set (see "Public and internal hosts"). It takes the app
from the host (or the path-mode prefix) and normally the room from the parsed UUID.
Invite management accepts the host UUID in JSON. Players use a code or ticket.

```
POST   /api/rooms                  mint a UUIDv4, create the room, return { "id": "<uuid>" }
GET    /api/rooms/<uuid>           list/scan every key+value pair in the room (load full state on join)
GET    /api/rooms/<uuid>/<key>     read one value (404 if absent)
PUT    /api/rooms/<uuid>/<key>     write one value (request body is the value)
DELETE /api/rooms/<uuid>/<key>     delete one value
```

Behavior, endpoint by endpoint:

- **POST /api/rooms** generates a fresh UUIDv4, creates an empty room
  under the requesting app slug, and returns `{"id": "<uuid>"}` (HTTP
  201). The app stores that id (in the URL hash, in `localStorage`, in a
  share link) and uses it for every subsequent call. Creation is subject
  to the room-creation rate limit (see "Quota and abuse"). An id whose Room
  cell already holds a room is never handed out, since its holder would share
  that room: creation mints another, up to five ids, and then fails 500.
- **GET /api/rooms/<uuid>** scans and returns every key+value pair in the
  room as a single JSON object, so an app loads the full room state in one
  request on join. Each value is embedded as raw JSON when the stored bytes
  parse as JSON - so a value the app PUT as a JSON object comes back as a
  NESTED object, not a JSON-string of escaped text - and as a JSON string of
  the verbatim bytes otherwise. Keys are listed in the order of their UTF-8
  bytes. (The WebSocket `snapshot` and `put` frames carry each value byte for
  byte as this GET does; the single-key GET below instead returns the raw
  bytes.) A well-formed UUID that names no room returns **404**, on both
  servers also when the room goes away while the request is reading it.
- **GET /api/rooms/<uuid>/<key>** returns the stored value verbatim with a
  conservative content type (`application/octet-stream` unless the app
  stored a recognizable JSON value, which is served `application/json`). A
  missing key returns **404**; a missing room returns the same **404**.
- **PUT /api/rooms/<uuid>/<key>** writes the request body as the value for
  `<key>`, creating or overwriting. Subject to the per-room data cap (see
  "Quota and abuse"); a write that would push the room over the cap is
  rejected (HTTP 413) and the prior value is left intact. A successful
  write moves the room's `UpdatedAt`.
- **DELETE /api/rooms/<uuid>/<key>** removes the value. Idempotent:
  deleting an absent key is a success (the post-condition - "the key is
  gone" - holds either way). A delete also moves `UpdatedAt`,
  since it is a write to the room.

A malformed UUID (not a parseable UUIDv4) is a **400**, distinct from the
**404** a well-formed-but-nonexistent room gets: a 400 says "this is not a
room id at all," a 404 says "no room here," and neither confirms the
existence of any specific room.

The remaining rules, shared by every route above:

- A key is the rest of the decoded path after the UUID: 1 to 256 bytes of
  UTF-8, and never `ws`, `push` or anything under `push/`, which are the relay
  and push routes. A key over 256 bytes is a **400**, and so is one whose
  decoded bytes are not UTF-8 (`%FF`, a truncated or overlong sequence, an
  encoded surrogate), on GET, PUT and DELETE alike, before any storage call:
  such bytes have no single text form, so a key written under one could not
  be read back under the same one.
- Every error under `/api/rooms`, and on `/api/push/key`, is a JSON object
  `{"error": "<message>"}` (`application/json; charset=utf-8`, `X-Content-Type-Options:
  nosniff`), whatever the status; the message is for a human and may be
  reworded, so a client branches on the status. The 404 for a missing app,
  room or key is `{"error": "not found"}`. A request the public router refuses
  before it reaches the rooms (a host that is no app, a malformed escape) gets
  the router's plain-text answer.
- A route answers only its listed methods; any other method is a **405** with
  an `Allow` header naming them.
- A PUT body is read to at most 256 KiB plus one byte, so an oversized body
  reaches the per-room cap and is refused **413** there. Push bodies are read
  to at most 64 KiB.
- A refused creation is **429** with `Retry-After: 3600`; the per-room cap is
  **413**; the per-app aggregate is **507**.
- "Parses as JSON" means Go's `json.Valid`: nesting at most 10000 deep, a
  byte-order mark is not whitespace, and bytes that are not UTF-8 are allowed
  inside a string. Every surface that embeds a value, the whole-room GET and
  the WebSocket frames, emits only UTF-8: each byte of an invalid UTF-8
  sequence becomes one U+FFFD, as Go decodes it, whether the value is embedded
  as JSON or becomes a JSON string, so no client decoder (whose replacement
  rules differ) ever sees the raw bytes. Only the single-key GET returns the
  stored bytes as they are.
- The text a value is encoded to is computed when it is written and stored
  with it. The whole-room GET, the `snapshot` frame and the `put` frame all
  carry that stored text byte for byte, in every mode, off mode included: no
  reader parses and re-serializes it, so `1e400`, `-0`,
  `12345678901234567890`, `1.50`, whitespace and the order of an object's
  names reach every client exactly as the value holds them. Text stored by an
  earlier writer keeps its own spelling. A value stored without text, or with text that is not JSON, is
  encoded from its bytes by the rule above wherever it is read. The
  `snapshot` frame's `state` is the whole-room GET object, byte for byte.
- Every response under `/api/rooms` carries `Cache-Control: no-store`, errors
  included, since values change under fixed URLs and a CDN caches an
  undirected 404 by its own default. So does every `/api/push/key`
  response, its 404 and 405 included.

### Storage: a room-namespaced KV over the metadata backend

Room data is small JSON/bytes blobs - app STATE, not files - so it lives
in the **metadata backend** hostthis already runs (the Worker's cells), NOT
in the BlobStore. The BlobStore holds the larger file bytes of pastes and
sites; room values are small,
mutable, and per-room, so they belong with the metadata. Large blobs are
explicitly out of scope for rooms - an app that needs to host files uses
the archive/site feature, not a room value.

Every address includes `(app_slug, room_id)`, so cross-app isolation is
structural rather than a filter. The Room cell stores one whole Room document
and coordinates app-wide allocations through the app's Paste cell. Pure `Room`
and `RoomKV` domain types in `internal/domain` keep the identifier, cap and
wire rules the SSH side shares (see "Owner room deletion").

The slug-must-name-a-live-app **existence requirement** is enforced by the
public router (it asks the app's Paste cell, whose read-only `exists` op
reports whether a row is present), NOT inside the Room cell: room creation
404s a slug that names no live site or paste.

The Worker's public router reaches the cell ops through its bindings:
`exists`, `roomcounts` and `pushkey` on the app's Paste cell, and on the
Room cell (`<slug>|<uuid>`) `create`, `meta`, `scan`, `get`, `put`, `del`,
the push ops and the join; `scan` answers each value's stored text beside its
bytes. It computes the value's wire encoding itself and sends it with each
PUT, and the Room cell stores it with the value.

### Quota and abuse

A writable, no-auth, public API needs the abuse surface bounded as
deliberately as the paste upload path is. Four controls, each with a
concrete default flagged as a starting point (tunable as real usage
informs them):

- **Room-creation rate limit.** `POST /api/rooms` is gated per source IP
  AND per app: **default 60 rooms per IP per hour** and **default 300
  rooms per app per hour**, so a script cannot spam rooms into existence.
  The per-IP gate reuses the subnet-derivation the SSH Sybil gate already
  computes (`/24` for IPv4, `/48` for IPv6); the per-app gate bounds a
  single popular app's blast radius. Over the limit returns **429** with a
  `Retry-After`. (The HTTP read/write verbs - GET / PUT / DELETE on an
  existing room - are NOT room-creation and ride the per-room data cap
  below rather than this gate; a reverse-proxy per-IP request limit is the
  right layer for raw request-rate abuse, the same division of labor the
  paste threat model already documents.)

  **Trusted source-IP derivation.** The per-IP bucket is never derived from
  a header the client controls. Trusting one by default is a rate-limit
  bypass: an attacker would set a fresh `X-Forwarded-For` per `POST` and land
  in a new per-IP bucket each time. The Worker has no TCP peer address to
  read, so `HOSTTHIS_CLIENT_IP_SOURCE` names where the address comes from:
  `cf-connecting-ip` reads the `CF-Connecting-IP` header Cloudflare's edge
  sets (a client cannot forge it through the edge); `xff-rightmost` reads the
  **right-most** value of the `X-Forwarded-For` list, for a Worker behind a
  trusted proxy that appends it - the hop that proxy itself recorded, not the
  left-most value, which is fully attacker-controlled. The list is every
  `X-Forwarded-For` header line, in order, read as one, since a client may
  send lines of its own ahead of the proxy's; an empty right-most value names
  no address. Unset, or any other value, or no address found, puts every
  client in one bucket. A forwarded request (see "Public and internal hosts")
  takes the address from `X-Hostthis-Client-IP`, which only a token holder
  can send. An address that does not parse is the `unknown` bucket. The
  subnet strings are `a.b.c.0/24`, the canonical IPv6 text of the `/48`
  prefix plus `/48`, and an IPv4-mapped IPv6 address counts as IPv4.
- **Per-room data cap.** A single room cannot store unbounded data:
  **default 256 KiB total value bytes** and **default 256 keys** per room.
  A `PUT` that would push the room past either cap is rejected (**413**)
  and the prior state is unchanged. The cap is sized for app STATE
  (a poll's votes, a retro board's cards, a when2meet's availability grid)
  - generous for those, tight enough that a room cannot be turned into a
  free file host.
- **Per-app aggregate.** A popular app's rooms in aggregate are bounded by
  **default 48 MiB of room value bytes per app** (and the room-creation rate
  limit caps the growth rate). The ceiling is exact across sibling rooms and
  concurrent writes. A mutation that would exceed it returns **507** with its
  prior room state intact. A new room is also refused with 507 while the app is
  already at its ceiling, so a full app cannot accumulate empty room records.
  Deletes and smaller replacements commit first. Capacity release is attempted
  in the same turn and a durable alarm retries it, so success may be reported
  before a sibling observes the freed capacity. The coordinator may temporarily
  charge MORE than the committed room bytes while recovering an interrupted
  mutation, but it must never charge less. This is the room-tier analogue of
  the per-identity paste quota: one app cannot consume the whole service.
- **Rooms per app.** An app may hold at most **500 rooms**. Rooms never
  expire and the public API has no delete, so the count grows until the
  app's owner deletes rooms over SSH ("Owner room deletion") or the operator
  removes one ("Room removal"). The app cell counts each room it records for
  the first time, less removed rooms; an app older than the count starts
  from its rooms that hold bytes. A create past the
  limit is refused with the full-app **507**.
- **Default room rules.** With `HOSTTHIS_DEFAULT_ROOM_RULES=on` on the
  Worker, the rooms of every app whose owner is not in
  `HOSTTHIS_PROTECTED_OWNERS` hold only small text: a write is refused with
  **415** `room values must be small text/JSON; host files as a site (tar czf -
  dir | ssh hostthis.dev)` when the value is over **64 KiB**, is not valid
  UTF-8, starts with a common binary signature (PDF, GIF, PNG, ZIP, ELF, PE,
  RIFF, audio), or holds a run of more than **8 KiB** of base64-alphabet
  characters. Such an app's rooms are also held to **1 MiB** in aggregate in
  place of the per-app ceiling above. An app already past it keeps every
  value: reads and deletes work, a write that does not raise the app's total
  is allowed, and growth is refused with the full-app **507**. The Room cell
  applies the rules; it asks the app cell
  whether the owner is protected and keeps the answer for ten minutes.
- **Private rooms.** A private instance such as staging can close its rooms
  API: with `HOSTTHIS_ROOMS_ALLOW` (comma-separated CIDR prefixes) or
  `HOSTTHIS_ROOMS_TOKEN` set on the Worker, a request under `/api/rooms`
  (creation, reads, writes, push and the WebSocket) is served only when the
  client address, derived as for the rate limits, is in a listed prefix, or
  the request carries the token in `X-Hostthis-Rooms-Token`. Anything else is
  **403** `the rooms API is private on this instance`. Browsers cannot add a
  header to a WebSocket, so a browser client needs a listed network; scripts
  can use the token.
- **Room value rules.** `HOSTTHIS_ROOM_DENY` on the Worker is a JSON list of content rules a room write is checked against before it
  reaches the room: `{"rule", "pattern", "flags": "i", "message"}` matches
  the value read as UTF-8, `{"rule", "prefixHex", "message"}` its first
  bytes. A match answers **403** `room value refused: <message> (<rule>)`
  (the message defaults to `it matched a content rule`) and the room is
  untouched. The rules are deployment configuration, kept out of this
  repository; patterns are ECMAScript regular expressions. The Worker
  cannot refuse to start, so a list that does not parse is logged and no
  rules apply.
- **Room bytes count against the app owner's quota.** An app's room bytes
  (the per-app total above) are charged to the identity that owns the app's
  paste or site, inside the same 1 GiB `UserQuotaBytes` as its pastes and
  sites. A room mutation that grows the app's total is granted only when the
  owner's pastes, sites and every app's room bytes stay at or below the
  quota; otherwise it is refused **507** with its prior room state intact,
  the same answer as a full app. An upload that would push the owner past
  the quota is refused as today, room bytes included. Shrinking and deleting
  values are always granted. The per-app 64 MiB ceiling stays as a backstop
  under the owner quota. A deleted app's rooms stay charged to the app's last
  owner; a slug that never had an owner (rooms are only created under a live
  app, so only an operator reaches one) is bounded by the app ceiling alone.
  A deployment that sends no app ceiling (`appCap` 0)
  enforces neither. `whoami` reports room bytes inside `used_bytes` and on
  their own as `room_bytes`.
  Bytes that rooms held before this rule are charged to the owner as they
  stand, even past the quota (grandfathered): nothing is deleted or made
  read-only, but such an owner can neither grow a room nor upload until it
  is back under the quota.
- **No service-wide cap.** Rooms hold no blobs (a room value lives entirely
  in the metadata backend, not the `BlobStore`), so room data is bounded only
  by the per-room and per-app caps above. hostthis carries no service-wide
  byte cap for rooms or for the blob-holding kinds (pastes + sites). The
  per-app aggregate is therefore the structural bound on a room's growth, and
  a reverse-proxy per-IP rate limit remains the appropriate layer for raw
  request-rate abuse, exactly as for the paste path.

### Scope fence

This tier is **KV persistence plus a real-time relay**. The KV verbs
above are the durable surface; the WebSocket relay below adds live push
on top of the SAME room. Two things are still explicitly NOT in it, each
a later tier with its own design:

- **NO per-user auth / JWT / "Sign in with hostthis."** The room UUID IS
  the access capability; there are no accounts, no roles, no token
  verification in this tier. "End-user auth on rooms" under "Future
  directions" describes a richer end-user identity spectrum (capability token,
  browser keypair, JWT-verifying resource server with a turnkey-or-BYO
  issuer) that lets an app enforce `request.user == resource.owner`
  rules - that is a deliberately-separate LATER tier layered on top of
  this one, not a prerequisite for it. Rooms ship the no-auth, capability
  form first because it unlocks real apps with zero account machinery.
- **NO server-side app functions.** hostthis stores what the room writes;
  it never runs app logic. This is not a FaaS, and the data-integrity
  problem ("is this score real?") stays unsolvable client-side, exactly as
  the future-directions bullet notes - an app either accepts that
  (fine for a casual leaderboard or a shared list) or is not a fit.

Rooms are **additive**: they introduce no change to the paste or the
site/archive read-and-write behavior. A slug that owns a site keeps
serving its files; the `/api/rooms` prefix is the only new surface on that
subdomain. A live paste's slug is also a valid app to host rooms under (a
paste is an app per the "an app" definition above); a slug that names no
live site or paste names no app, so room creation under it is a 404.

### Optional game invites

See the [game integration examples](../GAME-INVITES.md).

No room is discoverable by code until a UUID holder asks. The app slug
selects the Paste cell. Its serialized mutations reserve one live code per
room and one room per code, using point reads. All routes use the existing
private-room gate, require a live app and room, and answer no-store.

- POST /api/rooms/invites with JSON `{"roomId":"<uuid>"}` returns 200
  `{"code":"MINT","expiresAt":"<UTC ISO timestamp>","access":"player"}`. Pick a random four-letter word from a curated list,
  falling back on collision to easy-to-read uppercase letters. Repeat calls return the same code and
  deadline. It expires after 15 minutes. DELETE on the same path with the
  same body closes admission immediately (204, idempotent). Reserve the
  code until 15 minutes after its original deadline even on early close.
- Only the host issuing an invite selects access. Omission defaults to
  `"player"`. Explicit `"room"` issues from the larger four-letter alphabet
  pool and returns `access:"room"`. Any other access value is invalid.
  A different mode on a live invite returns 409 until explicitly closed.
  For room access, redemption returns only `{"roomId":"<uuid>"}`, equivalent
  to sharing a link including full read, write, delete, ICE, relay and invite
  authority. Closing or expiry cannot revoke a disclosed UUID.
- POST /api/rooms/join accepts only the code field. For player access, a request with `{"code":"mint"}` ignores surrounding whitespace
  and ASCII case. Return 200 `{"ticket":"<opaque>","expiresAt":"<UTC ISO timestamp>"}`.
  Unknown, expired and closed codes give the same 404. Invalid input is
  400 and JSON bodies over 1024 bytes give 413.
- GET /api/rooms/player/ws uses the normal relay upgrade checks and two
  offered subprotocols, `hostthis-player` and the ticket. Select only the
  first. Missing, invalid, wrong-app or expired tickets give 404. A ticket
  admits reconnects for two hours from redemption. Closing or expiring
  an invite leaves tickets intact. Neither expiry kicks existing sockets.
  Tickets and invites are scoped to the app generation. Room deletion
  prevents further admission. Player credentials grant no HTTP room access.
- Per fixed UTC minute and app, limit joins to 60 per client subnet (stop after
  10 misses) and 120 overall, invite management to 30 and 240, and player handshakes
  to 60 and 600. Refuse excess attempts with 429 and Retry-After.
  Use the existing creation subnet rules. Malformed inputs cannot look up
  a code. Exhausted random allocation retries give 503.
  Ticket storage rotates over 121 minute buckets of at most 120 entries each.

The ticket never carries the UUID. The relay delivers the same full snapshot,
durable mirrors and untrusted peer messages as the UUID socket. Use only for
shared game data. Codes can be guessed. Never store host secrets in the
room or transmit them to players. The host must validate moves.

## Real-time room relay (WebSocket)

Rooms expose one generic same-origin WebSocket endpoint:

```text
GET (Upgrade: websocket) /api/rooms/<uuid>/ws
```

The app slug must name a live paste or site, and the UUID must name an existing
room. A malformed UUID is refused before upgrade; an unknown app or room is a
404. A request that is not a valid WebSocket upgrade gets, from the first of
these checks it fails: a 426 for a `Connection` header without the `Upgrade`
token, a 426 for an `Upgrade` header without the `websocket` token, a 405 for
a method other than GET, a 400 for a `Sec-WebSocket-Version` other than 13,
and a 400 for a `Sec-WebSocket-Key` that is missing, repeated, or not 16 bytes
of padded base64 (repeated header lines arrive joined by commas, so a key
holding a comma reads as repeated). Two cases are the runtime's. workerd hands
the Worker any request carrying `Upgrade: websocket` as a GET, whatever its
method, and fails a non-GET one with its own 500 once the Worker accepts it,
so a handshake sent with another method is a 500 rather than a 405. And
workerd upgrades only a request whose `Upgrade` is `websocket` alone, so the
Worker refuses one that lists other protocols beside it (`h2c, websocket`)
with a 426, after the method check. The origin is checked
before the upgrade: a missing `Origin`, one whose host equals the request's
host, and one whose host (port included, compared lowercase) matches
`<apex>` or the glob `*.<apex>` are allowed; any other origin, or one that
does not parse, is a 403. The existing UUID handshake retains full participant access.

### Cell-owned fan-out

The Worker's public router makes the checks above and then sends the Room cell
a new upgrade request, `/room/join?room=<slug>|<uuid>` with only
`Upgrade: websocket`, built from the host's slug and the parsed UUID. The
cell's answer is the client's answer: a 101 hands the client's socket to the
cell itself, with no proxy between them. The client's URL, query, headers and
body never reach the cell, so no request can name a cell op.

The Room cell is the only broadcast point. Exactly one cell owns one room, so
there is no pod mesh and no cross-stream ordering problem.

Two frame classes share the socket:

- **Durable mirror.** A successful HTTP room PUT or DELETE commits the Room
  document and dense sequence first. The cell then sends a JSON `put` or
  `delete` frame carrying that sequence to every connected socket. Output gating
  prevents a send from escaping before the local commit is durable. The send is
  not itself durable: a cell stop after commit can omit it. Clients reconnect for
  a fresh snapshot when they observe a sequence gap or resume from suspension.
- **Ephemeral relay.** A client-sent text or binary frame is copied
  byte-identically to every OTHER socket in that Room, never back to its sender,
  never to another room or app, and never to storage. Text objects whose `type`
  is `snapshot`, `put`, or `delete` are reserved for server control frames and
  close the sending socket (1008) rather than reaching peers. Durable changes
  continue to use the HTTP KV path so the byte caps and sequence exist in one
  place.

The Room cell's own liveness and admission rules (the ping frame, its frame
limit, its socket cap and stale eviction, below) hold while the Worker serves
the public surface, that is, has `HOSTTHIS_APEX_DOMAIN` set (see "Public and
internal hosts"). Without an apex the Worker is in off mode, serves no public
socket, and the cell relays every frame of an internal join to its peers: a
ping is an ordinary ephemeral frame, no frame size closes a socket, and every
join is accepted.

One client frame is reserved for liveness: the text frame `{"type":"ping"}`,
exactly those 15 bytes. The runtime answers it on the same socket with the text
frame `{"type":"pong"}` without waking the cell, and it never reaches a peer.
Any other spelling of a ping is an ordinary ephemeral frame.

A client-sent ephemeral frame may carry at most 32 KiB, bounding one sender's
fan-out amplification explicitly rather than inheriting the WebSocket library's
default. The Room cell enforces it for every socket: a larger frame closes the
sender with 1009 and reaches no peer. Server-generated snapshot and mirror
frames may carry up to 2 MiB so a full 256 KiB room still fits after
worst-case JSON escaping. A dead or closing peer is skipped
without blocking the remaining fan-out.

Each socket also has a relay allowance: 60 frames a second with a burst of
120, and 256 KiB a second with a burst of 1 MiB. A frame over either closes the
sender with 1008 ("too many frames") and reaches no peer. The allowance is per
socket, so one sender over its rate does not slow the others, and with at most
64 sockets the room's total relay is bounded too. It lives in the cell's memory
only: a socket quiet long enough for the cell to hibernate returns with a full
one.

### Snapshot and sequence contract

The first server frame is:

```json
{ "type": "snapshot", "seq": 17, "state": { "key": "value" } }
```

In every mode, `state` is the room's whole-room GET object (keys in the order
of their UTF-8 bytes) and a `put` frame's `value` is the value's stored text,
each spliced in byte for byte rather than parsed and re-serialized (see "The
HTTP API"). The frames are written as `{"type":"snapshot","seq":<n>,"state":<object>}`
and `{"type":"put","seq":<n>,"key":<key>,"value":<text>}`, the key a JSON
string.

The Room attaches the hibernatable socket and reads the local Room document in
one input turn, so no local mutation can splice between attachment and snapshot.
Every later durable mirror has a sequence strictly greater than the snapshot it
follows. The sequence is dense: exactly +1 for every committed PUT or DELETE,
including deletion of an absent key.

A client applies mirrors above its snapshot sequence, discards a duplicate at
or below it, and reconnects for a new full snapshot when it detects a gap. No
frame history or per-client durable cursor exists. A reconnect is a fresh join,
which makes browser reload and foreground recovery the same path.

When a peer closes, the Room answers the close frame itself. A runtime that
does not reply on its own leaves the socket closing until the handler closes it
too; one that does has already closed it.

### Lifecycle and bounds

With the public surface on, a room holds at most 64 sockets, counted by its
Room cell. The cell decides at each join, in the same turn that would accept
the socket: it counts the open sockets it holds, and at the cap first evicts
stale ones (below) and counts again; a room still full answers the join with
429 instead of a 101, the client's own handshake response. There is no
per-app socket cap: the creation limits bound how many rooms an app has.

The runtime never pings or times out a hibernatable socket, so a client that
vanishes without closing stays counted until a write to it fails. Liveness is
therefore the client's job: the canonical browser client sends the ping frame
every 20 seconds. When a join finds the room at its cap, the cell closes every
socket whose last ping answer is more than 120 seconds old, with the
application code 4001 and reason `stale`, so a vanished client stops counting
against the cap. A join under the cap evicts nothing, so a client whose pings
are only late (a throttled background tab) keeps its socket while the room has
room. A client that sees 4001 knows the server dropped it as silent, not that
the room failed, and reconnects for a fresh snapshot. A socket that has never
pinged is aged from when it joined instead, so one that has stayed silent for
120 seconds is evicted the same way, and silent sockets cannot hold a room
full. The join time is recorded on the socket at accept, where it survives
hibernation.

The canonical browser client also reconnects with
exponential backoff and jitter, reconnects immediately on foreground recovery,
and buffers only bounded durable actions while disconnected.

The live Worker harness is the acceptance gate: multiple clients receive durable
frames in sequence; a late join receives an exact snapshot splice; ephemeral
text and binary frames reach peers only; room and app isolation hold; deletes
mirror correctly; reconnect works; and admission slots are reclaimed.

## WebRTC (peer-to-peer data, audio and video)

A deployed app can connect its visitors' browsers to each other directly
with WebRTC: data channels, audio, video and screen sharing. hostthis carries
no media and terminates no WebRTC connection itself. It supplies the two
things a static page cannot supply alone, and the browsers do the rest.

**Signaling rides the room relay.** Peers exchange session descriptions and
ICE candidates as ephemeral frames on the room's WebSocket (see "Real-time
room relay (WebSocket)"). The relay copies a frame to every OTHER socket in
the room and interprets nothing, so the app addresses its own messages, for
example with a random per-tab id in `from` and `to` fields, and each peer
drops frames not meant for it. An offer or answer, video included, fits well
inside the 32 KiB ephemeral frame limit, and candidates go one per frame
(trickle ICE). Signaling frames are never stored, never reach another room,
and the `snapshot`, `put` and `delete` types stay reserved, so an app picks
other `type` names. The room UUID remains the whole capability: anyone in the
room can make an offer to anyone else in it, and an app that wants to vet a
peer does so in its own protocol. The 64-socket room cap bounds a full mesh.

**Capture is allowed on the app's own origin.** Stored bytes (an HTML paste,
a site or knowledge-base file, any `?raw` body), and the 304 that revalidates
them, carry

```
Permissions-Policy: camera=(self), microphone=(self), display-capture=(self), geolocation=(), usb=(), payment=()
```

so the page, and any same-origin frame within it, may call `getUserMedia` and
`getDisplayMedia`. The browser still prompts the visitor before any capture;
the policy only stops hostthis from refusing on the visitor's behalf. A
cross-origin frame gets nothing (`self`), and origin isolation (see "HTML
sandboxing") keeps a grant on one app's origin from reaching another's. Every
other response that carries a Permissions-Policy, a render shell or a
knowledge base's file list, keeps the strict one,
`camera=(), microphone=(), geolocation=(), usb=(), payment=()`: hostthis's own
renderers never capture.

**Connectivity.** ICE runs between the browsers, not through hostthis, and
the page's `connect-src` does not govern it. The app names its ICE servers in
`RTCPeerConnection`'s configuration. STUN connects most peers; peers behind
symmetric NATs or UDP-blocking networks need a TURN relay, which hostthis
issues per room (below) when the operator configures one. An app may also
bring its own. Capture needs a secure context, which a subdomain-mode
deployment over https (and `localhost` in development) is.

Out of scope: a media server (SFU or MCU), recording, and server-side
participant identity. hostthis relays media only through the operator's TURN
provider, never through its own servers.

### TURN relay credentials

```text
GET /api/rooms/<uuid>/ice   -> 200 { "iceServers": [ ... ], "ttl": 3600 }
```

The answer is an `RTCConfiguration.iceServers` list an app passes straight to
`new RTCPeerConnection({ iceServers })`. It always holds the free STUN server
`{ "urls": ["stun:stun.cloudflare.com:3478"] }`. When a TURN credential is
issued it also holds one Cloudflare Realtime TURN entry (`urls`, `username`,
`credential`) and the body carries `"ttl": 3600`, the credential's lifetime in
seconds; without one there is no `ttl` field. The TURN `urls` are Cloudflare's
list minus any on port 53, which browsers block. A call longer than the
lifetime fetches the route again and hands the new list to
`RTCPeerConnection.setConfiguration`.

`ice` is a reserved path segment of the room API, carved out before the KV
verbs exactly as `ws` is, so no value can be stored under the key `ice` (a
push `bodyKey` naming it is refused as reserved, too); `ice/x` and `ice:x` are
ordinary keys. The route answers GET only (405 with `Allow: GET` otherwise). A malformed UUID is 400, then an unknown
app 404, a method other than GET 405 and an unknown room 404, in that order;
every answer carries `Cache-Control: no-store`, and the body is the TURN
cell's JSON followed by a newline.

**Issuing is best effort.** Every way TURN can be unavailable answers the same
200 with STUN only, so an app has one code path and the route never leaks why:

- the operator has not set all four of `HOSTTHIS_TURN_KEY_ID`,
  `HOSTTHIS_TURN_KEY_TOKEN`, `HOSTTHIS_TURN_ACCOUNT_ID` and
  `HOSTTHIS_TURN_ANALYTICS_TOKEN` on the Worker;
- the monthly budget is spent, or the TURN cell has no fresh reading of it
  (below);
- an issuing cap is reached. Per fixed UTC hour: 64 credentials per room (a
  room's socket cap, so each participant can fetch once an hour), 128 per
  client subnet (the /24 or /48 the room creation limits use: two full rooms,
  so one network cannot spend the budget every app shares), 512 per app and
  4096 in total. A client whose address the Worker cannot place is not
  counted per subnet, since one shared bucket would let any caller starve the
  rest;
- Cloudflare refuses or does not answer the credential request within 10
  seconds.

**The budget.** `HOSTTHIS_TURN_BUDGET_GB` (decimal gigabytes, default 500,
half of Cloudflare's 1,000 GB monthly free allowance; any non-negative number
overrides it, and an unset or invalid value means the default) bounds the TURN
key's egress per UTC calendar month, which is what Cloudflare bills. One TURN
cell reads the key's month-to-date `egressBytes` from Cloudflare's GraphQL
Analytics API (`callsTurnUsageAdaptiveGroups`, filtered by `keyId` and by
`date_geq` the month's first day and `date_leq` today). It reads at most once
every 30 seconds: in the issuing request when the last reading is 30 seconds
old or older, and from its alarm every 30 seconds while any credential it
issued is unexpired. Once none is, the alarm stops and nothing is polled. A
reading 5 minutes old or older, or from an earlier month, is not fresh, and
nothing is issued until a read succeeds; the alarm keeps polling meanwhile.
When a reading reaches the budget, the cell stops issuing and revokes every
unexpired credential it issued, so relayed calls end rather than run on
through the month.

Cloudflare does not cap spend, so the budget is approximate: usage can pass
it by what relayed calls send between two readings plus the analytics
pipeline's delay. The default leaves 500 GB of headroom under the free
allowance for that. The budget covers this key only; an account that also
uses Cloudflare's SFU shares the free allowance with it.

The TURN cell holds the reading, the hour's counters and, for revocation
only, each unexpired credential's username and expiry. Nothing records which
room or visitor holds which credential. The public router checks the app and
room, then calls the cell's `issue` op.

The cell is one for the deployment, so no request holds it while Cloudflare
answers: an issue counts itself against the hour's caps in one storage
transaction before asking for a credential, and gives the count back when
none is issued; requests that find the reading due share one read; and
revoking on an overrun runs after the answer, which is STUN only.

## Room push (scheduled Web Push)

A static app can persist and sync state through rooms, but it cannot say
"time to clean" at eight in the morning: a page cannot schedule a notification
for when it is closed, and Web Push needs a server that holds subscriptions,
keeps VAPID keys, and sends at the right moment. Room push is that server, kept
to the rooms model: no accounts, no server-side app code, the room UUID is the
only capability.

### Surface

All under the deployed app's own origin, next to the rooms API:

```text
GET    /api/push/key                            -> { "key": "<VAPID public key, base64url>" }
PUT    /api/rooms/<uuid>/push/subscriptions     PushSubscription JSON          -> 204
DELETE /api/rooms/<uuid>/push/subscriptions     { "endpoint": "..." }          -> 204
GET    /api/rooms/<uuid>/push/subscriptions     -> [{ "endpoint": "...", "added": "<RFC 3339>" }]
PUT    /api/rooms/<uuid>/push/schedule          Schedule                       -> 204
GET    /api/rooms/<uuid>/push/schedule          -> Schedule (empty items when unset)
POST   /api/rooms/<uuid>/push/test              -> 202 { "sent": n, "pruned": n }
```

`push` and every key under `push/` are reserved path segments of the room
API, carved out before the KV verbs exactly as `ws` is; a KV key named `push`
or starting with `push/` is refused with 400. Room keys with other shapes
(`push:2026-09-06`) are ordinary data.

A `PushSubscription` is the browser's JSON: `endpoint` (an `https` URL of at
most 1 KiB whose host belongs to a known push service: Apple, Google, Mozilla
or Microsoft), `keys.p256dh` (the 65-byte uncompressed P-256 point, base64url)
and `keys.auth` (16 bytes, base64url). Subscriptions are deduplicated by
endpoint; a repeated PUT refreshes the keys. Anyone holding the room link can
add a device, which is the trust model rooms already have.

A `Schedule` is:

```json
{
  "tz": "America/New_York",
  "items": [
    { "id": "morning", "at": "08:00", "days": [1, 2, 3, 4, 5, 6],
      "title": "Rota", "bodyKey": "push:{date}", "url": "/?room=<uuid>#/", "tag": "rota-today" },
    { "id": "once", "when": "2026-09-12T08:00:00-04:00", "title": "Rota", "body": "Deep clean" }
  ]
}
```

- `tz` is always present and names an IANA zone the runtime knows. The Room
  cell, which schedules in `tz`, is the one judge of that: the public router
  passes any non-empty `tz` to it (`utc` included, if the runtime knows it). `at` is
  `HH:MM` local time in `tz` and `days` is a non-empty set of distinct weekdays
  (0 = Sunday); a one-shot item carries `when` (RFC 3339 with offset, in the
  future) instead of `at` and `days`.
- `id` is 1 to 32 characters of `[A-Za-z0-9_-]`, unique within the schedule.
  `title` is 1 to 64 bytes of UTF-8, `url` at most 512 bytes, `tag` at most 64
  bytes; `url` and `tag` are optional.
- Exactly one of `body` (at most 1 KiB of UTF-8) or `bodyKey` (a valid room key, in
  which `{date}` is substituted with the local date in `tz`, e.g.
  `2026-09-06`) is present. The body is read from the room at send time, so
  the server runs no app logic: the app pre-writes the next days' summaries
  and a missing key means nothing is sent for that day.
- PUT replaces the whole schedule; an empty `items` list clears it. Validation
  refuses the whole document; nothing is applied partially.

Statuses: an unknown app is 404 on every push route and on `/api/push/key`,
checked before anything else; a path under `push/` other than the three
above is 400; a body that is not one JSON document of the right shape is 400
(`malformed JSON body`), and one that breaks a rule above is 400 naming the
rule. The Room cell checks a subscription or schedule again when it stores
it, and is the last judge: a document a server passed but the cell refuses (a
zone the runtime does not know, a `when` whose fraction follows a comma, a
port out of range) is 400 too, `push: invalid: <the cell's rule>` (for
example `push: invalid: invalid-tz`), never a 500. A missing room is 404; a
17th subscription is 413; a second test within the minute is 429 with
`Retry-After` in whole seconds, rounded up. Bodies
decode as Go's `encoding/json` decodes them into the documents above: the
first JSON value counts and anything after it is ignored, field names match
case-insensitively with the last match winning, unknown fields are ignored, a
`null` leaves a field unset, and a field of the wrong JSON type (a number
with a fraction or exponent where a weekday is expected, among others)
refuses the document.

### Delivery

Delivery is Web Push (RFC 8030) with `aes128gcm` content encoding (RFC 8291)
and a VAPID `Authorization` header (RFC 8292), sent with `TTL: 86400` and
normal urgency. The notification payload is the JSON object
`{ "title", "body", "url", "tag" }`; a payload over 2 KiB is skipped, never
truncated. A `404` or `410` from the push service deletes that subscription,
unless it was added less than a minute earlier: a push service can answer
`404` for a registration it has not finished propagating, so inside that
window the send counts as failed and the subscription stays.
Other failures are not retried within a fire; the next scheduled fire is the
retry. A send waits at most 10 seconds and never follows a redirect: a 3xx is
a failure, so ciphertext and the VAPID token reach only the endpoint the
subscriber registered. The sends of one fire run concurrently. Nothing is
recorded about who received what.

The Room cell owns the whole feature: the subscription list, the schedule,
per-subscription daily send counters, the timer, encryption, and the outbound
HTTP to the push services. The runtime's cells make outbound requests and carry
the WebCrypto primitives the protocol needs (ECDH and ECDSA on P-256, HMAC for
HKDF, AES-GCM); a subscriber's raw `p256dh` point is imported through its SPKI
wrapping. A `test` send runs inline in the request and reports what it did.

One P-256 VAPID key pair exists per app, generated on first use and held by the
app's own cell beside its room coordinator. No route returns the private key.
A Room cell never holds it either: it asks the app cell for a signed VAPID
token per push-service origin (`aud` is the origin, `sub` names the apex,
`exp` is 12 hours out) and caches nothing across fires. The `sub` is the one
the latest subscription or schedule write carried: `<scheme>://<apex>`, its
scheme `HOSTTHIS_PUBLIC_SCHEME` (`https` when unset).

### Timer

A room with a non-empty schedule keeps one due instant: the earliest next fire
across its items, computed in `tz`. A room without a schedule keeps no timer
and costs nothing. The Room cell has exactly one alarm, already used by the
budget recovery protocol, so both concerns share it: the alarm handler resumes
any pending budget operation and then fires any due push items, and every
re-arm sets the alarm to the earlier of the two deadlines rather than clearing
it. A budget concern that no longer needs the alarm must not disarm a pending
push fire. The pending budget operation stores its own retry instant
(`retryAt`), so either side computes the deadline from stored state; a pending
operation recorded before `retryAt` existed keeps the instant the alarm holds.

When the alarm fires, every item whose due instant has passed fires once. A due
instant more than 15 minutes in the past is skipped rather than replayed: a
stale reminder is worse than none. A fired or skipped one-shot item is removed
from the schedule. A recurring item's next due instant is then recomputed. The
local date that resolves `{date}` and the daily counter is the item's due
instant in `tz`, not the instant the alarm happened to run. Counters count
attempts, including failed ones, so a broken push service cannot turn one
subscription into unbounded outbound traffic; the ninth attempt to one
subscription in one local day is skipped.

Push state lives in the Room cell beside the room document but outside the KV
namespace: it is not part of a scan or snapshot, does not count against the
room byte ceiling, and is bounded only by its own caps. The operator's content
review does read the schedule, so a schedule with items marks its room changed
("Change feed and room index").

### Caps

- 16 subscriptions and 16 schedule items per room.
- 2 KiB payload; subscription endpoint at most 1 KiB.
- 8 sends per subscription per local day.
- 1,000 sends per app per UTC day, across all its rooms, test sends included.
  The app's cell counts them: before it sends, a room asks for as many as it
  has subscriptions under their daily cap, and sends only what is granted. A
  send not granted is dropped, not held, and does not count against its
  subscription. An app cell that cannot answer grants nothing. The first
  refusal of a day is logged (`warn: push ceiling reached: <slug>`). A `test`
  refused this way reports `sent: 0`.
- One `test` per room per minute (429 with `Retry-After`).
