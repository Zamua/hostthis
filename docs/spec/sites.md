# Static sites

Part of the [hostthis spec](../SPEC.md).

## Static site archives

A single renderable file is the common case, but the same upload pipe
also accepts a **gzip-tar archive of a static site** (HTML / CSS / JS).
Pipe the tarball exactly the way you pipe any file:

```
$ tar czf - mysite/ | ssh hostthis.dev
https://abc12345.hostthis.dev
```

There is no new verb and no flag. hostthis DETECTS the archive the same
way it detects Markdown vs HTML (by sniffing the upload), safe-untars
it, stores each file under the deploy's own upload prefix plus a manifest, and
serves the directory at `<slug>.hostthis.dev/<path>`. Everything else -
identity, quota, versioning, the security model - is
identical to a single-file paste. A static site is just "a paste that
happens to be a directory."

A single shared leading directory is flattened: when every entry is
under one top-level dir (the natural `tar czf - mysite/`), that dir is
stripped so `index.html` serves at the site root rather than under
`/mysite/`. OS sidecar files - macOS AppleDouble `._*`, `.DS_Store`, and
the `__MACOSX/` container - are skipped, never published. A site is
deleted the same way as a paste: `ssh hostthis.dev delete <slug>` (the
delete verb tries the paste first, then falls through to an
owner-checked site delete; a non-site / foreign slug collapses to
not-found, no existence leak).


### Detection: gzip-tar as a format

The format gate (`DetectKind`, see "File handling → Format gate") gains
one branch. After the existing HTML / Markdown sniffing, the detector
checks the captured upload prefix for the **gzip magic** (`0x1f 0x8b`),
and if present, peeks one tar header out of the decompressed stream to
confirm a tar inside (a gzip-tar = `.tar.gz` / `.tgz`). The detection
is by content, never by filename - the SSH pipe carries no filename, so
this matches how every other format is recognized.

The shape is decided after the safe-untar (below), on the extracted
manifest:

- a root `index.html` -> **site**,
- otherwise -> **knowledge base**.

That is the whole rule. An archive surviving the safe-untar is served
whatever it holds, and the untar guards (path safety, the
decompression-bomb bound, the file-count and manifest-size caps) are the
only bound on what gets in.

The chosen shape is stored on the row and never re-derived at serve
time (see "Serving a directory"). Each deploy decides from its own
manifest, so a redeploy that adds a root `index.html` lands as a site.

Scope for this version is **gzip-tar only**. Plain (uncompressed) tar
and zip are natural follow-ons but out of scope here; an upload that
sniffs as zip or bare tar is rejected like any other unsupported type.

### Detection: unified diff as a format

The format gate also recognizes a **unified diff** (`git diff` /
`diff -u` output). Within `DetectKind`, after the gzip-tar and HTML
branches but BEFORE the Markdown fallback, the detector scans the upload
prefix for a real unified-diff hunk header matching
`@@ -<n>[,<n>] +<n>[,<n>] @@`. The hunk header is the gate: `diff --git`,
`--- ` / `+++ ` file headers, or `Index:` lines may strengthen the
signal but are not sufficient on their own, and a paste that merely
contains `+`/`-` lines (prose, source code, a markdown list) does NOT
match. This conservatism is deliberate - a false positive renders normal
text through diff2html, which looks broken, whereas a false negative just
falls through to the Markdown/HTML path. Detection is by content, never
by filename, matching every other format. `--type diff` (hint `"diff"`)
forces the kind; like the other text hints it still requires the bytes to
sniff as text, so a binary relabelled `diff` is rejected.

### Safe-untar (security-critical)

Untarring attacker-controlled bytes is the load-bearing risk, so the
extractor enforces three guards while it STREAMS the archive (never
"decompress fully, then validate"):

- **Path safety (zip-slip / tar traversal guard).** Every tar entry
  must be a regular file or a directory; symlinks, hardlinks, devices,
  FIFOs, and every other type are rejected outright (no following a
  symlink out of the site root, no hardlink games). Each entry's path
  is cleaned and rejected if it is absolute, contains a `..` segment,
  or otherwise escapes the site root, or is not valid UTF-8 (the
  manifest could not record the name as sent). The manifest only ever
  holds safe, site-root-relative paths.
- **Decompression-bomb guard.** Total UNCOMPRESSED bytes are tracked as
  the tar is streamed, and extraction ABORTS the instant the running
  total would exceed the identity's available quota (and a max-site-size
  cap). A tiny archive can expand to gigabytes, so the check is on the
  bytes as they are read out, never on the post-decompression result.
  The aborted upload writes nothing durable.
- **File-count and manifest-size caps.** The number of regular-file
  entries is capped (5000) and the total manifest path text is bounded
  (1 MiB), with a per-path length cap (1 KiB), so a "million tiny files"
  archive cannot exhaust file descriptors, inodes, or metadata-store
  space even though each file is small.
- **Archive input cap.** The compressed archive read is capped at the
  1 GiB max site size plus 64 MiB of framing headroom. The uncompressed
  bound alone does not bound the read: gzip members and deflate blocks
  that inflate to nothing can stream forever. Crossing it fails with
  *site archive exceeds the 1088 MiB cap*, never as a corrupt stream. A
  site is NOT held to the 100 MiB raw-byte fast-fail for single-file
  pastes; that cap applies only once the upload sniffs as a paste.

Any guard tripping aborts the whole deploy: a half-extracted site is
never persisted and never served (deploys are atomic - see Versioning
below).

### One artifact, not two aggregates

There is ONE stored thing. A paste and a site are the same aggregate at
different cardinalities, and modelling them separately was a mistake that cost
a duplicate implementation of every cross-cutting concern.

An **Artifact** is a slug, an owner, and a versioned **Manifest**:

- `Slug` - 8 chars from one alphabet and ONE namespace. A slug names exactly
  one artifact; the cross-family collision read that used to keep pastes and
  sites from colliding is gone, because there is no second family to collide
  with.
- `Identity` - the owner's SSH key fingerprint. Quota and capability gate.
- `Manifest` - the value object mapping each safe relative path to its file
  (object key, size, compressed size, content-type-by-extension).
- `PinnedVersion` / `LatestVersion`, `CreatedAt` / `UpdatedAt` - as before.

**A single document is a one-entry manifest at `/`.** That is the whole
difference between what used to be called a paste and what used to be called a
site: how many entries the manifest holds. Nothing in storage, quota,
enumeration, listing, deletion, or crash recovery distinguishes them.

The `Manifest` stays a pure value object: building it, looking a path up in it,
and deriving content-type from an extension are I/O-free domain operations.

### A version is a whole-manifest snapshot

Versioning applies to the artifact, uniformly. `versions/<slug>/<N>` holds a
MANIFEST, not a single blob reference:

- updating a single-file artifact writes a new one-entry manifest,
- redeploying a multi-file artifact writes a new N-entry manifest,
- `pin` selects a version, so it means the same thing for both.

Per-file versioning was rejected: it gives no coherent answer to "what did this
look like at version 3" and no sensible pin target.

**Stored shape.** The version row carries the encoded manifest, its upload id,
and a flat root descriptor (kind, size). A row without a manifest, or whose
manifest fails to decode, keeps its metadata but has no content to serve (see
"Blob storage backends → Entries without an object key").

The paste row names the version it serves and holds no manifest; a read loads
the one stored under that version. A row written with its own copy is read from
it until a version change rewrites the row.

Every version is written with a manifest, including a single document, whose
manifest is of length one at `/`. That is what lets a reader stop asking which
shape it holds.

The manifest lives INSIDE the served-content descriptor, not beside it, so the
head's existing "the whole served descriptor rolls, never one field" invariant
carries it. Insert, append, pin and unpin all roll the head from the version it
serves, which is why the head can answer a path lookup on its own - one read,
not a head read followed by a version read.

Two consequences worth stating:

**Multi-file artifacts gain version history, pin, and rollback.** Under the old
split, a redeploy destroyed the previous state and a bad deploy was
unrecoverable. Uniform versioning removes that cliff.

**A redeploy is an update.** It appends the new manifest as a version and the
previous one stays live, so a directory pins, rolls back and rolls forward like
any other artifact. An update has never thrown away what it replaced, and a
directory is not an exception.

It therefore charges like an update: every live version counts against quota,
but an object shared by several live versions is charged once (see "Redeploy
reuse"). An owner reclaims bytes only by deleting versions they no longer
retain.

**One artifact appears in one listing.** A directory is an artifact, so it is
enumerated by the artifact index. Anything that also reports it as a site would
show it twice and charge it twice - the same trap in two places.

### Storage

Each upload's files live under that upload's own prefix in the `BlobStore`
(see "Blob storage backends → Object keys"). A manifest entry carries its
object key, so resolving a file needs the manifest alone. A redeploy stages
every changed file under a new prefix, and a file unchanged from the version it
was computed against points at that version's object instead (see "Redeploy
reuse"). Shared objects never cross slugs.

A read resolves the root through the manifest: its `/` entry, else
`index.html`. The flat descriptor keeps kind and size and never names bytes, so
a stale flat field can never serve bytes the manifest does not.

A directory is written through the SAME insert a document uses, and every
caller supplies a manifest, carried into the stored descriptor verbatim. A
document supplies a one-entry manifest at `/` holding its object key. There is
no site-specific write path.

### Serving a directory

One head read answers every request. The head carries the served version's
whole descriptor including its manifest, so resolving a request path is a
manifest lookup on a value already in hand - not a head read followed by a
version read, and not a site lookup followed by a paste lookup.

**The shape is DECLARED, never inferred.** An artifact whose kind is `site` or
`knowledgebase` is a directory; anything else is a document. Counting manifest
entries would get a one-file directory wrong, serving it rendered instead of
handing back its bytes.

A document answers only at its own URL. A deeper path under it is a 404: paths
inside an artifact are a directory's affair.

Lookup resolves either shape. A document keys its single entry at `/`, having
no filename to be known by; a directory keys files by path and answers `/` with
its index. The root lookup checks `/` first and then `index.html`, so one
function serves both.

### SPA fallback (route vs. asset)

A built single-page app (React Router, Vue Router, SvelteKit in SPA
mode) uses client-side routes like `/about` or `/users/123` that are NOT
real files on disk. Landing at `/` works - the server serves the root
`index.html`, the bundle boots, and the router takes over. But a DIRECT
link to `/about`, or a REFRESH while on `/about`, hits the server for a
path with no manifest entry. Without a fallback the server 404s and the
app never loads.

The fix: when a request misses the manifest (it is neither a file nor a
directory index), the server serves the site's **root `index.html`** so
the SPA's JS loads and its router can render the route client-side -
*unless* the path looks like a real, missing static asset, in which case
it stays a **404**. Distinguishing the two is a pure, I/O-free decision
on the request path's last segment:

- **Looks like a ROUTE -> serve root `index.html` (HTTP 200).** The last
  path segment has **no extension** (`/about`, `/users/123`) or an
  **`.html` extension** (`/about.html` for a pre-rendered route that the
  build did not emit as a file). These are how client-side routers spell
  locations.
- **Looks like a missing ASSET -> 404.** The last path segment has a
  known **static-asset extension** (`.js`, `.mjs`, `.css`, `.json`,
  `.map`, `.png`, `.jpg`, `.jpeg`, `.gif`, `.webp`, `.avif`, `.svg`,
  `.ico`, `.woff`, `.woff2`, `.ttf`, `.otf`, `.eot`, `.wasm`, `.xml`,
  `.txt`, `.pdf`, `.webmanifest`, media such as `.mp4` / `.webm` /
  `.mp3`, pre-compressed `.gz` / `.br`, ...). A bundle that requests
  `/assets/app-deadbeef.js` and gets back `index.html` with a `200` and
  a `text/html` content-type would be a silent, confusing failure (the
  browser tries to execute HTML as a script); a clean `404` is the
  correct, debuggable answer for a genuinely-absent asset.

The heuristic is **extension-based on the last segment only**, never on
intermediate path components, so `/users/123/edit` (no trailing
extension) is a route and `/img/logo.png` (asset extension) is an asset.
An unknown extension (one not in the asset set and not `.html`) is
treated as a route and gets the `index.html` fallback - the asset set is
the deny-list; everything else falls back. The root `index.html` served
by the fallback carries the **same sandbox headers, cache posture, and
`200` status** as serving `index.html` directly; only the request path
differs.

The fallback is **default-on for every site**, not an opt-in flag. Two
reasons. First, the upload pipe is flagless by design
(`tar czf - site/ | ssh hostthis.dev` carries no filename and no
options), so there is no clean place for a user to signal opt-in at
upload time; a per-site flag would need a new column, new
deploy-time plumbing, and a new way to set it, for no UX win. Second,
the heuristic is **safe for plain static sites too**: a hand-written
multi-page site never requests a no-extension/`.html` path that isn't a
real file during normal navigation (its links point at real `.html`
files or real directories, which the manifest lookup already resolves),
and any asset it does request still 404s correctly when absent. So
default-on costs a plain static site nothing and saves every SPA the
broken-on-refresh experience. The opt-out is a file, not a flag: see the
next section.

### A site's own 404 page (`404.html`)

A site that ships a **root `404.html`** is a multi-page site, by the
convention static hosts share (Cloudflare Pages, GitHub Pages, Netlify):
static generators (Hugo, Jekyll, Astro, Docusaurus, a static Next.js
export) emit one, while SPA builds (Vite, Create React App) do not. Such a
site has **no SPA fallback**: every request that misses the manifest
(a missing asset, an unknown route, a directory without an index, a wrong
nested path) is answered with the bytes of that `404.html` and **status
404**. Real files, directory indexes and `/404.html` itself still serve
200 as before.

Unknown extensionless routes 404 too, not only missing assets, because a
site that declares its own not-found page is saying unknown paths are not
found; serving `index.html` with a 200 for them would hide broken links
from both visitors and crawlers. A client-routed SPA keeps working because
it ships no `404.html` (and a SPA that uses the GitHub Pages trick of a
`404.html` redirecting into the app still works through that redirect).
A site **without** a root `404.html` behaves exactly as the SPA fallback
above describes, with the bare `404 page not found` for a missing asset.

The 404 page is the site's stored HTML, so it carries the same sandbox
headers and policy as any stored file, with `Content-Type: text/html;
charset=utf-8` whatever its entry says. It carries **no validators**
(no `ETag`, no `Last-Modified`), ignores `Range` and the conditionals,
and is `Cache-Control: no-store`, so no browser keeps it as the missing
path's answer (the edge cache does, briefly: see "Caches"), and no `304` or
`206` ever stands for a miss.

Content-type is derived purely from the path's extension (an I/O-free
domain decision). An unknown extension is served as
`application/octet-stream` - never mislabeled as `text/html`, so an
unexpected file can't be coerced into running as script on the origin.
A `.md` / `.txt` file in a site is served raw as `text/plain` (NOT
rendered - a site serves its files; rendering markdown inside a
directory is the knowledge base shape, and a single-file markdown paste
renders its own bytes).

Site reads carry the **same sandbox headers** as HTML paste reads
(`X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`,
`Permissions-Policy` with capture for WebRTC) and the same cache posture. Files are served
**raw**: the site's own HTML/CSS/JS runs exactly as uploaded, secured
by per-subdomain origin isolation, not by sanitizing the bytes.

### Knowledge bases (a directory with no root index)

An archive with no root `index.html` is a **knowledge base**: the same
directory artifact, browsable and searchable as a set of documents
rather than served as a site. Pipe a folder of notes the way you pipe a
built site:

```
$ tar czf - docs/ | ssh hostthis.dev
https://abc12345.hostthis.dev
```

Its kind is `knowledgebase`, decided at deploy time from the extracted
manifest (see "Detection: gzip-tar as a format") and stored on the row,
so serving never re-derives it.

**What the shell serves.** A knowledge base is served by a fixed,
content-independent HTML page, exactly like the markdown, diff and log
shells: its ETag is the shell version and never varies with content. The
shell answers

- the root,
- any path resolving to a `.md` file in the manifest, and
- any path with no manifest entry that looks like a route rather than a
  missing asset, by the same last-segment rule the SPA fallback uses
  above. A missing `.js` or `.png` still 404s.

`?raw=1` on a `.md` path serves that file's raw bytes, the contract every
shell uses to fetch what it renders.

**What renders, and what is linked.** Markdown renders inside the shell.
An HTML file does not: it appears in the navigation and links out to its
own URL, where it serves raw exactly as a site's file does, because the
shell sanitizes what it renders while a site's HTML is meant to run as
itself on its own origin, and linking preserves both. Every other file
type (images, PDFs, CSS, data) likewise appears in the navigation and
links to its raw URL, served with the content-type its extension
implies.

**The root document.** The root renders `README.md` when the manifest
holds one, else the `.md` whose path sorts first, else a generated
listing of the base's files, which is what a base holding no markdown at
all shows. The listing is the shell's own: no response templates content
into a page.

**Rendering is client-side.** The shell loads the same vendored `marked`
plus `DOMPurify` the markdown paste shell loads and renders in the
browser; the server never renders markdown on the read path. Heading
anchors and the `#<heading-slug>` deep-link contract behave as they do
there, including the load-order rule (see "Deep links").

**Navigation.** The shell draws a left sidebar that browses the file list
ONE level at a time - the folder the reader is in, its child folders and
its files, with a control for the parent folder - breadcrumbs for the
current path, and a right sidebar table of contents built from the
current document's headings. A whole tree is not drawn: depth costs
indentation and rows without bounding either, while search reaches any
file at any depth. Entering a child folder moves the sidebar alone; the
document changes only when a file is opened, and opening one from
anywhere puts the sidebar in that document's folder. A search bar matches
file paths, headings and body text, entirely in the browser. Both
sidebars collapse to drawers on a narrow screen, so a base reads on a
phone.

The breadcrumb trail occupies ONE line. Where the path does not fit, its
middle collapses into a control that expands the whole path on demand and
collapses it again, and the first and last segments always survive.
Fitting is measured rather than counted, since four long names overflow a
bar that ten short ones sit in. Every visible segment moves the sidebar to
that folder.

Opening a document replaces the rendered content in place rather than
reloading the page, and the URL follows it, so a link to any document
loads the same thing directly. A link inside a document to another `.md`
file in the base navigates the shell the same way, without a reload. A
link that LEAVES the base says so before it is followed: it carries the
same external mark the file navigation uses and opens in a new tab, so
the base being read is never replaced. That covers a link to another
origin, a link elsewhere on this one, and a link to a non-markdown file
in this very base, which the shell cannot render and which serves raw at
its own URL. A non-web target (`mailto:`, `tel:`) carries the mark but is
followed in place, since a new tab for a mail client leaves an empty one
behind. A link whose target the sanitizer removed renders as plain text,
because a link that cannot go anywhere should not look like one. A path
naming a directory renders a listing of what is under it, the same
listing the root falls back to.

Bodies are indexed lazily in the background, bounded at **500 markdown
files or 8 MiB of markdown**, whichever comes first, and indexed in
path-sort order so the bound falls in a deterministic place. Beyond
either limit, or where a document could not be read, the interface
reports the index as partial and names which applies: a search box that
silently returns fewer results than the base holds is worse than
one that states its limit. Path matching still covers every file in the
base, because paths come from the file list rather than the bodies;
heading and body matching cover the indexed files.

**Security is unchanged.** Same sandbox headers, same origin isolation,
and the shell runs under the same `Content-Security-Policy` as the other
shells (`script-src 'self'`, `connect-src 'self'`, no inline script).
Non-markdown files are served raw, as they are for a site.

#### The file list (`?files=1`)

`?files=1` on a knowledge base URL returns the base's file paths as JSON.
That is how the shell builds its tree and its search index without the
server templating anything into the page. The list covers the whole base
whichever of its paths carries the query.

It is a **query on the existing slug route**, not a new path namespace,
so no file in the base can shadow it: a base holding `files.json` or a
`_files/` directory still serves those at their own paths. Like every
response from the base it is `public, no-cache` (see "Cache-Control
posture"), and a purge of the base covers it.

### Same security model as HTML pastes (not a new posture)

A static site introduces **no new security posture**. An HTML paste is
already served RAW (its JS runs) and is secured by **origin isolation**:
each paste gets its own subdomain, its own browser origin, and the same
response headers (see "HTML sandboxing"). Only the Markdown path is
sanitized, and in the browser: its shell renders the raw bytes through
DOMPurify. Raw HTML is never sanitized.

A static site is the SAME model: raw files, its own subdomain, the same
headers, the same origin isolation between sites and against the apex.
So this feature is not a new trust boundary - it is the existing
"raw HTML on an isolated origin" boundary applied to a directory of
files instead of one file. As with any hostthis URL, treat a site as
untrusted user content, the way you would a CodePen or a `github.io`
page. Path mode (`--mode path`, dev-only) collapses every site onto
the shared apex origin and breaks this isolation exactly as it does for
pastes; production runs subdomain mode.

### Reuse: identity, quota, versioning

Nothing about the product opinions changes for sites:

- **Identity** is the SSH key fingerprint, the same account a paste
  upload uses, gated by the same Sybil per-subnet admission.
- **Quota** counts every path in every retained version against the SAME
  per-identity cap, using each final manifest entry's stored (post-zstd)
  compressed size. Each entry keeps its uncompressed size, as `Size` for
  display and as `DecodedSize` for the read path (see "On-disk format");
  `CompressedSize` is the quota basis. The untar guard
  separately bounds the uncompressed running total against the owner's remaining
  allowance. The persisted charge is computed from the final normalized
  manifest, so duplicate archive entries that overwrite one path do not charge
  discarded staging attempts.
- **Versioning** reuses the paste-versioning shape where it is low-cost:
  a deploy to an OWNED site slug re-deploys the site in place (same slug,
  same URL, new immutable manifest), so rollback / history ride the
  existing machinery; otherwise a deploy lands as a fresh slug, matching
  whatever pastes do. Either way a deploy is ATOMIC - the new manifest
  only becomes the served one once every file is written and the
  manifest is persisted; a half-uploaded site never serves.

#### Deploy to an existing site slug (re-deploy in place)

Piping a gzip-tar archive to a slug positional arg
(`tar czf - -C site . | ssh hostthis.dev <slug>`) re-deploys the SITE
at that slug, in place, when the slug names a site the connecting key
owns. The slug and its URL are unchanged: the same `<slug>` serves the
new content. This is the static-site analogue of "Upload (update an
existing slug)" for pastes - the format gate (gzip magic) decides
site-vs-paste, the slug decides new-vs-update.

- **Ownership-gated, no existence leak.** A slug that names a site
  owned by a DIFFERENT key, or that does not exist as a site at all,
  returns *not found* (exit 4) - byte-for-byte the SAME shape as any
  other not-found, so a non-owner cannot probe for which slugs exist
  or who owns them. This matches the paste-update ownership posture
  exactly (see "Upload (update an existing slug)").
- **Atomic append.** Every file is staged under a new upload prefix first. The
  metadata operation then admits and publishes one immutable manifest version;
  a refused redeploy deletes that prefix. The old served version remains
  visible until publication finishes, and a half-finished deploy never serves
  a partial site.
- **Quota charges what the appended version adds.** A redeploy retains every
  prior live version, so it receives no replacement credit. Admission evaluates
  the owner's existing all-live charge plus the new version's charge: its
  stored bytes that the base does not already hold (see "Redeploy reuse").
  Deleting a version later releases exactly the bytes it frees.
- **Purges the slug.** Like a paste update, a re-deploy purges the slug's
  cached responses (see "Active invalidation"), so the next load of any file
  shows the new version.

A re-deploy to an existing slug NEVER lands as a fresh slug: the slug is
the explicit target. The fresh-random-slug path is only the no-slug
create case. The `EnsureUnique` slug collision dance (the
random-slug retry loop) does NOT apply to a targeted re-deploy.

### Immutable paths

By default every file of a site is revalidated on each load (see
"Cache-Control posture"). A site whose build puts content-hashed names in known
directories may say so, with a `.hostthis-immutable` file at the site root:

```
# vite
assets/
```

- **Format.** One directory prefix per line, relative to the site root, ending
  in `/`. Blank lines and lines starting `#` are skipped; surrounding space is
  ignored. At most 4 KiB and 16 prefixes. The root cannot be named, nor can an
  absolute path or one holding `.`, `..`, an empty segment or a backslash. An
  invalid file refuses the whole deploy, with an error naming the line.
- **Effect.** A file whose path starts with a listed prefix is served with
  `Cache-Control: public, max-age=31536000, immutable`, unless it is an HTML
  or XHTML page: a held page would be out of reach of every later redeploy or
  takedown, so a page is never immutable. Everything else is unchanged, as are
  the misses: a route-shaped miss under a prefix serves the
  root `index.html` with its usual posture, and a 404 stays a 404.
- **The owner's promise.** A browser that holds such a file does not ask again
  for a year, so a redeploy, delete or quarantine does not reach that copy. A
  listed directory must only hold files whose name changes with their bytes.
- **Per deploy.** The file is read from each archive and never stored or
  served, so it is not in `have`'s answer: a redeploy that omits it declares
  nothing, whatever its keep list carries. It is read only from the directory
  that becomes the site root; one anywhere else is dropped unread or ignored,
  and none is ever published. A knowledge base has
  no immutable files.

### Byte-identical validation harness

The static-site contract is "what you upload is what is served": every
file round-trips **byte-for-byte**, with the content-type its extension
implies; `/` and `/<dir>/` serve that directory's `index.html`; an
unmatched route serves the root `index.html` via the SPA fallback; and a
genuinely-missing asset 404s (with the site's own `404.html`, when it has
one). That contract is pinned by a validation
harness that deploys **real, framework-built sites** through the SAME
archive pipeline an `ssh` tar upload hits.

The harness ships four committed site fixtures under
`testdata/sitefixtures/`:

- three **vite SPA** builds - React (`react-router-dom`), Vue
  (`vue-router`), and Svelte (`svelte-routing`) - each with a home route
  plus an `/about` (and `/users/:id`) client-side route that is NOT a real
  file, so the SPA fallback is exercised against a genuine framework
  bundle, and
- a **plain-static** demo (hand-written `index.html` + `about.html` +
  `css/app.css` + `js/app.js`, no framework, no build step) so the
  round-trip is also proven for a multi-page site whose second page is a
  real file served directly, never via the fallback.

For each fixture the harness tars the build output, deploys it through the
real `DeploySite` use case over a real repo + blob store, then fetches every built file back from the Worker's public
surface and asserts the served bytes are byte-identical to the fixture
file, the content-type matches the extension, `/` serves the root
`index.html`, the deep route serves the root `index.html` via the SPA
fallback (200, index bytes), and a missing asset (`/assets/nope.js`) 404s.

The committed build output is the **known-good snapshot**: CI byte-compares
against it and never runs `npm`. The demo SOURCE and a `SHA256SUMS`
manifest are committed alongside each `dist/`; `make rebuild-site-fixtures`
regenerates both from source (`npm ci` + `vite build`, deterministic
because vite content-hashes asset names), and a snapshot test fails loudly
if any committed fixture file drifts from its pinned hash. `node_modules`
is gitignored - the fixtures need no toolchain to validate, only to
regenerate.
