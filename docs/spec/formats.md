# Formats and file handling

Part of the [hostthis spec](../SPEC.md).

## Supported formats

HTML, Markdown, diff, Mermaid, PDF, CSV/TSV, JSON/JSONL, folded stacks
(flame graph), structured logs (NDJSON), and plain text.

Detection: by content sniffed from the first **8 KiB** of the upload, plus an
optional explicit `--type` flag. The MIME classification inside that gate
still reads only the first 512 bytes, which is all the sniffing algorithm
defines, but the per-format heuristics get the larger window: they need to
see structure, and a single line of a real profile or a wide CSV row can
exceed 512 bytes on its own, leaving the smaller window with no complete
line to judge. A Markdown paste is served as a
fixed, content-independent HTML shell that loads a bundled client-side
renderer (marked + DOMPurify); the shell fetches the raw Markdown bytes
(via `?raw`) and renders them in the browser.
The server streams the raw bytes with `io.Copy`, so its memory stays
constant regardless of paste size, mirroring the HTML serve path. The
shell follows the same sandboxing rules as user-supplied HTML, and
DOMPurify sanitizes the rendered output in the browser.

**Link-preview title.** Chat and message apps unfurl a shared link from
its markup alone and run no script, so a shell's title cannot come from
the client-side render. Each document version therefore records a title
when it is written: hostthisd derives it from the same leading bytes
`DetectKind` classifies (`domain.DocumentTitle`), with no second read.
Markdown takes its first ATX heading outside code fences and a leading
front matter block; every textual kind otherwise takes its first line
containing a letter or digit. The result is one line of printable text,
whitespace collapsed, capped at 80 characters with an ellipsis. HTML
serves its own bytes and its own `<title>`, and PDFs and directories
have no text prefix, so they record none. The title is stored as the
`Title` field of the version's root manifest entry, so it travels with
the version through every write, pin and unpin the manifest already
takes.

The served title is the served version's recorded title. The owner's
label (`--name` / `rename`) stays owner-only and never reaches the page.
A titled shell replaces the template's generic `<title>hostthis</title>`
with that title plus `og:title`, `og:type` (`article`) and
`twitter:card` (`summary`) meta tags, all HTML-escaped; an untitled shell (a version written before
titles or with none) is the template byte for byte. A knowledge base's
shell is untitled. A static site's files are never altered.

A **diff** paste is a unified diff (`git diff` / `diff -u` output). It is
served exactly like Markdown - a fixed, content-independent HTML shell
that loads a bundled client-side renderer, here
[diff2html](https://diff2html.xyz) + [highlight.js](https://highlightjs.org)
- and the shell fetches the raw diff bytes (via `?raw`) and renders them
in the browser. No server-side diffing: the
server only ever streams the raw bytes with `io.Copy`, so its memory stays
constant regardless of paste size, mirroring the HTML and Markdown paths.
The rendered view defaults to **line-by-line** (reads well on mobile) with
a control to switch to **side-by-side**; the choice is persisted in
`localStorage` so it sticks across pastes. Line-by-line lists the lines in the
order the diff has them (a block's deletions, then its additions); only
side-by-side puts resembling lines on one row. Additions are tinted green and
deletions red. Code inside the diff is
syntax-highlighted via highlight.js, and the view is dark-mode aware via
`prefers-color-scheme`. Detection is conservative (see "File handling ->
Format gate"): a paste must carry at least one real unified-diff hunk
header to auto-detect as a diff, so an ordinary text paste that merely
contains `+`/`-` lines is not mis-rendered; `--type diff` forces it.

**The paste footer.** A rendered markdown, diff or mermaid page ends with a
small bar: a link to the raw source (`?raw=1`), a button that copies it, and
`hostthis` with the date the paste was last updated (the raw read's
`Last-Modified`). Every code block in a markdown page has its own copy button,
in a strip above the code so it covers no text. The copy buttons appear only
where the browser offers a clipboard (a secure context). A page that failed to
render has no bar.

**Fenced blocks in a markdown paste.** A ` ```mermaid ` block becomes a
diagram, drawn by the same renderer the standalone mermaid kind uses and
fetched only when such a fence is present, so a prose paste never loads it.

A ` ```diff ` block stays a **code block**, tinted by leading character
(`+` green, `-` red, `@@` and file headers emphasised). The fence is a
LANGUAGE TAG in the same sense as ` ```java `: it asks for highlighting
inside a code block, not for the standalone diff viewer's chrome. Tinting
by leading character is the whole grammar, so it needs no highlighter
library and no lazy load at all.

A **mermaid** paste is a [Mermaid](https://mermaid.js.org) diagram source
(`graph`, `sequenceDiagram`, `flowchart`, ...). Same shape again: a fixed
shell fetches the raw source via `?raw` and renders it to SVG in the
browser, with [Pele](https://github.com/obsidianmd/pele), which reads
Mermaid syntax and draws in its own layout and visual style. Pele escapes
diagram text, drops script links and click callbacks, and filters styles;
a source it cannot parse shows its parse error instead of a diagram, with
no second renderer to fall back to. Mermaid also renders **inside markdown
pastes**: a fenced ` ```mermaid ` block in any markdown paste becomes a
diagram, and a block that fails to parse shows its source. The renderer is
~0.7 MB, so the markdown shell loads it **only when the fetched source
actually contains a mermaid fence** - a prose paste never pays for it.

A **pdf** paste renders through [pdf.js](https://mozilla.github.io/pdf.js/)
with **scripting disabled**, giving page navigation, text selection, and
per-page deep links. PDF is the first accepted kind whose bytes are not
text; see "File handling -> Format gate" for why that is a smaller step
than it looks.

A **csv** paste (also TSV) renders as a sortable table with inferred column
types and per-column statistics (row count, null count, distinct count,
min/max for numeric columns). A **json** paste (also JSONL) renders as a
collapsible tree with a filter box. Both are parsed in the browser from
the same `?raw` bytes; the server does not parse either format.

A **flamegraph** paste is a profile in **folded stack** format: one line
per unique stack, frames separated by `;`, then a space and an integer
sample count.

```
main;handleRequest;parseHeader 118
main;handleRequest;readBody 402
main;flush 27
```

That format was chosen because it is the one every profiler already
converts to. `perf script` via stackcollapse, Go's pprof, py-spy, async
profiler, and `dtrace` all emit or export it, so hostthis needs no
per-profiler parsing and no binary decoding. Accepting pprof's protobuf
directly was rejected for v1: it is gzipped protobuf, which cannot be
told apart from other gzipped bytes by sniffing without decoding it, and
the conversion is a single command on the producer's side.

The rendered view is an interactive flame graph: width is proportional to
samples, clicking a frame zooms to it, and a filter box highlights
matching frames and reports their combined share. Rendering is entirely
client-side from the `?raw` bytes, like every other kind. The renderer is
written for this shell rather than pulled in as a library, because the
whole algorithm is a prefix-tree aggregation plus a rectangle layout.

**A flame graph is not a timeline.** Frames are aggregated by stack, so
the x-axis is share of samples, not time; a wide frame means "much CPU",
never "ran for a long time". Profiles of work that is mostly waiting
(network, locks, disk) will look almost empty, which is information, not
a bug.

A **text** paste is anything textual that matches no richer format. It
renders with a line-number gutter, and every line is addressable: clicking
or tapping a number selects it, and a second click (shift) or tap extends
to a range, exactly as the diff viewer does. That addressability is the
whole value, and it is what the raw bytes cannot give.

Text is the **fallback**, never a competitor: it is reached only after
every other gate declines, so a document that looks like Markdown still
renders as Markdown. Before it existed, prose carrying no Markdown cue -
no heading, list, fence, blockquote or link - was rejected outright, which
meant a config file, a stack trace, or a transcript bounced.

Accepting it does not turn hostthis into a general file host. The bar is
unchanged: a rendered view has to beat the raw bytes, and a citable line
range does. The gate still requires the bytes to sniff as text, so nothing
binary reaches it.

A **log** paste is structured logs as NDJSON: one JSON object per line.
That is the shape Loki and OpenSearch both work in and what every JSON
logger emits, so it is the one format that covers the ecosystem rather
than any single tool. Three container shapes are unwrapped on the way in,
because they are what the tools actually export:

- Loki's stream objects, `{"stream":{...},"values":[[ts, line], ...]}`
- OpenSearch bulk NDJSON, whose *action* lines (`{"create":{}}`) alternate
  with documents and would otherwise render as empty records
- an OpenSearch search response, with records under `hits.hits[]._source`

Detection requires most lines to carry a recognisable timestamp **and** a
level or message field, under any of the usual names (`@timestamp`, `ts`,
`time`; `level`, `severity`; `message`, `msg`). It runs **before** the JSON
gate, which would otherwise claim NDJSON and render a log as a collapsible
tree - correct, but useless for reading logs.

The view adds what a log file cannot. A **query bar** takes field matchers
rather than a plain substring:

```
level=error status>=500 path=~^/p/ "connection reset"
```

Equality, negation (`!=`), numeric comparison (`>`, `>=`, `<`, `<=`),
regex (`=~`, `!~`), and quoted phrases matched against the whole record.
Terms combine with AND, which is what a reader narrowing an investigation
means; OR is available per-field as `level=error|warn`. Level chips write
into the same query rather than filtering separately, so there is one
mechanism and the URL describes the whole view.

A **volume histogram** buckets records over time. Dragging across it
selects a time window, which is the fastest way to get from "something
broke" to the minute it broke in.

Everything runs against the whole file in the browser, so filtering costs
no round trip. That is the one structural advantage a paste has over a
log service, and it is why the query bar can re-evaluate on every
keystroke.

A **field sidebar** lists every field the records actually carry, ordered
by coverage, with its distinct-value count and its top values as shares of
the current result set. Clicking a value filters to it; clicking a field
promotes it to its own column so values line up down the page. Both are
recomputed against the filtered set, so the sidebar describes what is on
screen rather than the whole file.

Fields already rendered as columns (time, level, message) are omitted:
listing them would offer the reader a way to print a field twice. Distinct
values are tracked up to a cap and reported as `200+` beyond it, because a
request-id field has one value per record and an exact count of those is
neither cheap nor useful.

**Clicking a record expands it** to every field it carries, each one
clickable to filter by that value, plus its raw JSON. Reading a value and
then retyping it into the query bar is the tedious half of an
investigation, so the value itself is the control.

An expanded record also offers **the records around it**, which are shown
even though the query excludes them. "What happened just before this
error" is the question a filtered log cannot otherwise answer without
abandoning the filter that found the error. Context records are dimmed and
marked so they can never be mistaken for matches.

**The view lives in the URL.** Query, time window and selection are all
in the fragment, so a filtered, time-boxed view is a link. A paste
service has no place to save a search, and it does not need one: the link
carries the data and the view together.

Uploads of unsupported types are **rejected** with one line (wrapped here)
that names the cause and what we accept, exit 1:

```
$ cat photo.jpg | ssh hostthis.dev
hostthis: unsupported content: the input is binary (accepted: html, markdown,
  diff, mermaid, csv, json, flamegraph, log, text, pdf, or a .tar.gz site)
```

A `--type` value the service does not know is a different mistake: a usage
error (exit 2) that lists the values, reported before any input is read.

This is deliberate scope. The inclusion test is not "can we store it" -
storage is format-blind and always has been - but:

> **Does the rendered view beat downloading the file?**

A CSV you can sort and summarise beats opening a spreadsheet; a PDF you
can link to page 7 of beats an attachment; a diagram beats a screenshot of
a diagram. An archive, an executable, or a video does not clear that bar,
so hostthis is not a general file host. Every accepted format expands the
surface for abuse and sandboxing edge cases, so each one has to earn it.

### Deep links (addressing a location inside a paste)

Every rendered kind accepts a URL **fragment** naming a place inside the
content, so a paste can be *cited* and not merely sent:

| Fragment | Kinds | Meaning |
| --- | --- | --- |
| `#<heading-slug>` | markdown, knowledge base | scroll to that heading |
| `#page=<n>` | pdf | that page |
| `#row=<n>` | csv | that row (1-based, excluding the header) |
| `#F<f>L<n>` / `#F<f>L<a>-L<b>` | diff | that line of file `f`, or that range |
| `#focus=<a;b;c>` | flamegraph | zoom to that stack |
| `#q=<text>` | flamegraph | highlight frames matching that text |
| `#focus=<a;b;c>&q=<text>` | flamegraph | both at once |
| `#L<n>` / `#L<a>-L<b>` | text, log | that line, or that range |

**A flame graph anchor names the stack, not a coordinate.** Frame indices
and pixel positions both change whenever the profile is re-recorded, so a
link written against one run would silently point somewhere else in the
next. The stack path is the only identifier stable across recordings, and
it stays readable in the URL. A `#focus=` naming a stack absent from the
profile resolves to the nearest ancestor that does exist rather than
failing, so a link taken from one run still lands usefully in the next.

Zoom and highlight combine because they are independent axes: a reader who
has zoomed and then searches would otherwise produce a URL describing only
the search, silently discarding the zoom that gives it meaning. The
fragment always states the viewer's whole state. `&` separates them, and
both values are percent-encoded, so a frame name containing `&` or `;`
survives the round trip.

**A diff line anchor carries the number the reader can SEE**, not a position:
the new-file line for context and added lines, the old-file line for deletions,
which is the only number those rows display. Anything else produces a link that
contradicts the page - an ordinal scheme numbering content rows made `#L75`
highlight the row whose gutter reads `180`.

`F<f>` scopes it to the f-th file, because the same line number occurs in every
file of a multi-file diff. A bare `#L<n>` is accepted and means file 1.

Those two numbering schemes can collide inside one file: a line deleted at old
line 17 and another added at new line 17 both display `17`. The bare number
resolves to the **new-file** row, since that is the line a reader shares.

**A range covers the rows between its endpoints, not the numbers between them.**
Gutter numbers are not consecutive across a deletion, so a range is resolved by
spanning rows and then clamped to the ones that exist - a hand-written range
running past the end of a hunk lands on the rows it does cover rather than
failing, and a range drawn over a deletion has no holes in it.

**Selecting a range needs no keyboard.** Shift-click extends from the last
selected line. A touch device has no shift key, so there a second tap extends
instead, and tapping any line inside the selection clears it. Escape also
clears. The two behaviours are chosen per input event, not per device, so a
touchscreen laptop follows whichever one the reader actually used.

The numbers are those of the **line-by-line** rendering. Side-by-side splits one
logical line across two rows, so a link resolved there would land differently: a
line link therefore switches the view when it is RESOLVED. That override happens
only at resolve time (load, or a hashchange), never on a re-render, so a reader
who presses side-by-side while a line link sits in the URL is not yanked back.

Fragments are chosen over query parameters deliberately: a fragment is
never sent to the server, so deep links add no routing, cost no extra
request, and leave every URL a single cacheable representation. The
viewers also *produce* them - clicking a line number, row, or heading
anchor rewrites `location.hash` in place so the address bar always holds a
copyable deep link.

**The load order rule.** Every kind here renders client-side after an async
`?raw` fetch, so the browser's native fragment scroll fires against an
empty document and lands at the top. A shell MUST therefore resolve the
fragment *itself* after render, and again on `hashchange`. This is a
property of the client-render architecture, not of any one viewer: any new
shell has the same obligation.

---

## File handling

- **Per-paste hard cap**: 10 MiB of COMPRESSED bytes (post-zstd),
  separate from the 1 GiB per-identity quota (see Limits).
  Compression-aware: heavily redundant content (typical HTML/Markdown)
  compresses 5–10×, so a user can upload ~50–100 MiB of text and still
  fit; binary or already-compressed payloads compress poorly and hit the
  cap fast.
- **Hard raw-byte fast-fail**: 100 MiB. To prevent an attacker from
  streaming arbitrary bytes forever just to discover whether they
  compress under the cap, the server stops reading after 100 MiB of
  INPUT regardless of how well it compresses. Anything that requires
  reading more than that is "too big to evaluate" and rejected with
  `upload exceeds 100 MiB before compression`. Generous enough that no legitimate
  text payload ever hits this; tight enough to bound the read. It
  binds single-file pastes only; a site archive has its own input cap
  (see "Safe-untar").
- **Format gate**: accept only supported content types. Server sniffs the
  first 512 bytes for content type via `http.DetectContentType` and
  cross-checks any explicit `--type` flag. Unsupported content is rejected
  with a clear error pointing at what we accept - no silent fallback to
  `attachment` rendering.

  Detection order among the text kinds is precision-first, because the
  cheap checks are the imprecise ones: **diff** (a real unified-diff hunk
  header `@@ -<n>[,<n>] +<n>[,<n>] @@`), then **mermaid** (an opening
  diagram keyword on the first non-blank line), then **json** (the prefix
  parses as a JSON value), then **csv** (a consistent delimiter count
  across the first several lines), then **markdown** (any structural cue),
  which is the loosest and so must run last. Each gate is specific enough
  that ordinary prose never trips it; `--type` forces any kind.

  A hunk header appearing AFTER a markdown code fence is **quoted**, not
  the document's own format, so that document is markdown. This is what
  lets a design doc show a diff without its prose being served as diff
  noise, and nothing is lost by it: the markdown viewer draws a fenced
  diff through the same renderer the diff kind uses. The ordering test is
  what keeps a real diff OF a markdown file working - there the hunk
  header comes first and the fence is part of the diffed content.

- **Binary kinds pass the same gate, not a hole in it.** PDF is accepted
  by its `%PDF-` magic exactly as a site archive is accepted by its gzip
  magic - an explicit format signature, checked in the same function,
  never a fallback for "bytes we could not classify." The textual branches
  still reject binary under a text hint, so `--type html` cannot smuggle a
  binary through and have it served as `text/html`.

  What makes this a small step rather than a new posture: hostthis already
  stores and serves arbitrary bytes with correct content types inside site
  archives, and every paste already gets its own origin. A PDF kind adds a
  viewer and a single-file upload path, not a new storage capability and
  not a new sandbox boundary. The PDF is served with `Content-Type:
  application/pdf` and rendered by pdf.js with scripting disabled, so an
  embedded-JS PDF cannot execute.
- **Streaming I/O**: server reads stdin as a stream (no full-buffer
  allocation) through two sinks: a zstd writer into a temporary spill
  file and a raw-byte counter (the 100 MiB fast-fail). After EOF, the
  spill file's size is compared against the 10 MiB cap. If it fits, the
  file streams to the configured `BlobStore` under the upload's own
  prefix (see "Blob storage backends → Object keys"). If not, the upload
  is rejected with `upload exceeds the 10 MiB cap after compression; your bytes
  compress to <actual> - try removing binary data` and the spill file is
  discarded.
- **Storage backend**: the Worker's payload binding, under the
  upload's own `uploads/<upload-id>/<n>` keys. See "Blob storage backends".
  Markdown and diff are never rendered on the read path: such a read
  either streams the raw bytes (when the client asks for them via `?raw`)
  or serves the fixed client-render shell, so server memory is constant
  regardless of paste size.
- **Storage compression**: all blob bytes are persisted zstd-encoded
  (level 3, 1 MiB window) by the storage layer, identically on every blob
  backend. Encoders are pooled and single-threaded, so an in-flight upload
  costs about one window of memory however many arrive at once.
  Compression is invisible above the BlobStore interface. See "Blob
  storage backends → On-disk format" for the header and how a read treats
  an object without it.
