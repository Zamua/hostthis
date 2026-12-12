# Moderation

Part of the [hostthis spec](../SPEC.md).

## Moderation controls

### Operator denylist: banned keys and networks

An operator can ban a key fingerprint or an IP network outright. A banned
session is refused at SSH admission, whatever its command, before the Sybil
gate, so it records nothing: no keygate row, no subnet note, no verb. It exits
7 with the bare stderr line `hostthis: connection refused`. The refusal names
no reason and does not say which entry matched.

An entry is one of:

- **a key**: `SHA256:<64 lowercase hex>`, the fingerprint `whoami` prints.
  It matches every session presenting that key, from any network.
- **a network**: a CIDR prefix, `/8` to `/32` for IPv4 and `/16` to `/128`
  for IPv6, stored in canonical masked form. It matches any session whose
  peer address it contains, whatever key it presents. The Sybil gate's
  `/24` and `/48` are the usual widths; a wider prefix covers a provider's
  block.

Each entry carries a `reason` (at most 200 bytes, for operators; never shown
to the refused client), its `addedAt` time, and an optional `expiresAt`
(milliseconds since the epoch, in the future when written). An entry past its
`expiresAt` no longer matches: the cell leaves it out of `list` and drops it
when it next counts toward the cap, and each replica also ignores an expired
entry in its cached copy, so a replica that cannot refresh never extends a
ban. An entry without `expiresAt` is permanent.

**Storage.** One `Denylist` cell holds every entry; the list is small and
operator-written, so one cell needs no fan-out. The Worker's internal router
serves it at `/denylist/list` (GET), `/denylist/add` and `/denylist/remove`
(POST `{entry, reason, expiresAt?}` and `{entry}`). Add is idempotent and
replaces the reason and expiry of an entry already present; removing an absent
entry succeeds. A malformed entry, or an `expiresAt` that is not a future safe
integer, answers 400 `invalid-entry`. The cap is 1000 entries
(507 `denylist-full`).

**Operator path.** Entries change through the Worker's internal API with its
bearer token, so a ban needs no deploy and no restart.

**Polls read a snapshot.** The cell writes the list to the payload bucket,
at `internal/denylist/<cell id>.json` as `{writtenAt, entries}`, inside every
add and remove, before it answers. `GET /denylist/list` is answered from that
object, so a poll does not call the cell. The Worker goes to the cell instead,
which rewrites the snapshot (`POST /denylist/snapshot`), whenever the object
is missing, cannot be read or parsed, lacks either field, or is five minutes
old or dated in the future: a poll is never answered with a list the cell did
not write, and never with an empty one in place of a failed read. Entries past
their `expiresAt` are filtered from a snapshot when it is served. If the cell
cannot write the snapshot it deletes it, so polls reach the cell; if it can do
neither, the add or remove answers with an error although the entry is stored,
and repeating it writes the snapshot. Only in that case can a poll see the
earlier list, for at most five minutes.

**Admission reads a cached copy.** Each hostthisd replica refreshes the list
every 30 seconds and checks sessions against its last good copy, so admission
costs no Worker call and a ban or an unban takes effect within one refresh. A failed
refresh keeps the last good copy. Before the first successful refresh the list
is empty: the denylist fails open, because refusing every session while the
Worker is unreachable would turn a metadata outage into a full SSH outage,
and an unreachable Worker already fails every verb that needs it.

**Private deployments.** `HOSTTHIS_SSH_ALLOW`, comma-separated entries in the
same two shapes, makes an instance private: a session is admitted only when its
key or its peer address matches an entry, and otherwise exits 7 with
`hostthis: this instance is private; your key or network is not on its
allow-list`. It is static configuration, read at startup, for a staging
instance that must not become a public upload host. An entry that parses as
neither shape stops the process at startup rather than being skipped.

The denylist governs SSH admission only. Content already published stays
until the operator takes it down ("Abuse reporting").

### Abuse reporting

Content persists until its owner deletes it, so takedown is an operator
action rather than something the clock does. An operator can delete a
slug's row directly from the metadata store; the next read 404s. That route
deletes no bytes, so the operator also deletes the upload prefixes its versions
record. A user-facing "report this paste" UI is out of
scope for v1.

### Pre-publish screening

An upload can be screened before anything about it becomes reachable: no row,
no URL, no read. hostthisd asks a screening service whether the bytes may be
hosted and commits the upload only on an allow. The service is deployment
configuration (`HOSTTHIS_SCREEN_URL`, optional `HOSTTHIS_SCREEN_TOKEN`); what
it checks is its own business and is not part of this repository, so the
checks cannot be read and written around.

**What is sent.** `POST <url>/screen` with `X-Hostthis-Shape`:

- `document`, for a paste create or update: the decoded bytes of the one file,
  at most the first 12 MiB (`X-Hostthis-Truncated: 1` when cut), and
  `X-Hostthis-Name` when the upload named itself.
- `archive`, for a site or knowledge-base deploy: a gzip tar built during
  extraction, holding each text-like file (by extension: html, htm, js, mjs,
  css, json, svg, txt, md, xml, or none) in full up to 2 MiB, and the first
  4 KiB of every other file, so file types stay recognizable. Text past
  64 MiB in total refuses the deploy as too large to screen. Files a redeploy
  keeps from its base are not sent again.

Every request carries `X-Hostthis-Key`, the uploading key's fingerprint, so
the service's policy can depend on who uploads (exempt keys are never sent).

The answer is `{"allow": true}` or `{"allow": false, "rule": ..., "file": ...}`,
optionally with a `message` for the uploader.

**Outcomes.** A refusal exits 8 with `hostthis: upload refused: <message>
(<rule>)`, the message reduced to at most 200 printable characters, or
`it matched a content rule` when the service gave none; nothing was committed and any bytes already staged are
deleted. A service that errors, times out (20 s) or answers anything else
refuses the upload with `hostthis: content screening is unavailable; try again
in a few minutes` (exit 1): screening fails closed.

**Exempt keys.** `HOSTTHIS_SCREEN_EXEMPT`, comma-separated key fingerprints,
skips screening for the operator's own keys and CI, so a screening outage never
blocks a deploy of our own. Without `HOSTTHIS_SCREEN_URL` nothing is screened.

### Quarantine

Quarantine hides a slug without destroying it, so a suspected abuse page can
come down at once and the decision to delete can wait for a person. It is
reversible: release restores the slug exactly as it was.

While a slug is quarantined:

- every public read answers 404, `?raw=1` and `?files=1` included, and the
  slug's host is queued for an urgent purge from the edge cache (see "Purge
  queue"): at once when the budget allows, and again 15 seconds later. The
  edge cache may keep that 404 until a release purges the host;
- the Paste cell's `get` answers 451 `{"error":"quarantined"}`, so every SSH
  verb on it fails with `hostthis: this paste is quarantined by the
  operator` (exit 4) and its owner can neither change nor delete it. 451 is
  not 404 on purpose: a delete that took the slug for absent would heal the
  owner's listing entry away while the row still exists;
- the app's rooms go with it. Every room read, write, socket join and push
  route answers as an absent room (404), open sockets are closed (close code
  1008, `unavailable`), and no scheduled notification is sent: one that falls
  due during the quarantine is dropped, not held for later, while recurring
  items keep their schedule. The room's values, subscriptions and schedule are
  kept, so a release restores them. A Room cell learns of a quarantine or a
  release by asking its app cell, at most once a minute, so either reaches
  every room within a minute. An owner can still delete the rooms ("Owner
  room deletion"), and the operator can still remove one;
- the row, its versions and its bytes stay, and still count against the
  owner's quota.

The quarantine record (`reason`, `actor`, `at`) lives in the Paste cell beside
the row. An operator deletes a quarantined slug with the takedown procedure
above; the cell's `operatorrow` read returns the row regardless of
quarantine for that purpose.

**The Abuse cell.** One `Abuse` cell serializes every quarantine, release and
watcher ban, and keeps the quarantine index (slug, owner, reason, actor, time)
and an audit log of the last 1000 actions, refused ones included.

**Owner ban.** `/abuse/ban-owner` takes an owner out entirely: it adds the
owner's key to the denylist (permanent), quarantines every slug in the owner's
listing, and schedules each for permanent deletion a retention window later
(7 days by default, `retentionDays` 1 to 90). The owner is named by key
(`identity`) or as the owner of a slug (`slug`); a protected owner is refused
(403 `protected-owner`). The Abuse cell keeps one ban record per owner (its id
`banId`, the owner hash, reason, times, the slugs it quarantined, and progress
counters) and works it from its alarm in small batches, so an owner with many
slugs never makes one request fan out unbounded. A pass runs alone in the
cell: a ban or unban that arrives during it is applied after it, never
overwritten by it. The work of a pass:

- quarantine each listed slug as `actor: "ban:<banId>"`, purging its host
  twice as a single quarantine does;
- sweep the listing again a minute after the ban, and on each later pass, so a
  slug created by a session admitted before every replica refreshed its
  denylist copy is caught too;
- at `deleteAfter`, delete each slug the ban quarantined as the owner's own
  delete would (the row, every version's upload prefix, the cached host),
  recording each outcome. A slug that cannot be deleted is retried on the next
  pass and reported in the record.

**Key ban.** Banning a key always takes the owner's slugs down with it:
`/abuse/ban-key` (operator) and `/watcher/ban-key` add the key to the denylist
and open the same kind of ban record, with no deletion (`deleteAfter` null).
The record quarantines every slug in the owner's listing as above, purges
each, sweeps the listing for a day (the admission race is over long before),
and then rests until it is lifted. When the owner already has an open ban, the
key ban adds the key and reuses that record. The answer names the slugs it is
taking down.

Every slug a ban quarantines or releases is also an audit entry of its own,
under the ban's actor `ban:<banId>`.

Until `deleteAfter` (for a key ban, at any time), `/abuse/unban-owner {banId}`
lifts the ban: it removes the key from the denylist, releases exactly the slugs
the ban quarantined (a slug quarantined on its own stays quarantined), cancels
any deletion, and answers with those slugs. After
deletion the record stays as a tombstone (owner hash, counts, times). The
watcher's credential reaches `/watcher/ban-owner` (below) but never `unban-owner`; lifting a ban stays with the operator.

**Owner room deletion.** The owner of a slug manages its rooms over SSH,
authenticated by key like every other verb:

```
ssh hostthis.dev rooms <slug> [-o json]           # list: room id, created, last size change (UTC)
ssh hostthis.dev rooms <slug> rm <room-id>...      # delete those rooms
ssh hostthis.dev rooms <slug> rm --all             # delete every listed room
```

Deleting a room is the removal described next, without the audit entry: its
bytes are released from the app's ceiling and the owner's quota, it stops
counting toward the app's room limit, so a new room can be created in its
place, every key is dropped, its open sockets are closed (close code 1000,
reason `room removed`), and its push subscriptions and schedule go with it,
so no scheduled notification fires afterwards. Reads and writes of the room
then answer 404. There is no undo.

A slug that does not exist and one owned by another key are both `not found`
(exit 4). An id the app has no room for is reported on stderr (`<id>: no such
room`) and does not fail the command. A room that could not be removed
completely stops the command with `the room could not be removed completely;
run the command again` (exit 1); rooms removed before it stay removed, and
they are reported first. `rm` with `-o json` answers `{removed: [...],
absent: [...]}` on stdout.

The list comes from the app's room index ("Change feed and room index"), so
a room created before the index existed appears only after its size next
changes; `rm <room-id>` works for any room whose id the owner knows.

Deletion does not stop new rooms from being created: the room-creation rate
limits above are what bound how fast a cleared app can be filled again.

**Room removal.** Rooms have no delete in the public API; the abuse route
`/abuse/room-delete` removes one. The Room cell releases the room's bytes
through the ordinary shrink (freeing the app's ceiling and the owner's quota),
the app cell records the room as gone so it stops counting toward the app's
room limit (once, however often the call repeats), and then every key of the
room is dropped and its sockets closed; reads answer 404. A step that cannot
finish answers 502 with the room left emptied, and calling again completes it.
The audit log records the room as a hash of its id.

**Internal credentials.** Five secrets open the internal routes, each
compared in constant time, and every refusal is the same 401
(`unauthorized`, `WWW-Authenticate: Bearer`) whatever its reason: no token, a
wrong one, the full token from an address off its list, or a narrower token
outside its operations. Nothing logs which token a request carried.

- **The full token**, `HOSTTHIS_WORKER_TOKEN`, reaches everything but the
  operator routes under `/operator/`. It is `hostthisd`'s.
  - *Replacing it.* While `HOSTTHIS_WORKER_TOKEN_NEXT` is set the Worker
    accepts either value as the full token. A rotation sets the new value as
    NEXT, moves every client to it, then makes it the main token and unsets
    NEXT, so no request is refused on the way.
  - *Binding it to addresses.* `HOSTTHIS_INTERNAL_ALLOW` is a comma separated
    list of addresses and CIDR prefixes (IPv4 or IPv6). When it is set, the
    full token is accepted only from a client address on the list; unset, from
    anywhere. The address is the one `HOSTTHIS_CLIENT_IP_SOURCE` names
    (`cf-connecting-ip` behind Cloudflare's edge, `xff-rightmost` behind a
    trusted proxy) and no other header is read. A deployment that names no
    source has no trustworthy client address, so there a list refuses the full
    token from everyone: on such a runtime a client sets `CF-Connecting-IP`
    itself, and a forged one must prove nothing. A list with an entry that does
    not parse matches nothing. `/healthz` stays open.
- **The read token**, `HOSTTHIS_READ_TOKEN`, for operator tools that only
  look: `/paste/{get,versions,resolve,exists,operatorrow,roomindex,head}`,
  `/identity/{bytes,list,firstSeen,subnetlist}`, `/denylist/list`,
  `/abuse/{list,audit,bans}`, `/room/{count,meta,get,scan}`,
  `/purge/status`, and `GET /blob/<key>`. It reads content and owner identities, so it is still a
  secret.
- **The admin token**, `HOSTTHIS_ADMIN_TOKEN`, for the operator's abuse tools:
  everything the read token opens, plus the abuse routes in the table
  below, `/denylist/{add,remove}`, the two deletions a takedown makes
  (`/paste/remove` and `DELETE /blob?prefix=`), and `/purge/enqueue`, so a
  takedown's purge goes through the purge queue like every other. It cannot
  create or change content.
- **The watcher token**, described after the table.
- **The operator token**, described under "Operator routes".

The read, admin and watcher tokens are replaced the same way as the full one:
while `HOSTTHIS_READ_TOKEN_NEXT`, `HOSTTHIS_ADMIN_TOKEN_NEXT` or
`HOSTTHIS_WATCHER_TOKEN_NEXT` is set, either value is accepted, with the same
scope.

The narrower tokens are accepted from any address, and name their operation by
the path alone: a request carrying an `op` query (which a cell would also take
as the operation) is refused. Either may send a forwarded request (see "Public
and internal hosts") with GET or HEAD; only the full token may forward
anything else, since a forwarded request is trusted for the client address it
names.

The abuse routes, which the full and admin tokens open:

| route | body | answer |
| --- | --- | --- |
| `POST /abuse/quarantine` | `{slug, reason}` | 200 `{slug, quarantined, already, purged}`, 404 `no-such-paste` |
| `POST /abuse/release` | `{slug}` | 200 `{slug, released, purged}` |
| `GET /abuse/list` | | `{quarantined: [{slug, owner, reason, actor, at}]}` |
| `GET /abuse/audit` | | `{entries: [...]}`, newest last |
| `POST /abuse/room-delete` | `{app, room}` (the room's UUID) | 200 `{app, removed}` (`false`: no such room), 502 when a step could not finish |
| `POST /abuse/ban-key` | `{identity}` or `{slug}`, `reason` | 200 `{identity, banned, banId, owner, slugs: [slug]}` (the owner's slugs being taken down), 404 `no-such-paste` |
| `POST /abuse/ban-owner` | `{identity}` or `{slug}`, `reason`, optional `retentionDays` | 200 `{banId, owner, slugs, deleteAfter, subnets: [{subnet, at}], addrs: [{addr, at}]}` (the key's subnets over the last 30 days and the addresses it was admitted from, for the operator to judge), 403 `protected-owner`, 404 `no-such-paste`, 409 `already-banned` with the open ban's `banId` |
| `POST /abuse/unban-owner` | `{banId}` | 200 `{banId, released, slugs: [slug]}` (the slugs it releases), 404 `no-such-ban`, 409 `already-deleted` |
| `GET /abuse/bans` | | `{bans: [{banId, owner, reason, at, deleteAfter, state, slugs, quarantined, taken: [slug], deleted, failed}]}` (`deleteAfter` null for a key ban; `taken` the slugs the ban itself quarantined) |

A second secret, `HOSTTHIS_WATCHER_TOKEN`, is accepted on exactly five routes
and nowhere else, for an automated abuse watcher:

| route | body |
| --- | --- |
| `POST /watcher/quarantine` | `{slug, reason}` |
| `POST /watcher/ban-key` | `{identity, reason}` (a `SHA256:` fingerprint, `key:` prefix optional), or `{slug, reason}` to ban that slug's owner without the caller ever holding the fingerprint. A key ban ("Key ban"): the owner's slugs go down with the key; the answer lists them |
| `POST /watcher/ban-owner` | the same body as `ban-key`; runs the operator's owner ban ("Owner ban") at the default 7-day retention, which the watcher cannot change |
| `GET /watcher/refused-bans?since=<ISO>&limit=<n>` | read-only; `since` defaults to 24 hours ago, `limit` to 50 (1 to 200); 400 `invalid-request` otherwise. 200 `{now, entries: [{at, action, target, reason, already_banned}]}`, newest first: the key and owner bans the rate cap refused. `target` is the first 10 hex digits of a key's fingerprint or the 16-hex owner hash, never a full key; `already_banned` is true once a later accepted ban covers the key or its owner, or the key is on the live denylist whoever added it. It changes no storage and does not touch the cap |
| `GET /watcher/key-subnets?window_min=<n>&min_keys=<n>&limit=<n>` | read-only; `window_min` defaults to 60 (1 to 1440), `min_keys` to 3, `limit` to 50 (1 to 200); 400 `invalid-request` otherwise. 200 `{now, groups: [{subnet, first, last, keys: [{key, owner, at, addr, banned}]}]}`: the subnets (`/24`, `/48`) where at least `min_keys` distinct keys were first seen within the last `window_min` minutes, largest group first. `key` is the first 10 hex digits of the fingerprint, `owner` the first 8 of the owner hash, `addr` the address the key came from (null when it was not recorded), `banned` whether the key is on the denylist now. The data is a ring the Subnet cell feeds when it admits a fresh key: the last 24 hours and at most 2000 events, so it never grows with history; a failed feed costs the ring an event and never the admission |

It cannot release, delete directly, lift a ban, or ban a network. Its actions pass three guards the
abuse routes skip:

- **Protected owners.** `HOSTTHIS_PROTECTED_OWNERS` lists owners the watcher
  may never act on: each item a full fingerprint or the first 16 hex digits
  of `sha256("key:<fingerprint>")`. A slug they own, or their key, answers
  403 `protected-owner`.
- **Rate cap on bans.** At most 5 watcher bans (key and owner bans together) in any rolling hour. Past the
  cap the route answers 429 `rate-capped` and does nothing, so the watcher
  escalates to a person instead. The cap counts from its own list of
  accepted ban times, not from the audit log, so refused calls or a large
  cascade filling the log cannot reset it.
- **Rate cap on quarantines.** At most 20 watcher quarantines in any rolling
  hour, counted apart from the bans; higher than the ban cap because a
  quarantine is reversible and keeps everything. Past the cap the route answers
  429 `rate-capped`, leaves the slug serving and records the refusal in the
  audit log. Naming a slug already quarantined takes nothing down, so it
  neither counts nor is refused. The slugs a ban takes down do not count. The
  cap has its own list of accepted times, as the ban cap does.
  `refused-bans` lists refused bans only.

Every action, accepted or refused, is appended to the audit log. A
quarantine or release answers with two purge fields. `purgeQueued` is true
once the purge queue holds the slug: from then the purge cannot be lost.
`purged` is true when the first purge call had already gone out by the time
of the answer; false with `purgeQueued` true means it is waiting for budget.
Both are false when the deployment names no purge credential (the edge keeps
what it held until its TTL) or the queue could not be reached, which is
logged; the change itself stands. An owner ban's cascade queues an urgent
purge of each host it quarantines, releases or deletes, and offers the queue
again every 15 seconds any it could not hand over.

**Operator routes.** `HOSTTHIS_OPERATOR_TOKEN` opens the paths under
`/operator/` and nothing else, and nothing else opens them, the full token
included; while the secret is unset they answer 401. It is replaced through
`HOSTTHIS_OPERATOR_TOKEN_NEXT` like the others, and it cannot forward a
request. The routes serve an operator's tools that must look inside cells they
know only by object id (as the runtime's namespace listing gives them), so the
tools need no binding to the cells.

| route | body or query | answer |
| --- | --- | --- |
| `POST /operator/slugs` | `{ids}`, up to 45 | `{cells: [{id, slug, status, kind, nameOk}]}`; `nameOk`: the row's slug names this cell |
| `POST /operator/pastes` | `{ids}`, up to 16 | `{reports, owners}`: each paste's row summarized (owner as a hash, quarantine, sizes, file names and types), and each owner hash's quota use |
| `GET /operator/version-manifest?slug=&ver=` | one slug and positive version number | one retained version's file metadata, pin state and tombstones (below) |
| `POST /operator/rooms` | `{ids}`, up to 45 | per room: app, room id and its hash, sizes, key shapes and value classes, whether it has a schedule; no values |
| `POST /operator/room-samples` | `{ids}`, up to 10 | per room: its schedule items and its values, text and images capped, other bytes by their head |
| `POST /operator/room-push` | `{ids}`, up to 45 | per room: schedule items and a device count |
| `POST /operator/ids` | `{pastes: [slug], rooms: [{app, room}]}` | the object ids of those names |
| `GET /operator/changes?since=<ms>` | | `{entries}`: the change feed from then |
| `GET /operator/room-index?slug=&since=<ms>` | | `{rooms}`: the app's room index from then |
| `POST /operator/room-index/add` | `{slug, rooms}` | adds index entries |
| `POST /operator/room-index/drop` | `{slug, rooms: [id]}` | drops index entries; rooms are untouched |
| `POST /operator/owner-trace` | `{slug}` | the owner's key, other slugs, and the subnets (up to 40) the key was admitted from |

A cell that cannot be read answers `{id, error}` in its place. No answer
carries a push endpoint or its keys, and schedule text and click URLs have
room ids replaced. The only writes are to a room index: no route changes or
removes a room, a paste or any other cell. Each call that writes an index or
reads room values, schedules or an owner logs one line with the route, how
many things it named and the caller's subnet, never which.

**Per-version manifest export.** `GET /operator/version-manifest` requires an
explicit valid slug and positive safe-integer `ver`; invalid inputs answer 400,
other methods 405, and an absent version 404. It reads one version, including
a tombstoned version or a quarantined paste, without reading payload objects,
scanning storage or changing any state. The operator credential is required.

The answer includes `slug`, `ver`, `generation`, `uploadId`, `kind`, `size`,
`charge`, `createdAt`, `base` (the recorded base, or null when not recorded),
`deleted` (the version tombstone), `artifactDeleted`, `pinnedVersion`,
`servedVersion`, and `quarantined`. Missing recorded metadata is null; a
recorded zero pin means unpinned. No base is inferred from adjacent versions.
`artifactDeleted` reports whether the artifact tombstone is present. Once
artifact deletion has removed the history, the version answers 404.

`manifestStatus` is `ok`, `missing` or `invalid`. `files` is a complete list
when ok, otherwise null, never an empty-list substitute for unreadable data.
Each file has `path`, `digest` (null when absent), `key`, `decodedSize`,
`compressedSize` (null when absent), and `pack` (null for a standalone object,
otherwise `{key, offset, length}`). Sizes and pack ranges are bytes. Entries
use the same decoding rules as public reads. The export has no file-count
truncation. Its size is bounded by one stored manifest, not the whole history.
It exposes neither owner credentials nor file contents. Responses use
`Cache-Control: no-store`. Each export logs its route, count and caller subnet,
without the slug, file paths, object keys or digests.

Each response is a snapshot of one cell read. Separate exports are not a
transaction across versions: a cleanup must revalidate retained references
before deleting objects and must not treat missing or invalid data as proof
that objects are unreferenced.
