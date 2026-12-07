# Limits and admission

Part of the [hostthis spec](../SPEC.md).

## Limits

A per-identity quota and an SSH-handshake gate, each enforced atomically
at the app layer. Storage is bounded per identity (1 GiB) and, for rooms,
per room and per app; hostthis carries no service-wide total-bytes cap.
Room push adds its own caps (16 subscriptions and 16 schedule items per
room, 2 KiB payload, 8 sends per subscription per local day, 1,000 sends per
app per UTC day, one test per minute); see "Room push".

### Per-identity quota: 1 GiB (compressed)

The sum of an identity's active pastes' COMPRESSED bytes (counting
EVERY non-deleted version of an updated paste) cannot exceed
`UserQuotaBytes` (1 GiB; not operator-configurable). "Identity" is
the SHA256 fingerprint of the uploader's ssh public key. When pastes
get deleted, or have older versions explicitly
deleted via `delete <slug> <ver>`, a range or `prune`, the cap frees up. Over-quota uploads
error with `would exceed your 1 GiB quota`.

The per-identity quota and per-paste cap are distinct: 1 GiB total and
10 MiB for one paste. The per-paste cap bounds one request's compressed
payload; the per-identity quota bounds accumulated logical storage.

**Writes are constant-memory.** A single-document upload compresses into a
temporary spill file while counting it, then streams that file to
the blob store. A static-site file follows the same spill-then-stream shape.
Resident memory is bounded by compressor and copy buffers rather than payload
size. Static sites count against the same identity cap using each manifest
path's compressed size.

**Reads are constant-memory too.** Every path that serves stored bytes
streams them: the HTTP raw read, a static site's files, and the `get`
verb all copy from the blob port's reader straight to the client. A read
therefore costs a copy buffer regardless of whether the paste is a
kilobyte or the 10 MiB ceiling, and the decompressed size never lands in the
heap.

Every upload stores its own copy of each file, so quota and physical storage
agree: every manifest path in every live version is charged its compressed
size, and that is what it occupies.

Deleted versions contribute zero bytes to quota and are inaccessible. Their
metadata remains as a tombstone, and their bytes are deleted once the
tombstone commits.

**Warning before the cap.** A successful create, update or deploy that leaves
its owner past 80% of the quota ends with a note on stderr: how full the quota
is, the owner's largest paste or site, and the `prune <slug> --dry-run` that
would show what its old versions hold. The note is best-effort (a failed lookup
prints nothing) and never changes the exit code or stdout.

### Same-identity create admission: a width-2 gate

Paste creates are admitted to the metadata commit through a per-identity
gate of width 2: at most two creates for the SAME identity run their
quota-check + insert concurrently, and further same-identity creates
QUEUE until a slot frees. Queueing preserves no arrival order (FIFO
fairness is not guaranteed; concurrent creates never had an ordering
guarantee to begin with). Different identities are fully independent:
one identity's queue never delays another identity's create.

The gate guards against the failure mode where a burst of same-identity
creates becomes a same-owner write storm in the storage tier. The
metadata backends serialize same-owner commits at a CAS / transaction
boundary, so N concurrent same-owner commits each contend with N-1
rivals, and a CAS layer under that contention amplifies work (retried
and re-run commits) faster than it completes it. Bounding same-identity
admission BEFORE the storage tier keeps the contention the backend sees
at a small constant instead of the burst size.

A lone create - the overwhelmingly common case - passes straight
through: acquiring an uncontended slot is a map lookup, with no queueing
and no added latency. Width 2 exists precisely so admission control is
invisible until an identity is genuinely storming. The default width is
2 (`HOSTTHIS_CREATE_ADMISSION_WIDTH` overrides it; values below 1 are
rejected). The gate is in-process per pod - it bounds each pod's
contribution to same-owner concurrency, not a global total - and applies
to the CREATE path only; updates, deletes, and reads are not gated. Gate
state is transient: an identity with no create in flight holds no gate
entry.

### Sybil rate limit: fresh keys per IP subnet per 24h

Every SSH session derives a subnet (`/24` for IPv4, `/48` for IPv6)
from `RemoteAddr` and admits the connection only if the
(fingerprint, subnet) pair is already known OR the subnet has fewer
than `--fresh-keys-per-subnet` (default 20) distinct fresh
fingerprints in the last `--fresh-keys-window` (default 24h).
Otherwise the session is refused at startup with exit code 6 and the
stderr line `too many new keys from this network today`.

Storage is a `key_first_seen(identity, ip_subnet, first_seen_at)`
table. **Rows past the window are dropped LAZILY, by the reads that
already touch them**, not by a background worker: an admission for a
subnet is already scanning that subnet's rows to count them, so it drops
the out-of-window ones on the way past, and the identity-side read does
the same for its own key.

Lazy pruning bounds the table by the set of subnets that are still
CONNECTING, not by the set that ever connected: a subnet that never
returns keeps its rows. That is deliberate. Those rows are outside the
window, so they cannot change any admission decision, and each is a few
dozen bytes. The alternative - a periodic scan of every row in the
cluster to reclaim them - is a cross-shard fan-out running forever to
free bytes nobody is short of.

**Two access patterns, therefore two orderings.** The gate is read
two ways, and they need opposite key orders:

1. SUBNET-leading, `(ip_subnet, first_seen_at)`: "how many distinct
   fresh keys has this subnet admitted in the window?" This is the
   ADMISSION gate, on the connect path.
2. IDENTITY-leading, `(identity, ip_subnet)`: "how many distinct
   subnets has this key been seen in?" This feeds the `whoami`
   session block. DISPLAY ONLY - it is read after admit and gates
   nothing, so a stale answer is a cosmetic inaccuracy, never a
   weakened control.

   The identity-leading entry also records when its pair was last
   introduced to the gate, and is kept for 30 days rather than the
   window: the count above reads only in-window entries, while an
   owner ban ("Owner ban") reports every subnet the key was seen in
   over the last 30 days. Beside the subnets the identity keeps the
   addresses those introductions came from: the newest 100, for the same
   30 days. An address is recorded when a key is new to a subnet, not on
   every session; the SSH command log has every session's address.

On a relational backend one composite primary key
`(identity, ip_subnet)` serves the second for free (leading-column
seek) and a secondary index serves the first. **A KV backend cannot
derive one ordering from the other**, so both must be written
explicitly: the subnet-leading row `keygate/<subnet>/<identity>` AND
an identity-leading entry `keygate_id/<identity>/<subnet>`. Omitting
the second does not produce a wrong answer - it produces a FULL SCAN
of every keygate row in the cluster on an interactive command, whose
cost grows with total admissions across all users and is invisible
until the table is large.

The identity-leading entry is a DERIVED index. Cross-scope transactions
are single-shard and the two keys hash to different shards, so it
cannot be written atomically with the authoritative row; it is written
best-effort after the admit. **It is NOT reconciled, and that is the
point.**

The enumeration indexes are kept fresh by their write paths because they
feed a QUOTA, where a wrong number durably admits or rejects real work.
This one feeds a number `whoami` prints. Drift costs a cosmetic inaccuracy, and it is bounded
without any repair pass: every entry ages out of the rolling window, so a
missing entry self-corrects the next time that key connects from that
subnet, and a surplus entry stops counting when the window passes it.
Reconciling it would mean two cluster-wide scans, on a schedule, forever,
to keep a display value exact - a standing cross-shard cost paid for
nothing that can go wrong.

**Implication: same key + different subnet = a fresh registration.**
A user who connects from a new IP (different ISP, mobile network,
VPN, coffee-shop wifi) is "new" to the gate even if their ssh key is
the same as one we've seen before. They need either: (a) an existing
(fingerprint, subnet) slot on the current subnet, or (b) the
operator to bump `--fresh-keys-per-subnet` temporarily. The gate is
deliberately a subnet-scoped abuse control, not a per-key whitelist -
this is the trade-off.

### Where the rules live

Two rules were, until recently, expressed only inside the storage adapters, and
both are stated here because that placement is a design property rather than an
implementation detail.

**The quota decision is the domain's, the byte count is the adapter's.** Whether
a total admits a write is a rule; computing how many bytes an identity occupies
means scanning an enumeration index and is infrastructure. The rule has two
forms and they are NOT the same:

- a plain write ADDS its bytes to the current total.
- a write that REPLACES an existing record (a site redeploy) CREDITS the
  displaced record's bytes first, because they are still counted at the moment
  of the check but are about to stop existing. Without the credit, redeploying
  at the same size is charged twice and a user at their limit can never update
  in place - they would have to delete and re-upload.

The boundary is inclusive on the allowed side: a total landing exactly on the
cap is at the limit, not over it. A cap of zero or less means no limit.

### Atomicity

The per-identity quota check, Paste transitions, and Sybil admission are
serialized inside their owning aggregate. A runtime may serve several events of
one cell concurrently, so every check-and-mutate route in Identity, Paste, Room, and
Subnet runs under `blockConcurrencyWhile`. Local multi-key transitions use one
storage transaction or batch. Room's cross-cell byte invariant additionally
uses the versioned escrow protocol above.

To the service layer, a local multi-record transition fully lands or remains at
its prior state, and concurrent admission cannot race a stale check.

### Threat model: what's bounded and what isn't

*Bounded by the protocol*:
- One ssh key → 1 GiB of active stored (post-compression) bytes across
  its pastes, sites and rooms; one paste is at most 10 MiB of them
- One IP subnet → ~20 fresh keys × 1 GiB = ~20 GiB/day. Nothing
  expires, so this accumulates
- Concurrent per-identity and per-app quota races → serialized aggregate-local
  decisions; the Room escrow protocol preserves the cross-cell app ceiling

*Not bounded by the protocol* (operator-layer concerns):
- *Total storage*. There is no service-wide cap.
- *Multi-IP Sybil via residential-proxy fleets*. An attacker with 100
  distinct subnets gets 100 × ~20 GiB/day potential storage. Reverse-
  proxy per-IP rate limiting at nginx / caddy is the appropriate
  layer; we don't ship one.
- *Hosted-phishing reputation*. Google Safe Browsing can flag
  specific slugs or, worst case, the entire `*.hostthis.dev`
  wildcard. Operators should monitor via Search Console and be ready
  to manually delete abusive slugs; nothing in the protocol prevents
  abuse before flagging.
- *Markdown render CPU*. Rendering now happens in the visitor's
  browser (marked + DOMPurify), not on the server, so a hot markdown
  slug hammered in parallel no longer pegs server CPU; each read just
  streams the raw bytes or the fixed shell.
- *Bandwidth amplification*. No per-slug egress cap. Origin egress
  allowances are generous but not infinite. A CDN in front
  (see "Edge caching") makes this concern moot for cached reads.
