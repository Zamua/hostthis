# Metadata storage

Part of the [hostthis spec](../SPEC.md).

## Metadata storage backends

The domain lives once, in the Worker (`worker/src`): Identity, Paste,
Room, and Subnet cells own durable metadata,
and the `internal/worker` adapters implement the application's metadata ports
over HTTP. There is no second implementation of the domain in Go.

```text
HOSTTHIS_WORKER_ENDPOINT=http://worker:8787         # required
```

The Worker is deployed to Cloudflare Workers, where the `PAYLOADS` binding
names an R2 bucket. For development, the Go tests and the browser suite it runs
on this machine under Miniflare (workerd) from `worker/localrt`, with cells in
memory or a local persist directory and payloads in a local R2 store. A second
runtime, celld, is a conformance check and not a supported deploy target
([CELLD.md](../CELLD.md)).

Its source is split into modules under `worker/src`, entry `worker/src/index.js`.
Every runtime runs one bundled ES module,
`worker/dist/index.js`, built by `make bundle` (esbuild, pinned in
`worker/package.json`; unminified, names kept). `dist/` is a build output and is
not committed; `worker/wrangler.jsonc` points `main` at it with `no_bundle`, so a
deploy builds the bundle first. The local runtime refuses to start on a missing
bundle or one older than its sources.

The service and transport layers depend only on domain-shaped ports. The
conformance suite pins their behavior against the Worker.

### Atomicity contract

The Worker serializes mutating events per cell and commits local
multi-key transitions with one storage transaction or batch. Cross-cell invariants use the
durable protocols specified in the Worker section below; they are not one global
transaction.

### Blob and operator boundary

Metadata and payload storage are independent ports, both served by the Worker:
payloads live behind the `PAYLOADS` binding, outside every cell.

### The storage contract and its conformance suite

Whatever backend is in use, the rest of the app depends on it only
through small Go interfaces declared in `internal/service`:

- `PasteRepo` (upload): `Publish`, `Get`.
  `Publish` is the create: the same commit as `InsertWithQuotaCheck`, which
  site deploys use, plus the pod link check of "Create: the synchronous
  half" and the owner's charged total in its answer.
- `PasteAdmin` (manage): `Get`, `ListByOwner`, `Delete`, `SetName`,
  `SetPinnedVersion`, `Unpin`, `AppendVersionWithQuotaCheck`,
  `ListVersions`, `GetVersion`, `DeleteVersion`, `SumActiveBytesByOwner`,
  `OwnerFirstSeen`, `OwnerSummary`.
- `KeyGateRepo` (keygate): `AdmitNewKey`, `SubnetSnapshot`,
  `SubnetsForIdentity`.

Every backend implements them identically. The observable contract
those interfaces expose, not the storage internals, is the load-bearing
thing: callers see the same return values, the same sentinel errors,
and the same accounting regardless of which backend is wired. Adding a
backend is only safe if the new backend preserves that observable
contract.

The sentinel error vocabulary those contracts speak (not-found,
slug-taken, over-user-quota, room-data-full,
app-rooms-full, too-many-new-keys) is OWNED BY THE DOMAIN LAYER
(`internal/domain`): the sentinels are business outcomes every layer
must agree on, not backend internals. The storage package re-exports
each sentinel under its historical `storage.Err...` name as an alias of
the same error value, so `errors.Is` identity holds whichever name a
caller matches against. The message text is stable contract too (it
keeps the historical `storage:` prefix): sentinel messages appear in
user-facing output, so moving the definitions must not change a byte of
them.

**Observable contract (what every backend must agree on).** These
behaviors are expressed in terms of inputs and observable outputs:

- **Insert / Get.** A successful `InsertWithQuotaCheck` makes the paste
  readable by `Get` with the same field values; a missing slug returns
  the not-found sentinel; a duplicate slug returns the slug-taken
  sentinel - bare or `%w`-wrapped, matched by `errors.Is` identity, on
  which the upload service retries with a fresh slug. Message text is
  never load-bearing for classification: an unrelated error whose text
  mentions "slug" must surface verbatim, not trigger a retry.
- **Quota (strict, never exceeded).** `InsertWithQuotaCheck` and
  `AppendVersionWithQuotaCheck` reject (over-quota sentinel) when
  accepting the write would push the identity's active bytes above the
  per-identity cap. Active bytes are summed across every non-deleted
  version of the identity's pastes. Quota is freed by
  `Delete` (removes the paste and all its versions) and by
  `DeleteVersion` (tombstones one version). Per-identity quotas are
  independent of each other, and no service-wide total caps their sum.
- **Versions.** `AppendVersionWithQuotaCheck` assigns `MAX(ver_num)+1`,
  counting tombstones so numbers are never reused. An unpinned paste's
  head rolls forward to the new version; a pinned paste keeps serving
  its pin. `AppendResult.NewVer` and `AppendResult.WasPinned` (pin
  state before the append) are returned; both bump the
  clock.
- **Pin / unpin.** `SetPinnedVersion` makes a version sticky and rolls
  the head to it; `Unpin` clears the pin and rolls the head back to the
  latest non-deleted version.
- **DeleteVersion tombstones (content-inaccessible).**
  Flips a version's deleted flag, leaving the metadata row so the
  number is not reused and history stays auditable. `ListVersions`
  returns tombstones (newest first, marked `deleted`); `GetVersion`
  returns a tombstone too, upload id included. A deleted version is
  app-final and content-inaccessible, and its bytes stop counting
  against quota. The repo does NOT enforce refuse-current /
  refuse-pinned-current: those guards live in `Manage.DeleteVersion`, not
  the repo. `DeleteVersion` returns the tombstoned version's upload id.
  Whole-paste `Delete` is a full removal (the paste leaves every listing;
  there is nothing left to show versions of) and returns the upload ids of
  every version it removed.
- **Owner-gating is a service-layer concern.** The repos are NOT
  owner-aware: `Get`, `Delete`, `SetName`, and so on operate on a slug
  regardless of who owns it. IDOR protection (a cross-owner read
  surfacing as not-found) lives in `Manage.requireOwner`. A backend
  must NOT add owner checks; doing so would change observable behavior.
- **Owner stats.** `ListByOwner` returns the owner's pastes ordered most
  recently updated first, with `LatestVersion` populated;
  `OwnerSummary.Active` counts them; `SumActiveBytesByOwner` matches the
  quota math; `OwnerFirstSeen` is the earliest paste `created_at` (zero
  time when none).
- **KeyGate.** `AdmitNewKey` reports `knownAlready=true` for a
  previously-seen `(identity, subnet)` pair (no accounting), admits a
  fresh pair when the subnet is under its in-window limit, and returns
  the too-many-new-keys sentinel at the limit. Subnets are independent;
  rows aged past the window stop counting, and the admission scan drops
  them as it passes. There is no separate prune entry point: pruning is a
  side effect of the reads that already walk the rows.

**Conformance suite.** `internal/storage/conformance_test.go` is a
backend-agnostic suite that pins exactly the observable contract above.
It takes a backend through a single factory. The backend type is just
the union of the service interfaces (no backend-specific helpers,
so the suite cannot accidentally pin a behavior one backend has and
another lacks):

```
type conformanceRepo interface {
    service.PasteRepo
    service.PasteAdmin
}

func runConformance(t *testing.T, name string, newRepo func(t *testing.T) conformanceRepo)
```

Pastes are created through `InsertWithQuotaCheck` / `AppendVersion-
WithQuotaCheck` with caps set to 0 (the documented "no quota
enforcement" path), so no backend needs an extra unchecked helper.

**The metadata contract never deletes bytes.** It records upload ids and
names the removed ones in each delete's answer; the service deletes those
prefixes after the metadata commits (see "Blob storage backends → Deleting
bytes").

### The conformance gate

The conformance suite runs against the Worker under Miniflare on every
`go test ./...`, and against a real celld node when `WORKER_TEST_ENDPOINT` names
one (CI runs that node against an object store, the production shape). The
Worker code is the same in both; the second run pins celld itself.


### Static-site storage

A static site is a paste whose version kind is `site` and whose manifest maps
safe relative paths to object keys. The root manifest
entry is `/`. Site files live in the configured `BlobStore`; metadata stores
only the paste row, version descriptors, and manifest. A knowledge base is the
same representation under version kind `knowledgebase`; storage treats the two
directory kinds identically.

Directory deploys write through the same paste repository as documents. There
is no second site type, key family, owner index, or quota sum:

- A first deploy inserts one site-kind paste.
- A redeploy appends a manifest version. Prior live versions remain available
  for pin, rollback, roll-forward, and per-version deletion.
- Each version is charged by every manifest path's compressed size.
- A redeploy appends to the paste incarnation it read before streaming the
  archive, so a slug deleted and minted again meanwhile is not found.
- List and owner-byte accounting use the paste projection.
- Files are staged under the deploy's upload prefix before a slug is chosen. A
  slug collision retries the metadata insert with the same staged files; an
  insert that fails or exhausts its retries deletes the prefix.
- Directory verbs treat a document-kind paste as not found rather than reading
  its one-file manifest as a directory.

This representation makes paste/site slug collision impossible by construction:
one slug names one paste aggregate and its version history. The site
conformance suite covers manifest round-trip, version charging, quota
interaction, ownership privacy, and slug reservation.

### Artifact accounting

The Paste cell owns authoritative versions, the served projection, a monotonic
`accountingVersion`, and any pending cross-cell operation. The Identity cell owns
the owner's exact all-artifact charge and point-readable listing. For every
artifact `a`:

```text
publishedCharge[a] <= allocatedCharge[a]
sum(allocatedCharge[a]) <= ownerCap
```

Stable state has equality. Growth reserves first and publishes second. Shrink or
whole deletion tombstones locally first and releases second. Recovery may
conservatively overcharge, but no visible retained version may be uncharged.

Each incarnation of a slug carries an opaque `generation`, and every artifact
row has one. Every accounting, projection, delete, and recovery call includes
it. The Paste cell answers a mutation whose generation is empty or differs from
the row's with `generation-mismatch` (409); Identity rejects a generation
that does not match its current entry, and permanent operation receipts remain
keyed by `(slug, generation, operation ID)`. A delayed call from an artifact that was deleted
and re-minted can therefore neither charge, release, nor rewrite the new
artifact; its caller is told the paste it named is not found.

The Identity decision record is:

```text
{ version, allocated, target }
```

Its transition matches the Room escrow protocol: older versions are stale; the
current version is an idempotent replay only for the same target; skipped
versions and target mismatches are errors; shrink is always granted; growth is
granted only when replacing the artifact's allocation keeps the owner's total at
or below the cap. Granted and refused decisions persist. The generic listing
projection endpoint cannot mutate `allocated`.

An append stores the complete candidate version and pending operation with an
alarm, obtains the Identity grant, publishes the version and served head, then
updates the guarded Identity projection. A refusal clears the pending operation
without publishing. A version delete first writes its tombstone and rolls the
served head, then settles the lower absolute charge. Pin and unpin keep the
absolute charge unchanged but use the same version fence and recovery path to
refresh served size, kind, pin, and latest-version projection. A stored
target-zero operation of a failed paste drives the same guarded decision and drop
path. Whole deletion
keeps a tombstone fence until Identity confirms a guarded zero allocation and
removes the current listing entry. Only then can the Paste cell accept a new
incarnation.

Every pending operation and its immediate alarm are persisted together. The
alarm and the next mutation resume pending work before doing anything new.
Permanent operation receipts make a repeated request return the original result
instead of appending a second version. Absolute targets, generation guards, and
monotonic versions make response loss and delayed delivery safe.

A failed attempt, including one that throws, leaves the operation pending and
re-arms the alarm with exponential backoff from one second to a five-minute
ceiling, so a stuck operation costs a bounded number of commits instead of a
tight retry loop. An append whose Identity decision is neither a grant nor a
quota refusal keeps its operation pending and answers
`artifact-accounting-conflict` (409), whatever status Identity returned. A
mutation that finds a different operation pending persists nothing and answers
`artifact-operation-pending` (423). A repeat of the pending operation itself
that is still unresolved after resuming answers `artifact-operation-pending`
(502), because it may yet complete. The alarm re-arms at that deadline before any outbound call,
so a handler the runtime kills mid-call cannot fire again at once; the count
restarts when the operation advances a stage. A candidate version too large to
persist is refused with `version-too-large` (413) before any charge. One the
storage layer refuses only at publish can never succeed on retry: the append
ends with a permanent receipt carrying the same answer and settles the granted
charge back down through the same version fence. A create whose first row
is too large to persist gets the same `version-too-large` (413): nothing is
written, and `hostthisd` releases the reservation it made for it and reports
the upload as having too many files.

Cell storage caps a single value at about 2 MiB, so a Paste cell never keeps a
growing history in one value. Each version's metadata lives under `ver:<n>` and
its manifest under `manifest:<n>`, and `maxVer` bounds the key range. A history
stored as a single `versions` value is split into those keys by the first write
that touches it, in the same transaction as that write.

A first-version create reserves the Identity charge and persists a create intent
with an opaque fingerprint of the exact Paste row in one transaction. Paste
publication records the same fingerprint. While the intent is outstanding,
replaying the same generation succeeds only when its fingerprint matches; a
same-generation request with different content is a conflict, and once the
intent is discharged a repeated reservation for the slug is refused as taken
regardless of fingerprint. Confirming or releasing the last outstanding intent
disarms the recovery alarm, so a create that completes costs no wake-up.
Recovery runs once the intent is older than a fixed
grace (30 seconds), so an in-flight create is never mistaken for a crashed one. It
atomically inspects the Paste cell and, when the
matching row is absent, fences that generation against every late `put` before it
releases the reservation. When the row is present, recovery requires the matching
fingerprint and confirms from the row's authoritative status. Confirmation may
advance `pending` to a terminal status but cannot regress a terminal projection.
Malformed or unknown create intents retain their alarm rather than silently
stranding an unowned reservation. Recovery never holds the Identity cell while
it calls the Paste cell: it reads the due intents, makes each call with the cell
open, applies each answer in its own transaction only while that intent is still
outstanding (a publish that settled it first wins), and then schedules the next
alarm from the intents left at that moment, so a create reserved meanwhile keeps
its own.

The owner listing exposes two different quantities:

- `StoredBytes` is the sum of all non-deleted version charges for the artifact.
- `Size` is the currently served version's charge.

Pinning changes `Size` and served kind/content, never `StoredBytes`. Owner totals
sum `StoredBytes` only.

### Room storage

Rooms persist small mutable app state through the `service.RoomRepo` port:

- `CreateRoom(room, subnet, appCap, now)` creates an empty room, records its
  creation-ledger row, and refuses creation while the app is already at its
  byte ceiling.
- `GetRoom`, `GetValue`, and `ScanRoom` read one room.
- `PutValue(..., appCap, now)` enforces the per-room and per-app ceilings and
  returns the mutation's dense room sequence.
- `DeleteValue(..., now)` is idempotent and also consumes one room sequence.
- `CountRoomCreates(..., window)` counts and prunes the soft creation-rate
  ledger.

An app's room bytes are charged to its owner's Identity cell under
`roomCharge:<app slug>`, a `{ version, allocated, target }` decision record
with the same fence as an artifact's. The owner's total, which reserve,
artifact decisions and `bytes` all use, is every entry's charged size plus
every room charge's `allocated`. The app's Paste cell keeps the owner side in
`roomOwnerCharge`: `{ owner, version, target, settled }`. A room decision that
raises the app total records the next owner version and target unsettled
first, then asks the owner's Identity cell (`roomcharge`), then commits the
app decision only on a grant; a refusal persists as the room's refused
decision. A decision that lowers the total commits first and settles the
owner charge after. Every room decision first replays an unsettled owner
charge, so response loss and a crash between the steps leave the owner
charged for at least what the app holds, never less. A Paste row whose
identity differs from `owner` (the slug was re-minted) moves the charge:
the old owner's record is set to zero and the new owner's is seeded with the
app's total. `roomchargesync` seeds or refreshes the owner charge with no cap,
which is how bytes that predate the rule are charged.

There is no room-retention or full-room-delete interface. Rooms persist
indefinitely. Creation-ledger entries are the only room records removed by
elapsed time, because they are rate-limit state rather than user content.

The Worker adapter uses two cells:

- The **Room** cell owns one room's metadata, KV document, byte count, dense
  sequence, pending budget operation, recovery alarm, and hibernatable sockets.
- The app's **Paste** cell owns the creation ledger and point-addressed byte
  allocation for every room under that app. It does not require a paste row, so
  site-backed apps use the same app-slug coordinator.

This is a distributed invariant, not a transaction. It follows an escrow rule.
For every room `r`:

```text
actual[r] <= allocated[r]
sum(allocated[r]) <= appCap
```

`actual` is the byte count committed in the Room cell. `allocated` is the
coordinator's durable charge. These two inequalities prove that committed room
bytes cannot exceed the app ceiling. Stable state has equality; recovery may
overcharge temporarily but must never undercharge.

#### Versioned room-budget protocol

Each Room document stores a `budgetVersion` separate from the user-visible
mutation `seq`. A rejected or interrupted budget attempt advances the budget
version without consuming a mutation sequence. While an attempt is incomplete,
the document also stores:

```text
pending = {
  targetBytes,
  appCap,
  mutation: { key, value, wire, now } // present only for growth
}
```

The enclosing document's `budgetVersion` is the pending version. A pending
operation with `mutation` is growth; one without it is release. The format does
not persist duplicate version or phase fields that could disagree during
recovery.

The pending operation and its immediate recovery alarm are persisted or removed
in the same local storage transaction. Every Room PUT and DELETE runs under
`blockConcurrencyWhile`, which makes the dense sequence and whole-document
mutation exact under v0.4's concurrent event model; the pending state makes a
cross-cell wait and finite reset safe.

The coordinator stores an aggregate allocated total plus one point-addressed
record per room:

```text
{ version, allocated, target }
```

A replay is granted exactly when `target == allocated`; storing a separate
boolean would create two representations of the same decision.

Its `decide(room, version, targetBytes, appCap)` transition is one local
transaction:

1. An older version is stale and changes nothing.
2. The current version is an idempotent replay only when `targetBytes` equals
   `target`; it derives and returns the persisted decision.
3. Anything other than the next version is a protocol error.
4. A target no larger than the current allocation is always granted, even if an
   operator lowered the cap below current usage.
5. Growth is granted only when replacing the room's allocation with the target
   keeps the aggregate at or below `appCap`.
6. Granted and refused decisions both persist the version and target. A refused
   replay can therefore never become granted later because capacity changed.

`appCap` is persisted with the Room's pending operation so alarm recovery replays
exactly the original decision. A replay of the current version and target returns
the persisted 200 or 507 outcome even if the caller supplies a different cap.
Older versions, skipped versions, and the same version with a different target
return 409 without changing state. Malformed versions or targets return 400.

A zero-byte allocation record is retained as a version fence against delayed
older calls.

Mutation order depends on the byte delta:

- **Growth: reserve, then commit.** The Room transaction advances the budget
  version, stores the complete pending mutation, and arms its alarm. It then
  awaits `decide`. Refusal clears the pending operation without changing KV or
  `seq`. A grant lets one Room transaction apply KV, bytes, timestamp, and
  `seq+1`, then clear the pending operation and alarm. The allocation is never
  below actual bytes.
- **Shrink: commit, then release.** One Room transaction applies KV, bytes,
  timestamp, and `seq+1`, advances the budget version, stores a pending release,
  and arms its alarm. The committed mutation may return success immediately;
  `decide` is attempted in the same turn and the alarm retries it after a
  transient failure. This can delay capacity reuse but cannot undercharge the
  Room or turn a committed user mutation into an error response.
- **Equal-size mutation.** The Room commits locally and increments `seq`; its
  exact allocation does not change, so no coordinator call is needed. Deleting
  an absent key follows this path and still consumes a sequence.

The alarm replays `pending` before any later mutation. It re-arms itself before
an outbound call. On a transient failure it leaves the durable operation in
place and schedules another attempt after a bounded one-second delay, preventing
a tight durable-alarm loop. A pending growth replays the persisted coordinator
decision and either applies or clears the exact saved mutation. A pending
release replays the release and clears. `(room, budgetVersion)` is the internal
idempotency key, so callers need no operation token and delayed calls cannot
overwrite newer accounting.

The runtime output gate is part of this proof. A cell-to-cell decision cannot be
observed before the Room's pending state is durability-proven, and its response
cannot be observed before the coordinator decision is durable. Output gating
does not replace the pending operation, version fence, local transaction, or
recovery alarm.

Room creation performs a serialized coordinator preflight. That decision is the
creation's byte-admission linearization point: a sibling growth serialized after
it may fill the final byte without retroactively invalidating the earlier empty
room. If the app's allocation is already at the cap when the preflight runs, it
returns 507 before the empty Room record is created. It records the soft creation-ledger row before the Room document, so an
unavailable ledger cannot leave a persisted room whose ID was never returned.
A failed Room commit may leave one conservative ledger row until its normal
window expires. The creation-rate decision remains a soft service-layer gate;
the byte ceiling remains hard.

#### Upgrade and conformance

Legacy Rooms adopt the versioned protocol lazily. A document without a budget
version reads as version zero, and its first growth charges the room's full
absolute target through the normal decide path, so the coordinator's aggregate
converges toward exactness as rooms are touched; until then the app ceiling is
enforced against the touched subset, which can only under-count, never block
retained data. A value with no stored text (a room written before the relay
kept one) is encoded from its bytes wherever it is read, so its snapshot,
frames and whole-room GET still agree. There is no offline Room
reconciliation pass.

The conformance cases cover round-trip, reserved
object-property keys, cross-room and cross-app isolation, nonexistent-room
shape, room byte/key ceilings, exact serial and concurrent app ceilings,
immediate cross-room capacity release, creation refusal at a full app, creation
ledger behavior, and dense sequences. Deterministic Worker tests additionally
sabotage every durable boundary and replay accepted, refused, stale, reordered,
and same-version/different-target coordinator calls.

---

## Worker-backed metadata storage (production)

The production metadata adapter is a Worker reached over cluster-internal
HTTP. Each named cell owns a private SQLite database, and the runtime fences its
ownership and durability. The public Go service remains
the translation layer: it owns SSH/HTTP policy and calls service ports whose
Worker adapters translate to Worker requests.

### Cell taxonomy

Four active classes are permanent because class names participate in stored
identity:

- **Identity**, one per owner: quota entries, listing summaries, first-seen,
  durable intents, and the keygate reverse index. Each paste's entry is its own
  stored value (`entry:<slug>`), so a write costs one entry and no owner's index
  outgrows a value's size limit. Cells written before kept every entry in one
  value; reads take both layouts, a keyed entry winning, and the move to keyed
  writes ships separately from the reads, so either release rolls back to the
  one before it.
- **Paste**, one per app slug: paste row, per-version keys, claim, the app-scoped
  room creation and byte-budget coordinator, and the app's VAPID key pair. Room accounting works without a
  paste row, so a static site can own rooms under the same slug.
- **Room**, one per `(app slug, room UUID)`: room document, dense sequence,
  pending budget operation, push subscriptions, schedule and send counters, the
  shared alarm, and hibernatable sockets.
- **Subnet**, one per source network: Sybil-admission rows.
- **Feed**, one cell named `changes`: which apps changed and when (see "Change
  feed and room index").
- **Turn**, one cell named `turn`: the TURN key's egress reading, the hour's
  issuing counters and each unexpired credential's username and expiry (see
  "TURN relay credentials").

The deprecated `IntentLog` class remains only so the original migration stays
resolvable. No request routes to it, but it keeps a binding (`INTENT_LOGS`), so
that a cell left over from the original migration can still activate.

Paste artifact state and app-room accounting are distinct logical aggregates
co-located in one physical cell because both are addressed by the app slug. This
reuses the existing permanent class and avoids a second app-slug coordinator;
room methods do not depend on a paste row.

An operator tool may reach a Paste cell by id over a runtime's `/do/<cell>`
route. Such a route takes no path after the cell, so the op is named in an `op`
query instead (`/do/Paste:<id>?op=get`, `?op=versions`); a path that names an
op wins over the query.

Two read-only Paste ops answer a read without handing out the row:

- `resolve` (`GET /paste/resolve?slug=&path=`, plus `raw=1` and `files=1` for
  the `?raw` and `?files` flags) runs the read rules ("Serving a directory",
  "SPA fallback (route vs. asset)", "Knowledge bases") against the row.
  `path` is the request path, percent-decoded once, starting with `/`; any
  other is 400 `invalid-path`. The answer is `{found: false}` without a row,
  `{status: "failed"}` for a pending or failed document at its root, or
  `{action, kind, updatedAt, uploadId}` with, by action, the served entry's
  `{key, contentType, size}`, the `shell` whose template renders (with a
  document's `title` when it has one, see "Link-preview title"), or a
  knowledge base's `files` in byte order. `action` is one of `html`, `shell`,
  `raw`, `file`, `kbshell`, `kbraw`, `files` and `notfound`. A manifest that
  fails to decode reads as none (see "Entries without an object key").
- `exists` (`GET /paste/exists?slug=`) answers `{exists}`: whether a row is
  present, whatever its status.

Neither carries the owner identity, the name, the generation, or any version
but the served one.

### Layout migration

A cell written by an older release may hold a layout the current one only
reads: an Identity cell's single `entries` value (current: `entry:<slug>`
keys), a Paste cell's single `versions` value (current: `ver:<n>`, one
manifest key per version, and `maxVer`), a Room cell's five keys `meta`, `kv`,
`wire`, `bytes` and `seq` (current: the `state` document). Every class answers
two internal ops that move a cell between them:

- `migrate` rewrites the cell's legacy data into the current layout in one
  transaction and answers `{empty, changed, conflicts, unconvertible}`. It
  deletes nothing: each legacy value moves to the key `legacy-kept:<key>`, and
  a marker `legacy-migrated:<layout>` records what the migration created, so
  `restore` puts the cell back exactly as it was. A second `migrate` finds
  nothing to change. A keyed entry already present wins over the legacy value
  of the same slug, as on read. If a kept key already exists the layout is
  listed in `conflicts` and nothing is written. A cell holding no stored value
  at all answers `empty` and nothing is written, so the op never gives a cell a
  stored form.
- `restore` reverses a migration, answering the same shape.
- `legacy` (a read) answers `{empty, values}`: each legacy key the cell holds
  and its value, for an operator's export before a sweep. It writes nothing.

`unconvertible` counts, without writing, what a migration cannot make current:
index entries without a generation, and versions without an upload id (only
the paste cell knows the one, and the other names blobs a migration cannot
move). A Room cell holding legacy keys but no `meta` and no `state` is no room
and is left alone.

The internal router takes the three ops for any class at `POST /migrate/run`,
`POST /migrate/restore` and `POST /migrate/export` (the `legacy` read) with `{class, id}` (`class` one of `identity`, `paste`,
`room`; `id` the cell's object id), under the admin scope. An invalid body or
id is 400; the route addresses an existing id and never names a new cell.

### Change feed and room index

An operator's usage scan reads what changed since its last run instead of
every cell. Two records make that possible, both written where the change
already happens, and both best-effort: a failed record never fails the write,
and the scan keeps a periodic full pass as the backstop that catches anything
they missed. The one exception is a push schedule with items, which no later
pass would pick out: its PUT marks the room changed first, and stores nothing
when it cannot. The schedule also records when it was written
(`scheduledAt`).

**Room index.** Each app's Paste cell keeps `roomIndex:<room UUID>` →
`{createdAt, touchedAt}` for every room of the app. `roomcreated`, which every
room creation calls whether or not a room ceiling applies, adds the room;
`roomdecide`, which every write that changes a room's byte size calls (growth
and shrink alike), sets `touchedAt` to now; so does `roomtouched`, which a
push schedule with items calls; `roomremoved` drops it. Any other write that
leaves a room's size unchanged does not touch it. A room older than the
index enters it on its next size change, or through `roomindexadd`
(`{rooms: [{room, createdAt, touchedAt}]}`, at most 1000), which adds only the
rooms the index lacks and answers `{added, present}`, so a repeated or
interrupted backfill is harmless. `roomindexdrop` (`{rooms: [room UUID]}`, at most
1000) removes those index entries and nothing else, no room and no bytes,
answering `{dropped}`; it is for entries that name no reachable room. `GET /paste/roomindex?slug=&since=<ms>`
lists, in key order, the entries whose `touchedAt` is at or after `since`, as
`{rooms: [{room, createdAt, touchedAt}], next}`; at most 1000 keys are walked
per page and `start=<next>` resumes.

**Feed.** The `changes` cell holds `{slug, kind, at}` entries, kept 8 days:

- `paste`, whenever a request or alarm on a Paste cell changes what a reader of
  its row or quarantine could see (compared before and after, at the cell's
  entry, so every write path is covered);
- `rooms`, when one of the app's rooms is created or touched, at most once per
  10 minutes per app.

`GET /feed/since?at=<ms>` answers `{entries, next}` oldest first, at most 1000
per page, `start=<next>` resuming. A deployment without the `FEED` binding
records nothing. No write waits for its feed entry: the feed is one cell for
the whole deployment, so the entry is sent once the write has answered. Cost: one feed write per paste change, and at most six an
hour per app with room activity.

### The publish route

`POST /publish/paste` commits a new paste in one request. Its body is
`{row, generation, fingerprint, intentId, userCap, now, pod?}`: the row names
the slug and the owner, and the route addresses both cells from it, so a
reservation can never name one slug while its row names another. It runs the
same three cell ops a caller could send one at a time:

1. `reserve` on the owner's Identity cell, with the intent derived from the
   body; when `pod` is present (a link id, `""` for none) the same commit
   checks it against the owner's pod link;
2. `put` on the slug's Paste cell, sent a second time when the first gets no
   answer, which the cell replays for the same generation and fingerprint;
3. `confirm` on the Identity cell.

Every guarantee of those ops holds unchanged, and so does every record they
write (the change feed's `paste` entry among them). The answer is
`200 {active}`, the owner's charged total after the create, or the refusal
the failing op gave: `507 over-quota`; `409 slug-taken` (from the reserve, or
from a put whose slug another paste holds or whose create recovery already
aborted, its charge then released); `409 pod-moved {pod}`, naming the owner's
link, with nothing written; `413 version-too-large`, its charge released. A
put that never answers is `502 put-unanswered` and a refused confirm `502
confirm-refused`: the durable create intent then settles the paste, as it
does for any create interrupted between cells. An unanswered confirm is a
committed paste, which recovery confirms. A caller does not resend a publish
whose answer it lost: if that create completed, the resend reads as a taken
slug. Only the full token reaches the route.

The separate ops stay served, so a `hostthisd` older than the Worker keeps
creating pastes. A release deploys the Worker before `hostthisd`, which then
requires the route.

### Concurrency and local atomicity

A v0.4 cell may serve several fetches concurrently. Local storage-shaped awaits
remain in the same input turn, while a real cell call or fetch opens an
interleaving point. Code must not rely on the phrase "one event at a time."

A same-cell invariant uses one local commit. Pure grouped puts use one
`storage.put(Map)`; transitions mixing puts and deletes use
`storage.transaction()`. The identity reserve/confirm/release and paste
put/append/delete-version transitions therefore expose either their complete old
state or complete new state after a stop, never a partial combination.

The Room's app-byte protocol is the only path that intentionally spans cells.
It persists a versioned pending operation before the outbound call and uses
`blockConcurrencyWhile` only around that bounded state machine. The protocol is
specified under "Room storage."

### Moving cells between runtimes

A deployment moves between runtimes (celld and Cloudflare Workers) by copying
each cell whole. Every cell class answers four internal paths on its own
`fetch`, which the Worker's router never forwards, so only code holding the
class binding reaches them:

- `GET /__cell/name` answers the name the cell was addressed by, as the
  runtime reports it (`state.id.name`), or `null` when it does not.
- `GET /__cell/image` answers the cell's every key-value entry and its alarm
  time as JSON: `{ format: "hostthis.cell-image", version: 1, kv: [[key,
  value], ...], alarm: <epoch ms> | null }`. A value JSON cannot carry (bytes, a
  `Date`, a `Map`) travels tagged and comes back as the same type:
  `{ "$t": <type>, v }` for `undefined`, a non-finite number or `-0`, `bigint`,
  `date`, `map`, `set`, `bytes` (a `Uint8Array`, base64url), `buffer` (an
  `ArrayBuffer`), and `view` (any other typed array or a `DataView`, named in
  `k`); a plain object that owns a `$t` key travels as `object`. A value of any
  other type fails the image with 500 `unsupported-value` naming its key, so no
  entry is ever dropped.
- `POST /__cell/restore` applies an image to a cell that holds nothing, sets
  its alarm (a time already past fires at once), and answers
  `{ restored: true, entries: <n> }`; a cell that holds anything answers 409
  `{ restored: false, reason: "not-blank" }` and is left as it was. A malformed
  image answers 400 `invalid-image` before any write. The entries and the alarm
  commit in one transaction, at most 128 entries per put, so a write the
  storage refuses answers 500 `restore-failed` and leaves the cell blank.
- `POST /__cell/disarm` deletes the cell's alarm and answers `{ alarm: <epoch
  ms> | null }`, the time it was set for. A mover disarms the original before
  restoring its copy with that alarm, so a scheduled push never fires from
  both. Entries are untouched.

A Room cell answers a fifth, which retires a copy a move left under a name
nothing addresses:

- `POST /__cell/clear` takes `{ name }` and drops every entry and the alarm of
  the cell, answering `{ cleared: true, entries: <n> }`. It acts only when the
  Room namespace maps `name` to this cell's own id (the runtime reports a cell
  no name, so the id is the proof); otherwise it answers 409 `{ cleared: false,
  reason: "name-mismatch" }` and leaves the cell as it was. A body without a
  name answers 400 `invalid-name`. Every other cell class answers 404.

A cell too large for one image (a site with hundreds of versions holds tens of
megabytes of manifests, past what one isolate can hold as JSON) moves in parts:

- `GET /__cell/image?start=<key>&limit=<n>` answers a page: the entries whose
  key sorts at or after `start`, in key order, at most `n` of them, the alarm,
  and `next`, the first key the page leaves out, or `null` at the end. Without
  the parameters the image is the whole cell and `next` is `null`. Pages
  describe one state only while nothing writes to the cell, so a mover pages a
  frozen copy.
- `POST /__cell/restore` takes an image carrying `part: { id, index, count }`.
  Index 0 needs a blank cell, as a whole image does. Every later index needs
  the cell to be mid-restore of the same `id` and waiting for that index,
  otherwise 409 `out-of-order`. A part whose entries include a key the cell
  already holds answers 409 `overlap`. Each part commits in one transaction;
  every part before the last also records the progress under the reserved key
  `__cell:restore`, and the last removes it and sets the alarm (only the last
  part's alarm counts). The answer adds `part` and `complete`. A failed part
  leaves the cell where the previous part left it, so a retry of that part
  resumes the move.
- Until the last part lands the cell serves whatever it holds, so a mover sends
  the entries a cell's reads start from (a paste's `row`) in the last part.

The routes carry no token of their own: they are unreachable through the
Worker's public router. Subnet cells hold only a rolling admission window and
are not moved.

### Input and output gates

The input gate keeps storage-shaped awaits in one local turn, but it opens on
outbound cell calls. The output gate holds HTTP responses, cell-call responses,
queue delivery, and WebSocket sends until relevant local durability is proven.
It does not execute an unowned promise, combine several local commits into a
transaction, or create a distributed transaction. Every asynchronous operation
must be awaited or owned by `state.waitUntil`, and every multi-key invariant
must still use one local transaction or batch.

### Worker deployment generations

The fleet reads `deploy/current.json` periodically and can adopt it immediately
through the release-matched operator reload endpoint. Adoption does not restart
the node. New requests use the new Worker generation, existing requests finish
on the old generation, and resident Room cells move at safe points with their
storage and hibernatable sockets. Adjacent generations can call each other, so
an application release must keep its internal cell protocol compatible for the
old-generation residency window.

A failed generation build leaves the prior deployment serving. Hot adoption is
used only when adjacent Worker generations preserve the internal protocol during
the residency window.

### Binding fit

Hostthis keeps its domain cells rather than forcing v0.4's partial service
bindings into different semantics:

- Workers KV does not provide the compound exact quota and ordered mutation
  transitions owned by Identity, Paste, Room, and Subnet.
- Queues and Workflows are asynchronous and cannot decide a synchronous room or
  upload admission response.
- R2 does not replace the provider-neutral BlobStore contract. It backs one
  adapter of that contract (the Worker blob backend), and compression, keys,
  and lifecycle stay in `hostthisd`.
- Service bindings do not remove hostthis's app/room protocol or public policy
  boundary.

The unified peer tunnel is a runtime transport improvement. It replaces no
hostthis adapter or domain rule.

### Blob and operational boundaries

Paste and site payloads live in the `PAYLOADS` bucket, reached
through the Worker's stateless `/blob` routes
(see "Blob storage backends"). No cell reads or writes them: `hostthisd` writes
and deletes payload bytes around its metadata calls, and the byte routes run in
the Worker outside any cell. Room values are small mutable metadata and remain
in Room cells.

The Worker's public surface
serves all public content (see "Public and internal hosts"); `hostthisd`
serves only the apex landing page beside it. The Worker's internal routes accept an optional shared token: when the Worker
has `HOSTTHIS_WORKER_TOKEN` set, every route except `/healthz` (the cell
routes, `/blob`, and the room join) requires `Authorization: Bearer <token>`
and answers 401 without it, compared in constant time. `hostthisd` sends the
header when its own `HOSTTHIS_WORKER_TOKEN` is set. A deployment whose Worker is
reachable only inside its cluster may leave both unset and rely on
NetworkPolicy; a Worker reachable across the internet sets both, and a Worker
with a public apex (below) must set the token. "Internal credentials" below
describes the narrower tokens, the address list for the full one, and how a
token is replaced without an interruption. Worker health and runtime health are
separate: `/healthz` checks the hostthis Worker, while
`/.well-known/worker/health` is the node lifecycle probe.

### Public and internal hosts

The Worker has two routers. The internal router is everything above: the cell
routes, `/blob` and the room join behind the optional token, and `/healthz`.
The public router answers the public hostnames. Which router a request reaches is
decided from its host, before any path is looked at.

An app's host is `<slug>.<apex>` unless `HOSTTHIS_SLUG_HOST_SUFFIX` names a
flat suffix: with `-staging.example.com`, apps are served at
`<slug>-staging.example.com`, one level under the zone, where a single-level
wildcard certificate covers them. The apex keeps its own pages and SSH. A
nested `<slug>.<apex>` is then no app's host. hostthisd takes the same setting
for the URLs it prints, the Worker for routing, room origins, purges and the
pod address check.

`HOSTTHIS_APEX_ALIASES` names other hosts for the apex, for a deployment
reached by more than one name (a short name and its full one). The Worker
reads such a host as the apex before classifying it, so it serves the apex's
pages, path-mode pastes included. Only the names themselves: a host under an
alias is not under the apex. hostthisd prints the apex.

`HOSTTHIS_SITE_NAMES` (`<name>=<slug>,...`) gives an app a fixed name:
`<name><suffix>` serves that slug's app exactly as `<slug><suffix>` does, for
an app meant to keep one memorable address while it is redeployed in place. A
name is one DNS label that does not parse as a slug, so no generated or
claimed slug can ever take it (the slug alphabet has no `l`, `o`, `0` or `1`,
and a name of any other length never parses); an entry that breaks a rule is
skipped with a warning. Reads under a name are keyed and purged as the slug's
own host, the pod address check refuses a name's host as it does a slug's,
and a room checks the page's origin against the name it was opened on. The
name never appears in hostthisd's output; the slug's own URL keeps working.

`HOSTTHIS_INTERNAL_HOSTS` (comma separated hostnames) names the only hosts the
internal router answers on. A listed host is internal even when it is under the
apex or looks like an app's flat host, and every other host that is not public
answers 404 whatever it carries. This lets a deployment serve the internal
router on a name of its own zone, where the zone's firewall rules apply, and
nowhere else. Unset or empty, every host that is not public is internal. It has
no effect without `HOSTTHIS_APEX_DOMAIN`. Pick names that do not parse as a
slug.

`HOSTTHIS_APEX_DOMAIN` on the Worker turns the split on. Unset or empty, the
Worker runs only the internal router, exactly as above, whatever the Host and
headers, and serves nothing public (see "Real-time room relay" for its Room
cells in that mode). Set, each request is classified in this order:

1. **Public host.** A request whose host is not listed as internal and is the apex or any name under it
   (`<apex>`, `<slug>.<apex>`, `www.<apex>`, `a.b.<apex>`), or an app's host
   under a flat suffix (below), goes to the public router, whatever its path, query, method or headers, a valid token
   included. Nothing a public request carries reaches the internal router or
   the payload bucket, and it reaches a cell only as values the public router
   parsed (below).
2. **Unlisted host.** With `HOSTTHIS_INTERNAL_HOSTS` set, a request whose host
   is neither public nor listed answers 404.
3. **No token, no internal router.** With `HOSTTHIS_WORKER_TOKEN` unset or
   empty, every other request, `/healthz` included, answers 503: a Worker with
   a public surface never runs an open internal router.
4. **Forwarded.** A request carrying `X-Hostthis-Forwarded-Host` and a valid
   token goes to the public router as if addressed to that host. The header is
   read only after the token check, so it gives a caller nothing the token did
   not already give. A forwarded host that is not a well-formed hostname
   (dot-separated labels of letters, digits and hyphens) equal to or under the
   apex answers 400. Without a valid token the header is ignored and the
   request is internal (401, or `/healthz`). A forwarded request's client
   address is the `X-Hostthis-Client-IP` header, trusted for the same reason;
   a direct request's is never read from it.
5. **Internal.** Everything else reaches the internal router, unchanged.

Hosts compare after normalization: lowercase, no port, no trailing dot. The
apex value is normalized the same way, so `Example.COM.:443` names
`example.com`.

The public router first normalizes the request, as Go's `ServeMux` does, for
every request: a malformed percent escape is a 400;
`/_hostthis` without its slash is redirected 307 to `/_hostthis/`; a path that
cleaning changes (a doubled slash, a `.` or `..` segment; a trailing slash is
kept) is redirected 307 to its cleaned form with the query kept; and the path
is percent-decoded once. Cleaning works on the escaped path, as `ServeMux`'s
does, and the `Location` is that cleaned escaped path: an escaped `/` or `\`
stays escaped (`/%2Fevil.com//` redirects to `/%2Fevil.com/`), so the
`Location` never starts with `//` or `/\` and never leaves the host. On every
host it then answers the renderer assets under `/_hostthis/` and `/healthz`
and `/readyz` (see "The public surface").

It serves an app on a slug host, `<slug>.<apex>` whose one label parses as a
slug, and, with `HOSTTHIS_URL_MODE=path` (dev and tests only; `subdomain` is
the default), under `/p/<slug>/` on the apex host. An app's rooms API, room
push and room WebSocket (`/api/rooms[/...]` and `/api/push/key`, see "Rooms",
"Real-time room relay" and "Room push") come first; every
other path is the app's read path (see "The public surface"). It builds every
cell request from parsed values: the slug from the host or the path-mode
prefix, the room from the parsed UUID, the key or read path from the decoded
path, the read flags from the parsed query, and a body it decoded, checked and
encoded again. Neither the client's URL nor its query, headers or body reaches
a cell, so no request can choose a cell op. Its other Worker settings are
`HOSTTHIS_PUBLIC_SCHEME` (the push `sub`) and `HOSTTHIS_CLIENT_IP_SOURCE`
(the room creation limit's client address, see "Quota and abuse"), and the
`HOSTTHIS_TURN_*` settings (see "TURN relay credentials"). With
`HOSTTHIS_CLIENT_IP_SOURCE` unset, or naming neither `cf-connecting-ip` nor `xff-rightmost`, every direct
client shares one room creation bucket: requests are still served, and the
first direct public request an isolate sees logs one warning naming the
variable. A forwarded request carries its own client address, so it never
warns.

Every other request answers 404 with `404 page not found`,
`Content-Type: text/plain; charset=utf-8` and `X-Content-Type-Options:
nosniff`. The apex `/` is one: the landing page is `hostthisd`'s, and so are
its apps page and notes for agents (`/apps.html`, `/apps`, `/llms.txt`, `/AGENTS.md`); the
front door routes those apex paths to it (see "Apex landing page"). The apex `/_solid/` paths
are the one exception (see "Pod storage"): the apex is not behind the edge,
since SSH answers on it, so `hostthisd` forwards them to the Worker as
forwarded requests for the apex. The Worker never redirects between schemes;
that is the front door's job.

### The public surface

With an apex set, the Worker answers every paste and site read. `hostthisd`
serves none: a deployment routes its public hosts to the Worker (a Workers
route, or forwarded mode), apart from the landing page's three apex paths.

The URL parser resolves `.` and `..` segments (`%2e` included) before the
Worker sees the path, so such a request is served at the resolved path.

**The read path.** Reads answer GET and HEAD; any other method gets `405`
with `Allow: GET, HEAD`. Each request makes one call to the slug's Paste cell,
the read-only `resolve` op, built from parsed values only: the slug from the
host (or the path, in path mode), the decoded path, and the `raw` and `files`
flags. The flags are read as Go's `URL.Query().Has` reads them: pairs split on
`&`, a pair holding `;` dropped, keys percent-decoded, any value (`?raw`,
`?raw=0` and `?r%61w` all ask for raw bytes). The client's URL and query are
never forwarded. The answer maps to a response by its
case:

| answer | response |
| --- | --- |
| no row, `notfound` | 404 |
| `failed` | 410 error page, `no-store` |
| `html`, `raw`, `file`, `kbraw` | 200, the stored bytes, ETag the entry's validator (`sha256-<digest>` when it has a digest, else its key, plus its offset when packed), `Content-Length` the entry's decoded size when it has one |
| `shell`, `kbshell` | 200, the kind's shell with its CSP and title, ETag the shell version, plus `-t` and 16 hex digits of the title's SHA-256 when titled |
| `files` | 200, the sorted path list as `json.Encoder` writes it, ETag `files-<upload id>` |
| a kind with no shell | 500 `unsupported kind` |
| a metadata or blob failure | 500 `internal error` |

Opening an object in the payload bucket is tried up to three times (after
50 ms, then 200 ms) while the bucket fails the call, before any byte is sent;
each retry logs a warning. An object that is not there is not retried. Once a
body is flowing, an error ends it.

Content responses carry the sandbox headers (see "HTML sandboxing"),
`Cache-Control: public, no-cache`, `ETag` and `Last-Modified`, and answer
conditional requests before any payload is read (see "Cache-Control
posture"; a file under a declared prefix is the exception, see "Immutable
paths"). Raw bytes take the kind's raw type (`text/plain; charset=utf-8`
when it has none), a site or knowledge base file its stored type
(`application/octet-stream` when empty). Every 500 is bare:
its text with `Content-Type`, `X-Content-Type-Options: nosniff` and
`Cache-Control: no-store`, no sandbox headers or validators. It logs one
warning naming the slug and the cause, and nothing else (see "5xx
observability on the read surface").

**Byte ranges.** A stored-bytes response (`html`, `raw`, `file`, `kbraw`)
whose entry records its decoded size answers single byte ranges, since media
players (iOS Safari's `<audio>` and `<video>` among them) refuse to play from
a server without them. Such a response carries `Accept-Ranges: bytes`. After
the conditional check, a `Range` header of exactly one `bytes=` spec
(`a-b`, `a-`, or `-n`) is served as:

- `206` with `Content-Range: bytes a-b/size` and `Content-Length` the
  range's length, the end clamped to the last byte;
- `416` with `Content-Range: bytes */size` and no body, when `a` is at or past
  the end or `n` is zero.

Any other `Range` (several ranges, another unit, a malformed spec) is ignored
and the whole body is a `200`, as is a `Range` sent with an `If-Range` that is
not the response's ETag. An entry without a recorded size ignores `Range`.
The stored object is decoded from its start and the bytes before the range
are discarded, so a range costs decode time up to its end. Only a range that
reaches the last byte can still be failed by the frame checksum.

The bytes stream from `PAYLOADS` through a check of the at-rest magic and a
zstd decoder (see "On-disk format"), never held whole: libzstd's decompressor
compiled to WASM, vendored with its build in `worker/vendor/zstd`. It decodes
only as the client reads, at most 128 KiB per step, refuses a frame whose
window exceeds 8 MiB before allocating it, and verifies the frame checksum.
Each isolate reuses up to four idle decoder instances; WASM memory never
shrinks, so an instance whose memory grew past 16 MiB (a frame with a window
of several MiB) is dropped when its decode ends instead of kept idle.
The first chunk is decoded before the response starts, so a missing object, a
missing magic or a damaged frame header is a 500. Damage found later (the
checksum sits at the end of the frame) errors the response's body stream and
logs one warning naming the slug. A GET of stored bytes whose entry carries a
`DecodedSize` (see "On-disk format") states it as `Content-Length`, held to
it by the runtime's `FixedLengthStream` where it has one. Decoded bytes that
would run past that size, or end short of it, are damage too, and the chunk
that would run past is not sent. The chunk that completes the size is sent
only once the stream has ended cleanly (the decoder verifies the frame
checksum after its last output), so damage found at the checksum also leaves
the body short. A body that ends early either aborts the connection or ends
short of its `Content-Length`, and no client takes it for whole. An entry
without a decoded size (none, 0 or negative, whatever its `Size`; a missing
field decodes as 0, as Go reads it) streams without a `Content-Length`. Its
damage found after the headers still errors the body stream and logs, but a
runtime may end a chunked response cleanly when its body errors (Cloudflare
does), so there a damaged body can read as whole: only the decoded size
guards against that. Shells and file lists are generated and carry none. A
HEAD never opens the object.

**Renderer assets.** On Cloudflare, the build's static assets answer every
known `/_hostthis/<name>` before the Worker runs. A request that reaches the
Worker resolves the name by the path's last segment, so
`/_hostthis/mdshell/md.js` serves `md.js`; an unknown name is the 404. A name
too large for static assets (listed in `static-r2.json`) streams from
`PAYLOADS` at `static/<shell version>/<name>`, stored as is; so does every
asset when the Worker has no `ASSETS` binding. Either way the response carries
the asset's Content-Type and `public, max-age=31536000, immutable`. Assets
answer GET and HEAD, and a HEAD reads nothing. The static assets layer
answers a known name on every host, the internal endpoint's included, with a
validator of its own (an `ETag`), and answers any other method with a 405 of
its own, without `Allow`.

Also:

- Reads and assets answer only GET and HEAD (405 otherwise).
- A HEAD never opens the object, so a damaged object is 200 to HEAD, 500 to
  GET.
- `If-None-Match` compares weakly (RFC 9110): an edge that compresses a
  response turns its ETag into `W/"..."`, which must still match.
- A stored kind with no shell is a 500 even to a conditional request.
- Hosts compare lowercased, and in path mode `/p/` is served only on the apex
  host.

**Caches.** Both are decorators around the read path, wired at the entrypoint,
off unless configured, and used only where the runtime has a Cache API
(see [CELLD.md](../CELLD.md) for one that always misses):

- `HOSTTHIS_EDGE_CACHE_TTL_S` (default `0`, off) caches whole read responses
  in the data center's cache. An entry's key is on the public host, so a
  hostname purge of the slug's host reaches it (in path mode, so does a prefix
  purge of `<apex>/p/<slug>`), and names only the build and what the read
  path answers from: the decoded path and the `raw` and `files` flags as
  parsed. Any other query shares the entry, so a client's random query
  neither adds an entry nor misses. The build is a hash, made when the bundle
  is built, of the Worker's code and the shells: a deploy starts a fresh key
  space, so a deploy that changes shells, or how any read is answered, takes
  effect at once, with no purge. An unconditional GET that misses fills it:
  the stored copy carries `Cache-Control: public, max-age=<ttl>` and
  `Cache-Tag: <slug>`, while the
  client gets the browser headers. A hit answers GET, HEAD and conditional
  requests (the cache answers `If-None-Match` and `If-Modified-Since` with a
  304 itself, by RFC 9110's rules, and a `Range` with the part asked for)
  without a cell call or a payload read. A stored response that states its
  length keeps it, so a hit carries `Content-Length` as a miss does. A hit
  reaches the client with `Cache-Control: public, no-cache` (a file declared
  immutable keeps its own, see "Immutable paths"); a 304, or the
  answer to a HEAD, carries no body. A conditional request, a range request
  or a HEAD that misses goes to the read path and fills nothing. Only a `200` with the
  content posture is stored, the 404 for a missing path of a slug that exists
  (bare, or the site's `404.html`), and a quarantined slug's 404: never a 5xx,
  the 404 of an unknown or deleted slug, or the failed page. A quarantined
  slug's 404 is stored for the TTL, and the host purge a release queues drops
  it; an unknown slug's is not stored, so a new paste is served at once. A
  document answers only at its root, so its first 404 off the root is stored
  for the slug and answers every other path off the root: a scan of many
  paths makes one cell call. A missing path's
  404 is stored for 60 s at most (less when the TTL is), reaches the client
  with the headers a miss gets, and stays a 404 whatever conditional or range
  the request carries. So repeated requests for a missing file make one cell
  call a minute per data center, and a write that adds the file is served
  within 60 s even if its purge is missed.
  A fill is capped by `HOSTTHIS_EDGE_CACHE_MAX_BYTES` (default 8 MiB): a
  response whose `Content-Length` (the entry's decoded size) is over it starts
  no fill, and one that states none (an entry without a decoded size) is
  abandoned once it runs past it. A generated answer (a shell, a file list, the
  failed page, an error) states its own byte length, on GET and
  HEAD alike. A write purges the slug's
  host (see "Active invalidation"), which also drops these entries; the TTL
  bounds a missed purge. A read that
  began before a write can still be filling when the purge lands, so a fill
  must end within 10 s of its read beginning (timed from before the read's
  cell call), and one that would end later is abandoned and stores nothing:
  the purge queue purges the slug a second time 15 s after each purge, and
  that second purge then finds every entry such a read stored.
- `HOSTTHIS_BLOB_CACHE_MAX_BYTES` (default `0`, off) caches the decoded bytes
  of each object whose entry carries a decoded size (`DecodedSize`) of at most
  that many bytes, keyed by the object key; an entry without one is not
  cached. A key never names different bytes, so these entries need no
  invalidation; they serve the miss right after a purge when the bytes did
  not change (a pin back to an older version). A decode that fails stores
  nothing.
- A cache that fails to answer is a miss, never an error.

A response stored while it streams to the client is split in lockstep: the
source is read only when both the client and the cache have taken the last
chunk, so neither copy is buffered whatever the client's pace. The client's
copy leads: a client that stops reading before the end cancels the source,
which stops the decoder and the payload read, and fails the cache's copy, so
no partial body is stored and no fill outlives its client. A fill that fails
leaves the client to read alone.
