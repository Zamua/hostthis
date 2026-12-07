# Payload storage

Part of the [hostthis spec](../SPEC.md).

## Persistence

**Pastes, sites and rooms persist indefinitely.** Nothing expires, there is
no retention window, and no operator setting controls one.

A retention window is not a setting that defaults off, because a disabled
feature costs what an enabled one does. Expiring content requires
time-ordered indexes, a periodic scan of each, and a sweep whose failure
modes are all destructive. That machinery is a standing hazard, and this
service has no use for what it buys.

What follows:

- **Storage only grows.** A paste is removed when its owner deletes it, and
  never otherwise. The quota is what bounds an identity, and it is now the
  *only* thing that does.
- **No clock affects correctness.** Nothing is a function of elapsed time, so
  no answer changes because a sweep did or did not run.
- **A link never dies.** Which is the property a paste service is for: a URL
  shared today resolves in a year.

The Sybil keygate still forgets: it admits a bounded number of new keys per
IP subnet per rolling window, and that window only means anything if old
entries are dropped. That is a rate limiter's sliding window, not content
retention - it stores no user content and deleting it would lock people out
rather than free space.

## Blob storage backends

Blob bytes are independent of metadata. The service uses one blob port,
implemented over the Worker's payload binding (below). The port has
three operations:

- `Put(key)` streams one object in.
- `GetReader(key)` streams it back out.
- `GetRange(key, offset, length)` streams one slice of an object, for a file
  stored inside a pack.
- `DeletePrefix(prefix)` deletes every object under a prefix. An absent prefix
  deletes nothing and succeeds.

Metadata stores object keys, never a provider URL or filesystem path, so
changing providers does not change the domain or metadata shape.

### Object keys: one prefix per upload

```
uploads/<upload-id>/<n>
```

- `upload-id` is a random id minted when an upload starts, before any bytes
  are written.
- `n` numbers the upload's objects from `0`: a document is `0`, and a site's
  objects are its packs and its unpacked files, in the order they are written.
- Each manifest entry stores its object key, so a reader never derives one. A
  version records its upload id, which is how a delete finds its bytes.
- The key carries no slug or generation. A site deploy stages every file before
  its slug is chosen, and a slug collision retries with the same staged files.
- Storage involves no hashing, and uploads share nothing: an identical
  re-upload writes new objects under new keys.

A stored file's ETag is `sha256-<digest>` when its entry records a digest, so
cache identity follows the bytes wherever they are stored; otherwise it is its
object key, plus its offset when it lives in a pack (see "Edge caching"). An
upload's objects never change, so both are stable validators.

### Site packs: small files share an object

A site deploy writes its small files into shared objects called packs, so the
number of object writes follows a deploy's bytes rather than its file count.
A site of hundreds of small files costs a handful of writes, not one per file.

- **Which files pack:** a file whose declared size is at most 1 MiB joins the
  open pack. A larger file is its own object, as before. The declared size is
  only the routing hint: the quota guard still meters the bytes actually read.
- **When a pack closes:** once its stored length reaches 8 MiB, the pack is
  written as one object and the next small file opens a new one. The last open
  pack is written when extraction finishes, before any metadata commits.
- **Member format:** each member is a complete at-rest blob (the magic, then
  its zstd frame), so a slice decodes exactly like a whole object.
- **The manifest entry** records `Key`, `Offset` and `Length` (stored bytes).
  An entry without a `Length` names the whole object, which is every entry
  written before packs and every unpacked file. Old sites need no migration.
- **Quota:** a packed entry's `CompressedSize` is its `Length`, the same
  stored bytes an unpacked file would charge.
- **Reads** fetch exactly the entry's slice with one ranged request, so a
  packed file costs the same single read as an unpacked one.
- **Staging spills to disk:** a pack is built in a temporary file and sent
  with its length, so memory does not grow with it.
- **Packs are never shared:** a pack belongs to the one version that wrote it,
  even when a redeploy carries one of its files (see "Redeploy reuse").

### Redeploy reuse

A redeploy does not store or charge again a file the site already holds, and a
client can skip sending it at all. There are no reference counts, sweepers, or
background state: a delete still names exactly the bytes it frees, in its own
commit.

- **Digest.** Every document and site file entry records `Digest`, the hex SHA-256 of its
  decoded bytes, computed as it streams in. Entries written before it have
  none and are never reused.
- **Base.** A redeploy is computed against the slug's head: its latest live
  version, which is not the served one when the URL is pinned. A redeploy
  reuses only from the base.
- **Reuse.** A file whose digest matches a standalone (unpacked) file of the
  base points at that object: nothing is stored, nothing new is charged. A file
  matching only a packed base file is stored again in this deploy's own pack,
  so a pack is never kept alive by another version.
- **Keep list.** An archive may hold `.hostthis-keep` at its top level or one
  directory down. Its directory IS the site root: the sent files are stripped
  to it (never by the shared-directory guess, which would misplace files sent
  from one subdirectory), and a sent file outside it refuses the deploy. It is
  never stored or served. Its first
  line is `base <n>`; each further line is `<digest>  <path>`, the format
  `sha256sum` prints, with paths relative to the site root. Each listed path is
  carried from the base: a standalone file by reference, a packed one copied
  server-side into this deploy's pack. The copy reads each base pack once and
  moves its members' stored bytes unchanged, so carrying a file costs no
  per-file read and no decode. The deploy is refused whole, with
  nothing published, when `base` is not the head (the error says which version
  is, and to run `have` again), a listed path is absent from
  the base or has another digest, a path is listed twice or is also in the
  archive, or a line is malformed (including `sha256sum`'s escaped form, a
  leading `\`). A base file neither sent nor listed is dropped. `.hostthis-keep`
  anywhere else is ignored and never stored.
- **`have <slug>`** (owner only; not found otherwise, shaped as any not-found)
  prints the head as a ready keep list: `base <n>`, then a `<digest>  <path>`
  line for each file with a digest and a path free of backslashes and
  newlines, sorted by path. `-o json` gives `{"base": n, "files": [{"path",
  "digest"}]}`.

**Why deletes stay local.** Reuse reaches only the head, and a key absent from
the head is never picked up again. So the live versions referencing any object
are one unbroken run, starting at the version that stored it. Deleting a
version therefore needs only its live neighbours: the previous live version
*p* and the next live version *n*.

**The Paste cell decides both checks in its single transaction**, so nothing
coordinates across machines:

- An append that carries `base` is refused with `base-moved` (409) unless
  `base` is the latest live version, and with `bad-reuse` (409) when any entry
  names an object outside its own upload prefix that is not a standalone object
  of the base. The service deletes its prefix and answers *the site changed
  while this deploy ran; nothing was saved, retry* (exit 1). It never rebases.
- A version delete frees the objects of *v* referenced by neither *p* nor *n*.
  An upload prefix is deleted whole when its version is deleted and neither
  *p* nor *n* references a key under it; that also clears staging strays no
  manifest named. Other freed objects are deleted one by one.

**Charge.** Each live version records a charge: the stored size of its objects
that its previous live version does not hold. The artifact's charge is the sum,
which is the stored size of its distinct live objects. An append adds the new
version's charge; a version delete recomputes the next live version's charge
against its new predecessor and releases exactly the freed bytes, which
`delete <slug> <ver>` reports as `freed`. A version written before this has no
charge field and charges its full size, which is exact because it shares
nothing. A version's `size`, shown by `versions`, stays its full logical size.

The first redeploy of a site written before digests is a full upload; every
redeploy after it can reuse.

### Deleting bytes

Metadata commits first, then bytes, so a read that starts after the commit
never follows a row to missing bytes. A GET that read the head before the
commit and opens an object after its prefix is deleted answers 500.

- **Delete a version:** commit the tombstone, then delete the prefixes and
  objects its receipt names (see "Redeploy reuse"); with no sharing, that is
  that version's `uploads/<upload-id>/`.
- **Delete a paste:** commit the removal, then delete each removed version's
  prefix.
- **The delete names its own bytes.** The metadata delete answers with the
  upload ids of exactly what it removed, taken inside the same commit and kept
  in its receipt, so a replayed request gets the same answer. The service
  never re-reads versions afterwards: once a slug is removed it can be
  re-created, and a later read could name the new owner's uploads.
- **A crash between the two steps** leaks that prefix but never breaks a read.

Nothing asks afterwards whether anything else still uses the bytes: the commit
already decided it from the version's neighbours, and nothing outside the slug
can reference them.

An upload that is definitively refused deletes its own prefix before returning
its error:

- an untar abort (bomb guard, unsafe entry, too many files, empty archive);
- a site insert refused (slug taken through every retry, over quota);
- a refused redeploy or update append (over quota, not found, version too
  large, another change still settling).

An ambiguous outcome keeps the bytes: a lost response, a transport failure, an
accounting conflict the cell keeps pending, or any answer the metadata adapter
does not positively identify may still publish the version, and deleting its
bytes then would break a live read. A leak is always preferable to that.

The Worker adapter therefore maps only identified answers to the definitive
errors: an over-quota (507), too-large (413), or operation-pending (423)
status, a conflict whose body names `slug-taken`, `create-aborted`, or
`generation-mismatch` (the paste was replaced, so it reads as not found), and a
success answer stating `reason: "absent"`. Any other status or body, empty ones included, is an error
the service treats as ambiguous.

A process killed mid-upload leaks its prefix, and so does an ambiguous outcome
whose write never lands. Those rare leaks are accepted: there is no sweep.

### The Worker payload store

Each object is stored at `<key>` in the bucket the Worker's `PAYLOADS` R2
binding names.
`hostthisd` reaches it at `HOSTTHIS_WORKER_ENDPOINT` and needs no object-store
credential of its own. The Worker exposes three stateless, cluster-internal
routes, served outside any cell:

- `PUT /blob/<key>` streams the request body into the binding and answers
  204. The request carries the object's length as `Content-Length`.
- `GET /blob/<key>` streams the object back, or answers 404 when it is
  absent. The runtime sends a streamed body chunked, so the stored size
  travels in an `X-Blob-Size` header; a response without it is an error.
- `DELETE /blob?prefix=<prefix>` pages through the binding's listing of that
  prefix and deletes in batches of up to 1000 keys, answering 204. An absent
  prefix deletes nothing and succeeds.

The Worker validates every key with the same rule as the Go adapters and
answers 400 otherwise. A delete prefix must also start with `uploads/` and
end on a segment boundary, so no route can empty the binding. The Worker
stores opaque bytes: compression stays in `hostthisd`, and no route reads a
whole body into memory.

### Worker upload admission: a byte-weighted queue

A runtime may hold an upload's bytes in memory while it forwards them to the
bucket, so the bytes in flight across concurrent writes set its memory
peak. Every `hostthisd` process therefore admits its Worker writes through a
byte-weighted queue, which gives that peak a fixed ceiling however many
uploads arrive at once:

- **Weight is the stored size.** A write weighs its at-rest (compressed)
  length, clamped to `[1, budget]`. A body larger than the budget is admitted
  alone and counts as the whole budget; an unknown size counts as the whole
  budget.
- **Budget.** The admitted writes of one process never weigh more than the
  budget together. The default is 16 MiB (`HOSTTHIS_WORKER_PUT_BUDGET_BYTES`).
  The queue is per process, so the bound the runtime sees is the budget times
  the number of `hostthisd` processes. The runtime's memory is paid on its
  node, which also runs the bucket and the app, so the default is sized for
  node headroom rather than for throughput.
- **Waits, never rejects.** A write that does not fit waits in arrival order
  (FIFO) for earlier writes to finish. Waiting reads none of the body: it stays
  in the request's spill file.
- **Bounded wait.** A write still waiting after the wait limit (default 30s,
  `HOSTTHIS_WORKER_PUT_WAIT`) fails with the busy error and writes nothing. The
  SSH user sees `hostthis: busy storing other uploads; try again in a minute`
  (exit 1).
- **A stalled write gives its budget back.** A write whose body the store
  stops reading for a minute ends with an error, like any failed write, so a
  stuck store cannot hold budget forever; once the whole body is sent, the
  store has a minute to answer. Every write of known size also has a
  deadline for the whole exchange: a minute plus its size at 256 KiB/s, so a
  store that reads a trickle at a time or never finishes its answer ends too.
  A failed write releases its admission and deletes what its upload staged.
- **A client that leaves cancels its writes.** A new paste, a paste update and
  a site deploy write on the SSH session's context, so a disconnect ends the
  write in flight.
- **A transient refusal is resent.** A write the Worker answers 500, 503 or
  504 is sent again from its spill file after 1 s, then after 4 s, inside the
  same admission and deadline; each resend is logged (`blob worker: put
  retrying`). The write fails only when the last attempt does. Any 4xx, and a
  502 (a pod's refusal), fails at once. Resending is safe: a write replaces
  the object at its key with the same bytes.
- **Reads and deletes are not queued.** `GetReader` streams without growing
  the runtime's memory, and `DeletePrefix` carries no body.

Both settings are validated at startup: a budget below 1 or a wait that is not
a positive duration stops the process.

### Upload admission: bounded concurrent uploads per process

Every in-flight upload holds a compressor (its history window and tables) plus
transport, decompression and archive buffers for as long as it streams. The
process's working memory therefore grows with the number of uploads running at
once, not with the request rate, so it is bounded by count. The Worker queue
above bounds only the encoded bytes on their way to the store; it cannot bound
the encoders that produce them.

- **What counts as an upload.** Every SSH command that streams a body through
  the upload pipeline: a new paste (single file or site archive), a paste
  update, and a site redeploy. Every other verb (`list`, `get`, `versions`,
  `delete`, ...) and every HTTP read is not gated.
- **Limit.** Each `hostthisd` process runs at most 8 uploads at once
  (`HOSTTHIS_UPLOAD_CONCURRENCY`). The gate is per process, so the total
  bound is the limit times the number of processes.
- **A slot is taken once the body starts.** An upload asks for its slot when
  the first bytes of its body arrive (or the body ends). A session that sends
  nothing holds no slot, so silent sessions cannot keep other uploads out;
  the idle timeout ends them (see "Connection limits").
- **Per key.** One key may have at most 4 uploads admitted or waiting in a
  process at once (`HOSTTHIS_UPLOAD_PER_KEY`, between 1 and the limit), so a
  single key cannot take every slot. The next upload on that key is refused
  at once, without waiting: `hostthis: 4 uploads already running for this
  key; try again when one finishes` (exit 9). Other keys, and every other
  verb on the same key, are unaffected. Like the limit, this is per process.
- **Per network.** One client network (the subnet the fresh-key limit counts:
  a /24 for IPv4, a /48 for IPv6) may likewise have at most 4 uploads admitted
  or waiting in a process at once (`HOSTTHIS_UPLOAD_PER_NETWORK`, between 1
  and the limit), so many keys from one network cannot take every slot either.
  The next upload from that network is refused at once: `hostthis: 4 uploads
  already running from this network; try again when one finishes` (exit 10).
  A session whose network is unknown is counted under its key only.
- **Least pace.** Once admitted, an upload's client must keep its body
  moving: at least 32 KiB for every minute the server spends waiting on it
  (`HOSTTHIS_UPLOAD_MIN_BYTES_PER_MINUTE`, 0 turns it off). Only that waiting
  counts, never time the server spends storing what arrived, so a busy store
  slows no client into failure. An upload below the pace fails and frees its
  slot: `hostthis: upload too slow: under 32768 bytes arrived in 1m0s; check
  the connection and try again` (exit 1), and nothing is saved. A client
  feeding a byte at a time therefore holds a slot for about a minute, not the
  whole session.
- **Waits, never rejects.** An upload beyond the limit waits in arrival order
  (FIFO). While it waits the server reads none of its body past those first
  bytes, so SSH flow control holds the rest on the client once the channel's
  receive window fills, and a waiting upload costs no encoder.
- **Bounded wait.** An upload still waiting after the wait limit (default 30s,
  `HOSTTHIS_UPLOAD_WAIT`) fails with the same busy error as a Worker write:
  `hostthis: busy storing other uploads; try again in a minute` (exit 1).
  Nothing is read or saved. A client that disconnects while waiting leaves the
  queue.
- **Held for the whole upload.** An admitted upload keeps its slot until the
  command finishes, its blob writes included, and releases it on every exit:
  success, error, or client disconnect.

The settings are validated at startup: a limit below 1, a per-key limit
outside 1 to the limit, a wait that is not a positive duration, or an
unparseable value stops the process.

### On-disk format

Every object written by any backend is zstd-compressed (level 3) and
prefixed with a 4-byte magic header `HZ\0\x01` (`HZ` for hostthis-zstd,
`\0\x01` for format version 1). The compressed body follows the magic.
Layout:

```
0..3      : magic 'H' 'Z' 0x00 0x01
4..N      : zstd-encoded original bytes
```

Writes are always compressed and prefixed, so an object's stored bytes are
identical whichever adapter wrote them. Reads inspect the first 4 bytes and
zstd-decode the rest. An object that does not start with the magic, an empty
one included, is damaged, and so is one holding the magic and no zstd frame
(the encoder writes a frame even for an empty file): its read fails before any
byte is served (the HTTP read surface logs the slug and answers 500, `get`
exits 1), while every other object stays readable. The Worker's read path
decodes the same format (see "The public surface").

A manifest entry records its object's decoded (uncompressed) length in up to
two fields. `Size` is for display only: an entry written before `DecodedSize`
existed may hold a wrong one there (0, or the object's stored length).
`DecodedSize` is set by every current write path, a document's from the bytes
read from its input and a site or knowledge base file's from the bytes read
out of its archive entry, and is absent on older entries; an empty file
records none either, since 0 is absent. It is the only length a read trusts.

A read response that streams stored bytes (an HTML paste, `?raw` bytes, a site
or knowledge base file) declares the entry's `DecodedSize` as its
`Content-Length`, on GET and HEAD alike, when the entry carries one (greater
than 0). An entry without one streams with no declared length, whatever its
`Size`. The first chunk is decoded before the status is sent, so damage found
there (a bad frame header) is a 500 like an unframed object. Damage found
later aborts the response and logs one warning naming the slug, and the last
byte is held back until the stream ends cleanly, so damage the frame checksum
finds at the very end still breaks the transfer: a damaged object never reads
as a complete body. A decoded length that disagrees with the declared one is
logged too, and the response ends short of its `Content-Length`.

### Entries without an object key

A manifest entry names its bytes by its object key and nothing else. An entry
without a key, like a paste whose row carries no manifest, is unreadable:

- The HTTP read surface answers 404, the same shape as an unknown path, for a
  document's URL, its `?raw=1` URL, a knowledge base document's `?raw=1` URL,
  and a site or knowledge base file alike. No shell is served for a document
  paste's keyless root; a knowledge base's shell, which answers every document
  path whatever it holds, still answers there and finds the bytes not found.
- `get` answers the standard not found (exit 4).
- Neither touches the blob store.

Such a record still decodes: stored or wire fields outside the current shape
are ignored, so listing, versions, and deletes keep working for it. A version
recorded without an upload id owns no prefix, so deleting it, or its paste,
removes metadata only.

A stored manifest that fails to decode (a string, a number, an entry field of
the wrong type) reads as no manifest on the paste row. Its paste is then
unreadable as above, while listing, versions, and deletes keep working for it,
and the metadata adapter logs one skip per decode naming the slug. The
tolerance covers the manifest alone: any other field of the wrong type still
fails the read.

A version listing carries metadata only (number, kind, upload id, size,
creation time, tombstone), never a manifest: the Worker reads no manifest to
build it and the adapter ignores one if sent. Listing a site's history therefore
costs the same whatever the site's file count, and a damaged version manifest
cannot affect `versions`, `pin`, or version deletes.

### Pod storage (bring your own storage)

An owner may link a [Solid](https://solidproject.org) pod. From then on the
bytes of that key's new uploads are stored in the pod instead of the payload
bucket. Nothing else changes: the same verbs, URLs, headers, output, quota and
reuse rules apply, and metadata (manifests, versions, ownership) stays in the
Worker's cells. Only where an object's bytes live differs.

**hostthis is its own Solid agent.** It never holds an owner's credentials.
The deployment has a WebID, `<scheme>://<apex>/_solid/id#me`, whose profile
names `<scheme>://<apex>/_solid` as its OIDC issuer. hostthis signs its own
DPoP-bound access tokens for that WebID with `HOSTTHIS_SOLID_KEY`, a Worker
secret holding an ES256 private JWK, and publishes the public half at
`/_solid/jwks`. A pod verifies them as it verifies any Solid-OIDC token: from
the issuer the WebID names. The owner grants that WebID read and write on one
container of their pod, `<storage>hostthis/`, and on nothing else. Whoever
holds `HOSTTHIS_SOLID_KEY` can therefore reach only those shared containers.
`HOSTTHIS_SOLID_ORIGIN` replaces `<scheme>://<apex>` for a deployment whose
public origin carries a port (dev and tests). Without the secret the Worker
has no pod support: `pod link` answers that pods
are not available, and every other path behaves as if no owner had linked one.

**The apex endpoints.** The Worker's public router serves these on the apex
host (see "Public and internal hosts"):

| Path | Answer |
| --- | --- |
| `/_solid/id` | the WebID profile (Turtle): `<#me> solid:oidcIssuer <…/_solid>` |
| `/_solid/.well-known/openid-configuration` | `{"issuer", "jwks_uri"}` |
| `/_solid/jwks` | the public key set |
| `/_solid/client` | the Client ID Document used when an owner links |
| `/_solid/link/<link-id>` | the link page (below) |
| `/_solid/callback` | the OIDC redirect target |

**Linking.** `ssh hostthis.dev pod link <webid>` prints a one-time URL,
valid for 15 minutes, of the form `/_solid/link/<link-id>?k=<secret>`. The
link id and secret are random; the Worker keeps the secret only as a hash.
Opening the URL shows the SSH key fingerprint it will be linked to and says
to continue only if you ran `pod link` yourself. When the profile lists more
than one `pim:storage` (a provider that gives one WebID several pods), the page
also lists them by host and URL for the owner to pick one. It preselects the
first on the WebID's own host, marked as holding the WebID, or else the first
listed; a single storage shows no choice. Switching pods later is another
`pod link`: only a sign-in can write the share rule. Continuing:

1. reads the WebID profile for its `solid:oidcIssuer` and its storages, uses
   the chosen one (a choice the profile does not list is refused), and
   redirects to that issuer: authorization code,
   PKCE, scopes `openid webid`. hostthis signs in as a client the issuer
   registers on the spot when its configuration offers
   `registration_endpoint` (client secret sent as HTTP Basic), and as the
   `/_solid/client` document otherwise or when registration fails: some
   providers lose the authorization result for a Client ID Document client. No `offline_access` is requested, so no
   refresh token is ever issued. Pressing Continue again starts another sign-in;
   each stays valid until one completes, so a later press never strands an
   earlier one, with the pod chosen for it.
2. On the callback, exchanges the code with a DPoP key made for this link
   alone, checks that the token's `webid` is the WebID that was named, and
   with that session finds the storage when the profile named none (the
   nearest container above the WebID whose `Link` header types it
   `pim:Storage`), creates `<storage>hostthis/` and writes its access rule:
   the owner keeps read, write and control, hostthis's WebID gets read and
   write, both for the container and everything in it. The rule is ACP when
   the container's access resource advertises
   `acp:AccessControlResource`, and WAC otherwise.
3. Discards the session and records the link. Only then does the page say
   linked.

Every address the profile leads to (the profile itself, the issuer and its
registration and token endpoints, the storage, its access resource, and every
later payload request) must be https on a public host name: not an IP
literal, not a single-label or `.local`/`.internal` name, not hostthis's own
apex and not `workers.dev`. A storage that fails this is never offered. A
redirect is followed, for GET and HEAD only, to an address that passes the
same check, and a profile, provider document, token answer or container
listing larger than 1 MiB is refused. A local runtime (`worker/localrt`) also
allows loopback names, where a development WebID may use plain http.

The login is what binds the pod to the key. One hostthis identity can reach
every container shared with it, so a key may only be linked to a pod whose
owner signed in through that key's own link URL. A link URL that expires, was
already used, or whose secret is wrong fails without contacting the pod.

**Where an object goes.** An upload made while its key has a link mints an
upload id of the form `pod_<link-id>_<random>` (a new paste confirms the link
inside its own commit, see "Create"), so its keys stay
`uploads/<upload-id>/<n>` (see "Object keys") and every prefix, receipt and
reuse rule is unchanged. The Worker's payload store sends a key whose upload
id names a link to `<storage>hostthis/uploads/<upload-id>/<n>` in that link's
pod, and every other key to the bucket. The link's record never changes once
written, so the Worker caches it per isolate.

- `PUT` writes the object with `Content-Type: application/octet-stream`.
- `GET` reads it, with a `Range` header for a pack member; a pod that answers
  200 to a range request fails the read.
- A prefix delete reads the upload's container listing (`ldp:contains`),
  deletes each object, then the container. Pod objects are never listed on
  the request path otherwise.

Each pod request carries a fresh DPoP proof and a hostthis access token the
Worker reuses for up to two minutes, one per pod origin. The token is valid
at every pod that shares with hostthis, so this relies on each pod enforcing
its DPoP binding, as Solid-OIDC requires: without our DPoP key a token taken
from one pod cannot be used at another.

**A pod's bytes are checked.** The owner can rewrite what their pod holds, so
a read of a pod object hashes the decoded bytes and holds them to the entry's
`Digest` (see "Redeploy reuse"), recorded for every document and site file. A
mismatch is a damaged object: a file the decoder yields in one step (128 KiB
at most) answers 500 with none of it sent, and a larger one is withheld from
its last step on, so the body ends short of its `Content-Length` and no cache
stores it. A range that stops short of the last byte cannot be checked.
Entries written before a digest was recorded for them are not checked, and a
runtime without `crypto.DigestStream` refuses a pod object that has one.

**History may mix.** Versions written before a link, or after `pod unlink`,
keep their bytes in the bucket; versions written while linked keep theirs in
the pod. Reuse references an object wherever it lives, since it copies keys,
not bytes.

**Failure.** A pod that refuses a request (401, 403), is unreachable, or
answers 5xx makes the Worker answer 502 with a body naming the pod's
answer. On a new paste, a site deploy or a paste update that is a definitive
failure: nothing is published, the upload's prefix is deleted as for any
refused upload, and `hostthisd` prints `your pod refused the write (<status>);
check that its hostthis/ folder is still shared with hostthis, or run pod link
again` and exits 1. On a read it
is a 503 with the body `this paste's storage is offline right now`,
`Cache-Control: no-store` and `Retry-After: 300`, from both read servers: the
bytes are the owner's and come back with their pod, so a reader is told to
try later rather than shown an internal error. A render shell whose raw fetch
gets a 503 shows that line in place of the document.

**Unlinking.** `pod unlink` stops new uploads from going to the pod. It does
not touch the pod or existing versions, which keep reading from it for as
long as the owner leaves the container shared. Removing the share in any pod
app revokes hostthis at once; versions stored there then fail to read.

**Scope.** Paste and site bytes. Rooms stay in the Worker's cells.
