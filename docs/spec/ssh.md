# SSH verbs and paste creation

Part of the [hostthis spec](../SPEC.md).

## Paste creation and status

`Create` writes a paste's bytes to the object store first and commits its
metadata second, so a paste exists only with its bytes: the uploader gets a URL
only once both are durable, and a failure at either step reaches the uploader
as an error with a nonzero exit.

A paste row carries a **status**. `Create` writes `ready`, and a row with no
persisted status is read as `ready`. Rows written by earlier releases, which
handed out the URL before the bytes landed, can also be **`failed`**: the write
failed. A GET serves a small **error page**, and the paste charges no quota. A
`pending` row, whose bytes never arrived, is served the same page; it counts
against quota until its owner deletes it, which also deletes whatever part of
its prefix landed (see "Phantom entries are accepted, not repaired"). No
request changes a row's status.

### Create

Before returning the URL, `Create`:

1. streams and compresses the body into a spill file on local disk,
2. detects the content kind,
3. mints the upload id and writes the spill file to `uploads/<upload-id>/0`,
   through the store's admission queue and its resends (see "Worker upload
   admission"),
4. **checks quota and writes the authoritative paste row with
   `status=ready`**, whose manifest names that object.

A failed write (a new paste's or an update's) publishes nothing and charges nothing: what it staged is
deleted, and the uploader sees `could not store your upload, nothing was saved
(ref <id>); try again shortly`, or the busy or pod message when that is the
cause (exit 1). Quota is enforced inside the serialized metadata commit, so an
over-quota upload is refused there and its object deleted. A commit whose
outcome is unknown (a lost answer) keeps the object, since the create may still
complete.

Step 4 is one request from `hostthisd` to the Worker, its publish route (see
"The publish route"), which runs the reservation, the row write and the
confirmation against the cells itself. With the Sybil gate's admission of the
session (see "Sybil rate limit") and the write in step 3, a plain upload makes
three Worker requests. The upload id is minted for no pod link, and the commit
checks that against the owner's link: when the owner has linked a pod (see
"Pod storage") the commit refuses, writing nothing and naming the link, and the
create deletes the first object, writes the bytes again under an id for that
link and sends the publish again. A collision on the random slug is likewise
answered by the commit and retried under a fresh slug, over the same object.
The answer carries the owner's charged total after the create, which is what
the quota warning (see "Per-identity quota") reads, so a create that leaves the
quota below the warning line makes no further request.

**Longest wait.** The client waits for the write: at most the admission wait
(30 s) plus the write's deadline (a minute plus its size at 256 KiB/s, so 100 s
at the 10 MiB cap), the resends and their pauses included. A pod owner's create
writes twice. Both stay under the 5 minute SSH idle timeout (see "Connection
limits").

Over SSH, the end of the body is confirmed before step 2: a channel reads as
ended both when the client closes its input and when the whole connection
drops, so at that point the server asks the client for one round trip. A
client that closed its input is still connected and answers; a dropped
connection fails the upload, and nothing it sent is saved.

## Verbs (the `ssh hostthis.dev <verb>` surface)

Every verb is the first positional argument after the SSH connection.
With no command and no stdin, the server prints the help banner.

### Upload (new)
```
cat index.html | ssh -T hostthis.dev
https://abc12345.hostthis.dev
<QR code of the URL, on stderr>
```
Reads stdin until EOF or the per-paste cap (10 MiB after compression;
see "File handling → Per-paste hard cap" for the bytes-counted detail).
Detects the kind (see "Supported formats") and rejects what it cannot render. Generates a fresh
random slug.

**`-T` on piped uploads**: `cat file | ssh hostthis.dev` makes the ssh
*client* request a pseudo-terminal (the no-command-arg form defaults to
asking for a PTY), but stdin is a pipe, so the client prints
`Pseudo-terminal will not be allocated because stdin is not a terminal.`
to its own stderr. `-T` disables that client-side PTY request and
silences the warning. It is a client flag only - it changes nothing on
the server. The documented upload examples therefore use `ssh -T`. Verb
commands (`list`, `get`, …) pass a command argument and never trigger
the warning, so their examples stay plain.

**QR code on create (stderr, always on)**: on a successful upload the
server also renders a terminal QR code of the URL. The URL stays the
*only* thing on stdout (the `slug=$(… | ssh -T hostthis.dev)` capture
contract is unchanged); the QR is written to stderr. Per clig.dev, stdout is the
machine-readable datum and stderr is human-facing narration, so
`2>/dev/null` cleanly drops the QR for scripts. There is no flag to
toggle it. The same QR can be re-shown for any existing paste later via
the `qr` verb (below).

**What was detected (stderr)**: every successful upload also prints one
line naming what the bytes were taken as, so a misdetection shows at once:
`html, 1.2k, v1.` for a new paste, `v3 saved: markdown, 812B.` for an
update, and `site: 12 file(s), 340.0k, v4.` for a directory (`knowledge
base:` when it landed as one), with the version that deploy made.

Optional `--name`. The `--` terminator is required: without it `ssh` parses
the flag as its own option and fails before the server sees it (see "Flags
need a `--` terminator" below).
```
cat demo.html | ssh -T hostthis.dev -- --name "Acme prototype v3"
https://abc12345.hostthis.dev
"Acme prototype v3"
<QR code of the URL, on stderr>
```
The name is owner-only metadata for `list`; it never appears in the
URL. Names are 1–60 chars, any printable Unicode except newlines.

**A flag directly after the host needs a `--` terminator.** An upload has no
verb, so its flag would be the first thing after the destination, and `ssh`
eats it. Upload flags therefore require `--`:

```
cat doc.md | ssh -T hostthis.dev -- --name "design notes"
```

Verb commands do NOT need it, and must not be written with one, because the
verb itself protects the flags that follow:

```
ssh hostthis.dev list -o json
```

The rule comes from `ssh`, not from hostthis. After `ssh` consumes the
destination it *resumes* parsing the remaining arguments as its own options,
but `getopt` stops at the first argument that does not begin with `-`. A
verb (`list`, `whoami`, `versions`) is such an argument, so parsing halts
there and everything after it is passed through untouched. An upload has no
verb, so a bare `--name` is the first token `ssh` re-examines, and it is
consumed client-side - the server is never contacted. Quoting the flags as a
single argument does not help, since `getopt` only tests for a leading `-`.

To tell which side rejected a flag, run it with no stdin so no paste is
created, and read the error:

```
ssh hostthis.dev -- --not-a-real-flag
hostthis: unexpected argument "--not-a-real-flag"     <- reached the server

ssh hostthis.dev --not-a-real-flag                    (WRONG, for contrast)
hostthis.dev: illegal option -- -                     <- ssh ate it
```

An error naming the *host* as the program is `ssh`'s own `getopt` failing,
because by then it has advanced past its `argv[0]`.

Verified on OpenSSH 10.2p1 (macOS) and 9.6p1 (Linux); the behaviour comes
from portable OpenSSH itself, so it is not platform-specific. Server-side
parsing is unaffected - the server accepts `--name` and `--type` exactly as
specified - so this constrains only how the client must be invoked. The server
skips a bare `--` wherever it arrives, so `ssh hostthis.dev <slug> -- --type
csv` works as well as `ssh hostthis.dev -- <slug> --type csv`.

**stdout vs stderr discipline**: the URL is the *only* thing on stdout -
one line, no trailing whitespace, no formatting - so pipes Just Work:

```
cat foo.html | ssh -T hostthis.dev | pbcopy   # → URL only on the clipboard
```

Help that was asked for (`help`, `help <verb>`, `<verb> --help`) is the one
other thing on stdout, so it can be piped and paged; help shown because a
command was wrong goes to stderr with the error. Everything else (the QR
code, key-onboarding nudge, warnings) prints to stderr. Pipes lose it, but the user's terminal still
renders it because stderr is a TTY by default.

An ssh key is required on every session - there is no anonymous mode.
A session opened without a key gets `ssh key required` on stderr and
exit code 3. See the `Identity` section above.

### Upload (update an existing slug)
```
cat v2.html | ssh -T hostthis.dev abc12345
https://abc12345.hostthis.dev
v2 saved
<QR code of the URL, on stderr>
```
The update path mirrors create: the URL is the only thing on stdout, and
the QR code of the (unchanged) URL is rendered to stderr alongside the
`vN saved` narration.
Slug as positional arg means "update this one". Server checks ownership
against the key fingerprint. The same format gate the create path uses
decides paste-vs-site: a gzip-tar archive piped to an OWNED site slug
re-deploys that SITE in place (see "Static site archives → Reuse →
Deploy to an existing site slug"); anything else updates a paste as
described here. The slug and URL are unchanged either way. When an update
changes what the slug holds (a document piped at a site's slug replaces the
site), stderr says so and names the undo: `note: <slug> was site and is now
markdown; "pin <slug> <n>" restores the site.`, where `<n>` is the version
that was served before. A pinned slug gets its pin note instead, since the
URL still serves the pinned version. Failure modes
(exit codes; SSH stderr message in italics):

- *not found* (exit 4): slug doesn't exist OR exists but the connecting
  ssh key isn't its owner. Indistinguishable on purpose - the owner-check
  fail surfaces as "not found" so a non-owner can't probe for the
  existence of slugs they don't own.
- *upload exceeds the 10 MiB cap after compression* (exit 1): payload too large
  even after zstd compression; rejected before any bytes hit the
  blob store. Stderr surfaces the actual compressed size so the
  caller knows how far over they were.
- *upload exceeds 100 MiB before compression* (exit 1): raw input exceeded the
  100 MiB hard-fast-fail. No compressed-size check was attempted.
- *usage error* (exit 2): malformed args, bad flag value.
- *another change to this paste is still settling; retry shortly* (exit 1):
  an earlier change to the paste has not settled yet. Nothing was saved and
  the upload's bytes are deleted.
- *busy storing other uploads; try again in a minute* (exit 1): the upload
  waited too long for a free upload slot (see "Upload admission") or for the
  blob store to admit its bytes (see "Worker upload admission"). Nothing was
  saved.

### Exit codes

Scripts branch on these, so a value's meaning never changes and a new meaning
takes the next free number.

| code | meaning |
| --- | --- |
| 0 | success |
| 1 | generic failure (including a busy store) |
| 2 | usage: malformed arguments, unknown verb |
| 3 | no usable ssh key |
| 4 | not found, including a slug owned by another key and a quarantined one |
| 5 | reserved, never returned |
| 6 | refused by the fresh-key limit for the client's network |
| 7 | key or network on the operator's denylist, or off its allow-list |
| 8 | upload refused by pre-publish screening |
| 9 | the key already runs its limit of uploads |
| 10 | the client's network already runs its limit of uploads |

Update creates a new immutable version under the hood, stored under
its own upload prefix. What the URL serves next
depends on pin state:

- If the paste is *unpinned* (default for new uploads): the new
  version becomes the served version immediately. Standard "head"
  semantics.
- If the paste is *pinned* to a specific version (via `pin`): the pin
  holds. The new version is recorded in history but is NOT served.
  Stderr emits a `note: this paste is pinned to v1, so the URL still
  serves v1, not v2` along with hints for `unpin` or `pin <newver>`.

See the Pin / Unpin sections below for the full sticky semantics.

### List your pastes
```
ssh hostthis.dev list
SLUG       NAME                  SIZE    KIND      VERS                    UPDATED
abc12345   Acme prototype v3     1.2k    html      v2                      2026-12-05
x7y8z9q0   -                      540B   markdown  v1                      2026-12-01
qrs78901   bugfix.diff           2.1k    diff      v1                      2026-11-20
mnop4567   Onboarding email      3.8k    html      v3 (pinned, latest v5)  2026-11-02
zwy11122   -                     800B    html      v3 (pinned)             2026-10-14
portfolio2 -                    213.0k   site      v2                      2026-09-30
```
Rows are most recently updated first. `list --sort size` orders them by
SIZE, largest first (ties fall back to most recent), which is the view for
freeing quota. `--sort updated` names the default; any other key is a usage
error. UPDATED is the UTC date the newest version was saved.

**SIZE is what the item COSTS the owner, not the size of what it serves.**
For a paste that is every LIVE version summed, so a paste at v3 shows more
than the v3 bytes alone; for a site it is its stored total. That is
the only reading under which the SIZE column sums to the usage `whoami`
reports, which is what makes `list` a per-item breakdown of the quota.

When at least one row is charged for more than it serves, stderr carries a
note pointing at `versions <slug>` for the per-version breakdown. It is
conditional because a single-version list has nothing to explain. The note
is needed because `VERS` cannot carry the explanation: it shows the SERVED
version NUMBER, not how many versions are stored, and a paste whose v1 was
deleted is charged for two while still displaying `v3`.

Lists BOTH text pastes AND deployed **directories** (a directory shows its
own kind - `site` or `knowledgebase` - its stored byte total, and its
served version like any paste). This matters because a site counts against the
same 1 GiB per-identity quota as pastes: if `list` omitted sites, an owner
could hit `would exceed your 1 GiB quota` with no visible way to see
or free what is using it (deleting the visible text pastes reclaims almost
nothing). Listing sites makes the quota legible and the slugs copyable for
`delete`. Sorted most recently updated first. `NAME` column shows the user-supplied
label or `-` if none. Columns are space-padded so they stay aligned in the terminal no
matter how long a `NAME` runs (a raw single-tab separator overflows the
8-column tab stop as soon as one label is wide, shoving every following
column out of true). The header line is on stdout (top of the output) so
it appears reliably before the rows; scripts wanting headerless output
can pipe through `tail -n +2`. Because `NAME` (and the `VERS` note) can
themselves contain spaces, field-splitting is not a stable machine
contract - consumers that need the fields should parse by the fixed
column layout, not by whitespace.

The `VERS` column reports the version the URL currently serves:

- **Unpinned (default)**: bare `v<N>` where N = `MAX(ver_num)`, the
  same version every `update` advances.
- **Pinned to the latest version**: `v<N> (pinned)` - the pin matches
  the latest, so behavior matches unpinned but the pin is still set.
- **Pinned to an older version**: `v<served> (pinned, latest v<max>)` -
  surfaces both the served and the latest in one column so the owner
  can spot stale-pin situations at a glance.

When the user has zero active pastes, the command prints a single
`no active pastes` line to stderr and exits 0.

### Machine-readable output (`-o` / `--output`)

The read commands that emit a table or a structured summary accept a
kubectl-style output selector so scripts get a stable, parseable shape
instead of the human table. One flag, an enum value - NOT a pile of
boolean `--json`/`--yaml` flags:

```
ssh hostthis.dev list -o json
ssh hostthis.dev versions abc12345 -o json
ssh hostthis.dev whoami --output json
```

- **Flag**: `-o <fmt>` or `--output <fmt>`, the `=`-joined forms
  `-o=<fmt>` / `--output=<fmt>`, and the glued short form `-o<fmt>`
  (e.g. `-ojson`) - matching kubectl / pflag shorthand parsing. It may
  appear anywhere in the verb's arguments; it is parsed out and the
  remaining positionals are handled as usual (so `versions -o json
  abc12345` and `versions abc12345 -o json` are equivalent).
- **Values**: `table` (the default when the flag is absent) and `json`.
  The default is `table` even when stdout is a pipe - matching kubectl,
  which never silently switches format based on the terminal. An
  unrecognized value is an error: stderr gets
  `hostthis: unknown output format "<v>" (want: table, json)` and the
  command exits with the usage exit code (nonzero). The enum is
  deliberately open so `yaml` / `wide` / `name` can be added later
  without introducing new flags.
- **Applies to**: `list`, `versions`, `whoami`. It does NOT apply to
  `get` (raw paste bytes - the content IS the payload), `qr` (a visual
  render), or `url` (already a bare machine datum on stdout). Upload does
  not take it yet; a future pass may add a JSON upload result.
- **`-o` is safe through ssh**: although `-o` is also an ssh client flag,
  the local ssh client stops parsing its own options at the hostname, so
  everything after the verb (`list -o json`) is forwarded verbatim as the
  remote command. The flag only works when it follows a verb (never as
  the first token after the host).

**Output contract in `json` mode.** stdout carries ONLY the JSON value
(per the stdout=machine-datum / stderr=narration split used elsewhere),
so `... -o json | jq` is clean. Any human footer a command normally
writes to stderr (e.g. the `versions` pin footer) is folded into
the JSON object instead of being printed separately. Timestamps are
RFC 3339 (`2006-01-02T15:04:05Z`). Sizes are integer bytes (`size_bytes`), not the
human `2.4k` strings. The JSON is marshaled from a dedicated view shape,
not the internal domain types, so the wire contract is stable across
refactors.

`list -o json` - a JSON array (empty `[]` when there are no active
pastes, and in json mode that is stdout, not the `no active pastes`
stderr line):

```json
[
  {
    "slug": "abc12345",
    "name": "Acme prototype v3",
    "size_bytes": 1234,
    "kind": "html",
    "served_version": 3,
    "latest_version": 5,
    "pinned_version": 3,
    "updated_at": "2026-12-05T14:02:11Z"
  },
  {
    "slug": "portfolio2",
    "name": "",
    "size_bytes": 218000,
    "kind": "site",
    "served_version": 2,
    "served_size_bytes": 218000,
    "latest_version": 2,
    "pinned_version": 0,
    "updated_at": "2026-09-30T08:41:57Z"
  }
]
```

`name` is the empty string when unset (not the `-` table sentinel).
`pinned_version` is `0` when the paste follows latest (unpinned);
`served_version` is `pinned_version` when pinned, else `latest_version`.
A **directory** is discriminated by its kind: `"site"` for a static site,
`"knowledgebase"` for a browsable base. It carries versions like any paste:
each redeploy is a new version.
`size_bytes` is the item's CHARGED total: every live version for a paste,
the stored total for a directory. `served_size_bytes` is the bytes of
the version being served.

Both are emitted because json mode prints only the array - the human
footer never reaches a script - and a consumer cannot infer which figure
it holds: `served_version` does not say how many versions are charged,
since a deleted version leaves a paste billed for fewer than its number
implies.

`versions <slug> -o json` - an object that folds in the stderr footer
(pin state) around the version array:

```json
{
  "slug": "abc12345",
  "pinned_version": 0,
  "versions": [
    { "version": 4, "created_at": "2026-06-05T15:01:00Z", "size_bytes": 1400, "deleted": false, "current": true },
    { "version": 3, "created_at": "2026-06-05T14:32:00Z", "size_bytes": 1200, "deleted": false, "current": false },
    { "version": 2, "created_at": "2026-06-05T12:15:00Z", "size_bytes": null, "deleted": true,  "current": false }
  ]
}
```

`size_bytes` is `null` for a deleted (tombstoned) version - the bytes are
gone. `current` marks the served version (the pin, or MAX non-deleted
ver_num when unpinned).

`whoami -o json` - an object; `quota_bytes` is `null` when the owner has
no quota cap, and `session` is `null` when the keygate isn't wired or the
session has no subnet:

```json
{
  "key": "SHA256:abcd...",
  "first_seen": "2026-06-01T00:00:00Z",
  "active_pastes": 2,
  "used_bytes": 1234,
  "quota_bytes": 1073741824,
  "session": {
    "subnet": "203.0.113.0/24",
    "identity_subnets": 2,
    "subnet_fresh_count": 1,
    "subnet_cap": 20
  }
}
```

`used_bytes` is the COMBINED per-identity total the quota cap actually
enforces: the identity's active paste bytes PLUS its active static-site
bytes (both post-compression). It must include sites - the deploy/upload
write-check rejects at the paste+site sum, so a paste-only `used_bytes`
would under-report and disagree with the cap (a user could see "22% used"
while writes are rejected as over-quota). `active_pastes` still counts
pastes only (sites are enumerated by `list`).

### Rename
```
ssh hostthis.dev rename abc12345 Acme prototype v4
renamed.
```
Sets / changes the `NAME` for one of your pastes. The label is the
remaining words joined with spaces - ssh flattens the command to one
space-joined string, so a multi-word label arrives as several tokens and
is rejoined; quoting is optional. Omitting the label clears it:
`ssh hostthis.dev rename abc12345` -> `label cleared.`. (The empty-string
form `""` cannot survive the ssh argv-join, so no-label is the invocable
clear path.) Renaming is purely metadata.

### Get content (read back over ssh)
```
ssh hostthis.dev get abc12345
<the html streams to stdout>
```
Owner-only. Use case: piping a paste back through local tooling.
Non-owners (including connecting with a different ssh key than the
one that originally uploaded) see "not found" - the server doesn't
distinguish "doesn't exist" from "exists but not yours" in any verb,
so an attacker can't probe for slugs they don't own.

### Show the link / QR for an existing paste (`url`, `qr`)
```
ssh hostthis.dev url abc12345
https://abc12345.hostthis.dev

ssh hostthis.dev qr abc12345
https://abc12345.hostthis.dev
<QR code of the URL, on stderr>
```

Re-show the shareable link for any existing paste, anytime - without
re-uploading. Both reuse the exact URL-construction logic the create
path uses (subdomain vs. dev path mode), so the URL is byte-identical to
what the original upload returned.

- `url <slug>` prints **just the URL** on stdout (scripting / copy
  friendly). Nothing else.
- `qr <slug>` prints the **URL on stdout and the QR code on stderr** -
  exactly mirroring create, so the same `2>/dev/null` script contract
  holds and you can pipe the URL cleanly while still seeing the QR in a
  terminal.

**No ownership check.** The URL is a public capability - knowing the
slug already grants read access at that URL - so any caller may `url` /
`qr` any slug; there is nothing to leak that the URL itself doesn't
already expose. The verbs DO verify the target **exists and is not
**: an unknown slug returns the standard `not found`
on stderr and exits 4, the same shape as every other not-found, so the
behavior is uniform across verbs. A slug that names a deployed static
site resolves the same way (a site also has a URL).

### Versions
```
ssh hostthis.dev versions abc12345
v4  current  2026-06-05 15:01 UTC  1.4k
v3          2026-06-05 14:32 UTC  1.2k
v2  deleted  2026-06-05 12:15 UTC  -
v1          2026-06-05 11:22 UTC  0.9k
```

Stdout: space-padded aligned rows (same rationale as `list`), newest
first. The middle column carries a status marker:

- `current` - the version the URL is currently serving (the
  pinned ver_num or `MAX(non-deleted ver_num)` when unpinned).
- `deleted` - the version's bytes were deleted via `delete <slug> <ver>`. The
  metadata row remains as a tombstone so the version number isn't
  reused; the size column is `-` since no bytes exist anymore.
- empty - non-current, non-deleted version (still occupies quota).

Stderr footer carries the pin state:

```
unpinned
```

or when pinned:

```
pinned to v1
```

Pipe stdout cleanly (`| awk` etc.); footer lives on stderr.

### Pin a version (sticky)
```
ssh hostthis.dev pin abc12345 1      # always serve v1
ssh hostthis.dev pin abc12345 3      # switch to v3
```
Sets the URL to serve a specific version and makes it sticky:
subsequent `update`s record new versions but do not change which one
the URL serves until the user `unpin`s or `pin`s a different one.


A freshly uploaded paste is *unpinned*: the URL always serves the
latest version, and each `update` publishes immediately.

### Unpin (back to "always latest")
```
ssh hostthis.dev unpin abc12345
unpinned. URL now serves the latest version.
```
Reverts the URL to "follow the head" semantics - every future
`update` becomes the served version.

### Delete (permanent)

Two forms - same verb, slug-only vs slug+version:

**Whole-paste delete:**
```
ssh hostthis.dev delete abc12345
deleted.
```
Wipes the slug record + all versions (including any tombstone rows
from prior `delete <slug> <ver>` calls), then deletes every version's
bytes (see "Blob storage backends → Deleting bytes"). Reuses the slug for future
random generation. No undo. No confirm prompt (ssh sessions don't
tty cleanly; the verb is explicit enough).

**Delete heals its own lost tail (row absent, index entry present).** A
whole-paste delete is two transactions: the `{slug}` CAS removes the
paste row, its versions and the slug binding; a
follow-on `{id}`-shard CAS drops the owner's enumeration row and
owner-document entry together. No durable intent covers a delete, so a
process death (or a refused handoff) between the two strands the second
half: the paste is gone, but the caller's own index still carries the
slug. Every owner read counts that entry (list, whoami, the quota sum -
no read validates entries against rows, see "Phantom entries are
accepted, not repaired"), and every owner verb refuses at its ownership
read, which needs the very row that is gone. Insert's entry-first order
can strand the same shape (entry written, crash before the row, intent
lost).

`delete <slug>` is the repair verb for that residue. When the paste row
is ABSENT but the slug still sits in the CALLER'S OWN index (their
owner document, or their enumeration row for a pre-doc owner), the
delete drops BOTH index representations in the same guarded
single-shard `{id}` CAS the normal delete tail uses, and reports
`deleted.` (exit 0). Success, not not-found, is the honest answer: the
caller's intent - this slug no longer exists under my account - is
exactly the state the verb just made true. Not-found would leave an
entry counted forever that no verb can reach.

The heal cannot leak or touch anyone else's paste:

- When a paste row EXISTS under the slug - whoever owns it, including a
  re-mint after the caller's copy was removed - the response stays
  exactly the standard not-found and nothing is dropped. The heal fires
  only on row-absent + slug-present-in-the-caller's-own-index, so
  existence never leaks.
- The drop is guarded by the index entry's immutable `created_at`
  stamp, the same guard the normal delete tail carries: a same-owner
  re-mint racing the heal holds a fresh stamp and keeps its entry.
- Cost is point reads plus one single-shard CAS. No scans.

Both representations must go in the one CAS. Dropping only the document
entry would leave the renderable enumeration row behind, and a later
document rebuild (the heal-on-write walk) copies renderable entries
from their cached fields without consulting the paste row - the phantom
would come back. The contract is service-level and backend-independent:
a delete whose paste row is gone but whose entry lingers in the
caller's own index succeeds and removes the entry. A backend that
cannot strand such residue (a single-transaction delete) satisfies it
vacuously.

**Per-version delete (free bytes; keep the history row):**
```
ssh hostthis.dev delete abc12345 2
deleted v2. freed 187.3k.
```

Tombstones one historical version, then deletes its bytes. The
metadata row stays in place as the tombstone. The version number is NOT
reused (a future `update` still bumps to `MAX(ver_num)+1`); `versions`
shows the row with a `deleted` marker.

Use for freeing quota when an older version isn't worth keeping but
the user wants the version-history audit trail.

Refused with a stderr error when:

- The target version is currently served (latest if unpinned, or the
  pinned version). The caller is told to `pin` to a different version
  first (or `unpin` if pinning to v1 with v2 still alive). Exit 2.
- The target version is already deleted (idempotent-but-noisy: exit 0
  with a `version v<N> already deleted` note on stderr).
- The slug doesn't exist or isn't owned by the caller. Exit 4 with
  the standard not-found-or-not-owned message (no information leak
  about other identities' pastes).

Freed bytes are subtracted from the per-identity quota immediately,
so an `upload` can use the space in the same shell session.

**Range delete:**
```
ssh hostthis.dev delete abc12345 3-120
v120
...
v3
deleted 117 version(s). freed 312.4M.
```

Deletes every live version numbered from..to (inclusive), newest first, each
through the per-version delete above, so each keeps its own guards. The served
version is skipped, not refused, and tombstones are left alone. Stdout lists
each version deleted, one per line; stderr carries the summary. A malformed
range (`5-2`, `0-3`) exits 2 with `invalid version range`. On a failure partway
the summary reports what was already freed and the error follows.

Dispatch rule for the verb: `delete <slug>` (one arg) → whole-paste
delete; `delete <slug> <verN>` (two args) → per-version delete;
`delete <slug> <from>-<to>` → range delete. Anything else → exit 2 with
`usage: delete <slug> [<ver> | <from>-<to>]`.

### Prune old versions
```
ssh hostthis.dev prune abc12345 --dry-run
v9	1.2M
v8	1.2M
would delete 2 version(s), up to 2.4M (files shared with kept versions free nothing).
ssh hostthis.dev prune abc12345 --keep 1
```

Keeps the served version (latest, or the pin) plus the newest `--keep N` other
live versions (default 3, `--keep 0` keeps only the served one) and deletes the
rest, exactly as a range delete would. `--dry-run` (or `-n`) lists the versions
it would delete on stdout with their sizes and deletes nothing; the total is an
upper bound, since a file shared with a kept version frees nothing. Owner-only:
another key gets the standard not-found. Nothing prunes on its own; old
versions go only when their owner runs this or `delete`.

### Identity
```
ssh hostthis.dev whoami
key:     SHA256:abc...xyz
joined:  2026-06-05
active:  4 paste(s)
quota:   2.1M / 1024.0M (0%)
rooms:   12.0k of that in your apps' rooms

session:
  subnet:        203.0.113.0/24
  subnet budget: 3 of 20 fresh keys used here today
```
The `rooms:` line appears only when the owner's apps hold room bytes, and the
`session:` block only when the fresh-key limit is on.
Sessions without a key never reach this verb - they're rejected at
session startup with "ssh key required" on stderr and exit 3.

### Pod
```
ssh hostthis.dev pod link https://alice.example/profile/card#me
open within 15 minutes to link SHA256:abc...xyz:
https://hostthis.dev/_solid/link/3f9c...?k=...

ssh hostthis.dev pod status
pod:     https://alice.example/hostthis/
webid:   https://alice.example/profile/card#me
linked:  2026-10-22

ssh hostthis.dev pod unlink
unlinked. new uploads are stored by hostthis; versions in your pod stay there.
```
Links a Solid pod so new uploads store their bytes in it (see "Pod storage").
`pod link` prints the URL on stdout and its QR code on stderr, as an upload
does.
`pod status` prints `no pod linked.` when there is none; `pod unlink` with no
link is the same no-op answer. `-o json` on `status` gives `{"pod", "webid",
"linked"}`, or `null`. A second `pod link` replaces the first once its login
completes.

### Help

The bare `ssh hostthis.dev` (and `help`) prints the global banner. It is the
canonical user-facing reference and must stay in sync with this section, the
README, and the landing page.

```
Pipe a rendered file in, get a URL out. Pastes persist indefinitely.

UPLOAD  (-T silences the ssh pseudo-terminal warning; put -- before an
         upload flag, or ssh parses it as its own)

    cat foo.html   | ssh -T hostthis.dev
    cat doc.md     | ssh -T hostthis.dev -- --name "design notes"
    git diff       | ssh -T hostthis.dev                 rendered as a diff
    cat chart.mmd  | ssh -T hostthis.dev                 mermaid diagram
    cat report.pdf | ssh -T hostthis.dev                 paged pdf viewer
    cat sales.csv  | ssh -T hostthis.dev                 sortable table + SQL
    cat events.json| ssh -T hostthis.dev                 collapsible tree
    cat cpu.folded | ssh -T hostthis.dev                 interactive flame graph
    cat app.ndjson | ssh -T hostthis.dev                 log viewer (query + histogram)
    cat nginx.conf | ssh -T hostthis.dev                 text with linkable lines
    cat x.txt      | ssh -T hostthis.dev -- --type csv   force a renderer

UPDATE & MANAGE (owner only; ssh key authenticates)
    A lost key cannot be recovered: its pastes stay up, and you have no way
    to change or delete them.

    cat foo.html | ssh -T hostthis.dev <slug>   replace bytes; URL stays the same
    ssh hostthis.dev list [--sort size]         all your active pastes
    ssh hostthis.dev get <slug>                 read content back
    ssh hostthis.dev url <slug>                 re-show the URL (no QR)
    ssh hostthis.dev qr <slug>                  re-show the URL + QR code
    ssh hostthis.dev rename <slug> "label"      set / change owner label
    ssh hostthis.dev delete <slug> [<ver>]      delete the paste, or one version
    ssh hostthis.dev rooms <slug>               list an app's rooms (rooms <slug> rm deletes)
    ssh hostthis.dev whoami                     identity + active count + quota
    ssh hostthis.dev pod link <webid>           store new uploads in your Solid pod

VERSION HISTORY

    ssh hostthis.dev versions <slug>            timeline of every version
    ssh hostthis.dev pin <slug> <ver>           stick the URL to <ver> (survives updates)
    ssh hostthis.dev unpin <slug>               URL follows latest again
    ssh hostthis.dev delete <slug> 3-120        delete a range of old versions
    ssh hostthis.dev prune <slug> [--keep N]    keep the served + newest N (default 3)

LINK TO A PLACE INSIDE A PASTE

    <url>#some-heading      markdown: jump to that heading
    <url>#page=3            pdf: jump to that page
    <url>#row=42            csv: jump to that row
    <url>#F1L42-L48         diff: highlight lines 42-48 of file 1
    <url>#focus=main;serve  flamegraph: zoom to that stack
    <url>#q=malloc          flamegraph: highlight matching frames
    <url>#L42-L48           text / log: highlight those lines
    <url>#q=level=error     log: a saved query, time window and selection
                            all live in the fragment, so a filtered view
                            is just a link

    Clicking a heading, row, page, diff line number, or flame frame updates
    the URL, so the address bar always holds a link you can copy.

OUTPUT

    list, versions, whoami accept -o json

STATIC SITES

    tar czf - site/ | ssh -T hostthis.dev        deploy a multi-file site
    tar czf - site/ | ssh -T hostthis.dev <slug> re-deploy in place
    ssh hostthis.dev have <slug>                 keep list of the latest version; put
                                             unchanged files' lines in .hostthis-keep
                                             to skip sending them

    Each redeploy is a new version, and every live version counts
    toward your quota (prune frees old ones). A site serves .md files
    as plain text. /api/rooms and /api/push/key are reserved for the
    app API and shadow files at those paths. Forms may only post to
    the site itself (its CSP sets form-action 'self').

LIMITS

    1 GiB per identity, counting post-compression bytes across all
    your active pastes. One paste: 10 MiB after compression. One site:
    1 GiB unpacked. HTML, Markdown, diff, Mermaid, PDF, CSV, JSON,
    folded stacks, NDJSON logs, plain text, or a gzip-tar site archive.

    Apps can persist + sync state: https://hostthis.dev/  (rooms, realtime + push API)
```

`get` and `versions`/`pin`/`unpin` per-verb help comes from `help <verb>` /
`<verb> --help`. There is no `show` or `put` verb: reads are `get`, and upload
is verbless.

A first word that is neither a verb nor a slug does not print the banner: it
gets one error line on stderr and exit 2, plus one line naming where help
lives. When the word is within a small edit distance of a verb (one edit for
a word of up to four letters, two for a longer one, an adjacent swap counting
as one), the error names that verb:

```
$ ssh hostthis.dev versons abc23456
hostthis: unknown command "versons", did you mean "versions"?
run `ssh hostthis.dev help` for the list of commands
```

### Color output

hostthis emits plain text by default and may add ANSI color escapes in
the future for human-targeted output (warnings, refusal messages, the
`whoami` block). When that lands, every emit site routes through one
helper that follows the universal CLI convention
(https://no-color.org):

- No PTY allocated → plain text. Pipes (`ssh ... | foo`), redirections
  (`> file`), and scripted clients never receive escapes.
- `NO_COLOR` set to any value, including the empty string → plain
  text. Per the no-color.org spec, presence alone disables.
- `TERM=dumb` → plain text. Long-standing opt-out for non-ANSI
  terminals (M-x shell, screen readers, log capture).
- Otherwise → color permitted.

`NO_COLOR` and `TERM` are read from the SSH session's client-supplied
environment (the variables the user's local ssh client forwards via
`SendEnv` or sets explicitly), not from the hostthisd process's own
environment. A user opting out on their machine therefore disables
color for their sessions without affecting anyone else.
