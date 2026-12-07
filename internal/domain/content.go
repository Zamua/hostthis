package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ContentKind is what a paste is. Anything outside this set is rejected at the
// upload boundary, so the sandbox and renderer never see surprising bytes.
type ContentKind string

const (
	KindHTML     ContentKind = "html"
	KindMarkdown ContentKind = "markdown"
	// KindDiff is a unified diff, detected conservatively by a real hunk
	// header in the upload prefix (looksLikeDiff) and served like Markdown:
	// a content-independent shell that renders the raw bytes client-side. No
	// server-side diffing.
	KindDiff ContentKind = "diff"
	// KindSite is a gzip-tar archive of a static site, detected by the gzip
	// magic in the upload prefix. Whether a tar with web content is actually
	// inside is confirmed by the safe-untar, not by the format gate. Served
	// as a directory off its slug, not as one rendered file.
	KindSite ContentKind = "site"
	// KindKnowledgeBase is the other shape a gzip-tar archive lands as: a
	// directory with no root index.html, browsed as a set of documents rather
	// than served as a site. The shape is decided from the extracted manifest
	// (Manifest.ArchiveKind) and stored, so serving never re-derives it.
	KindKnowledgeBase ContentKind = "knowledgebase"
	// KindMermaid is Mermaid diagram source, detected by an opening diagram
	// keyword. Mermaid also renders inside a markdown paste's fenced blocks;
	// this kind is for a bare diagram uploaded on its own.
	KindMermaid ContentKind = "mermaid"
	// KindCSV is delimiter-separated tabular text (comma or tab), detected by
	// a consistent delimiter count across the prefix's lines.
	KindCSV ContentKind = "csv"
	// KindJSON is a JSON value or a JSONL stream, detected by parsing the
	// prefix rather than by punctuation heuristics.
	KindJSON ContentKind = "json"
	// KindFlamegraph is a profile in folded stack format: one line per unique
	// stack, frames joined by ';', then a sample count. Detected by that shape
	// rather than by any profiler's own format, because every profiler can
	// emit it and none of them agree on anything else.
	KindFlamegraph ContentKind = "flamegraph"
	// KindLog is structured logs as NDJSON, one record per line. Detected
	// before KindJSON, which would otherwise claim the same bytes and render a
	// log as a tree.
	KindLog ContentKind = "log"
	// KindText is textual content matching no richer format. The fallback, so
	// it is reached only once every other gate declines.
	KindText ContentKind = "text"
	// KindPDF is a PDF document, detected by the %PDF- signature. The only
	// accepted kind whose bytes are not text; it clears the same explicit-magic
	// bar KindSite does rather than being a fallback for unclassifiable bytes.
	KindPDF ContentKind = "pdf"
)

// IsDirectory reports whether the kind is served as a directory of files rather
// than as one rendered document. The shape is DECLARED by the kind: counting
// manifest entries would get a one-file directory wrong.
func (k ContentKind) IsDirectory() bool { return k == KindSite || k == KindKnowledgeBase }

// ErrUnsupportedKind is returned when content sniffs outside the accepted set.
// Callers match it with errors.Is; an *UnsupportedError also names the cause.
var ErrUnsupportedKind = errors.New("unsupported content (" + accepted() + ")")

// UnsupportedError is ErrUnsupportedKind with the reason this upload was
// refused. Its message is what the user sees on stderr.
type UnsupportedError struct{ Cause string }

func (e *UnsupportedError) Error() string {
	return "unsupported content: " + e.Cause + " (" + accepted() + ")"
}

// Is makes errors.Is(err, ErrUnsupportedKind) hold.
func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupportedKind }

// accepted names what an upload can be, read off the hint table so it cannot
// drift from what the gate takes.
func accepted() string {
	return "accepted: " + strings.Join(TypeNames(), ", ") + ", or a .tar.gz site"
}

// TypeNames lists the renderers a single-file upload can be, in the words
// `--type` takes.
func TypeNames() []string {
	names := make([]string, 0, len(textHints)+1)
	for _, h := range textHints {
		names = append(names, string(h.kind))
	}
	return append(names, string(KindPDF))
}

// ValidTypeHint reports whether DetectKind knows hint, as a bare word or a
// media type. "" is valid: it asks for sniffing.
func ValidTypeHint(hint string) bool {
	hint = normalizeHint(hint)
	if hint == "" || isArchiveHint(hint) || isPDFHint(hint) {
		return true
	}
	_, ok := textHintKind(hint)
	return ok
}

func normalizeHint(hint string) string { return strings.ToLower(strings.TrimSpace(hint)) }

func isArchiveHint(hint string) bool {
	return hint == "tgz" || hint == "tar.gz" ||
		hasAnyPrefix(hint, []string{"application/gzip", "application/x-gzip"})
}

func isPDFHint(hint string) bool {
	return hint == "pdf" || strings.HasPrefix(hint, "application/pdf")
}

func textHintKind(hint string) (ContentKind, bool) {
	for _, h := range textHints {
		if slices.Contains(h.exact, hint) || hasAnyPrefix(hint, h.prefixes) {
			return h.kind, true
		}
	}
	return "", false
}

// MaxPasteBytes is the per-paste size cap in COMPRESSED bytes (post-zstd, as
// written to the blob store). It bounds what one request can commit to
// storage; it is NOT a memory guard, because no path holds a payload whole
// (docs/spec/limits.md "Writes are constant-memory"). Typical HTML/Markdown
// compresses 5-10x.
const MaxPasteBytes = 10 << 20 // 10 MiB

// UserQuotaBytes caps the total compressed size of an identity's active pastes,
// counting every non-deleted version. A fairness limit on accumulated storage,
// independent of the per-request ceiling MaxPasteBytes.
//
// A var, not a const, so tests can shrink it: driving a total over the real
// limit would otherwise mean compressing 100+ MiB per test. Production never
// writes to it.
var UserQuotaBytes = 1 << 30 // 1 GiB

// QuotaLabel renders UserQuotaBytes for user-facing text, in GiB when it is a
// whole number of them.
func QuotaLabel() string {
	if UserQuotaBytes >= 1<<30 && UserQuotaBytes%(1<<30) == 0 {
		return fmt.Sprintf("%d GiB", UserQuotaBytes>>30)
	}
	return fmt.Sprintf("%d MiB", UserQuotaBytes>>20)
}

// HardRawByteCap fast-fails on RAW input bytes: the server stops reading after
// this many uncompressed bytes regardless of how well they would compress.
// Without it an attacker can stream an arbitrarily large payload to discover
// its compression ratio, and request memory is unbounded.
const HardRawByteCap = 100 << 20 // 100 MiB

// MIMESniffLen is how many leading bytes are enough to classify content. The
// sniffing algorithms this feeds are all defined over a bounded prefix.
const MIMESniffLen = 512

// SniffPrefixLen is how many leading bytes the upload pipeline captures for
// DetectKind. Larger than MIMESniffLen because the format heuristics need
// whole lines: one folded stack line can exceed 512 bytes, so a MIME-sized
// window can hold no complete line and no line-based gate can fire.
const SniffPrefixLen = 8192

// MIMESniffer reports a media type for a byte prefix, e.g. "text/plain;
// charset=utf-8". A PORT: the obvious implementation is net/http, which the
// domain must not depend on. The domain owns the RULE the sniff feeds (content
// must sniff as some flavour of text, so a binary payload is rejected even
// when labelled "html"), which is the security control that stops a type hint
// short-circuiting detection. Adapters supply http.DetectContentType; a test
// supplies whatever exercises its branch.
type MIMESniffer func(b []byte) string

// DetectKind classifies an upload prefix as a ContentKind, or returns
// ErrUnsupportedKind.
//
// HTML is whatever sniffs as text/html. Markdown is text/plain plus at least
// one structural cue: unstructured plain text is rejected, since unrendered
// text is not a hostthis use case.
//
// hint is an optional caller-supplied content type (e.g. a `--type` flag), ""
// to rely purely on sniffing. It biases the classifier but never bypasses the
// textual-content check, so a binary cannot be labelled `html` to smuggle it
// through and have it served as `Content-Type: text/html`.
func DetectKind(b []byte, hint string, sniffMIME MIMESniffer) (ContentKind, error) {
	hint = normalizeHint(hint)

	// Binary branches, by explicit format signature: the SSH pipe carries no
	// filename. A text hint disqualifies them, so a gzip or PDF stream cannot
	// be relabelled as HTML. Magic-gated, never a fallback for bytes that
	// failed to classify. Whether a tar with web content is inside the gzip
	// stream is the safe-untar's question.
	if HasGzipMagic(b) && (hint == "" || isArchiveHint(hint)) {
		return KindSite, nil
	}
	if HasPDFMagic(b) && (hint == "" || isPDFHint(hint)) {
		return KindPDF, nil
	}
	// A pdf hint without the signature is a rejection, not a relabelling: the
	// viewer would fail on the bytes and the Content-Type would be a lie.
	if isPDFHint(hint) {
		return "", &UnsupportedError{Cause: "--type pdf, but the input is not a PDF"}
	}

	sniff := b
	if len(sniff) > MIMESniffLen {
		sniff = sniff[:MIMESniffLen]
	}
	ct := sniffMIME(sniff)

	// Hint path: the label picks the renderer, but the bytes must still
	// sniff as some flavour of text. Binary is rejected even under a
	// "html" hint. An unrecognized hint rejects without falling back to
	// sniffing.
	if hint != "" {
		kind, ok := textHintKind(hint)
		switch {
		case isArchiveHint(hint):
			return "", &UnsupportedError{Cause: "--type " + hint + ", but the input is not a .tar.gz"}
		case !ok:
			return "", &UnsupportedError{Cause: fmt.Sprintf("unknown --type %q", hint)}
		case !strings.HasPrefix(ct, "text/"):
			return "", &UnsupportedError{Cause: fmt.Sprintf("--type %s needs text, but the input is binary", kind)}
		}
		return kind, nil
	}

	// No hint - pure sniffing. Ordered precision-first, because the cheap
	// checks are the imprecise ones: each gate below is specific enough that
	// ordinary prose never trips it, and markdown (the loosest, satisfied by a
	// single structural cue) must therefore run last.
	switch {
	case strings.HasPrefix(ct, "text/html"):
		return KindHTML, nil
	case strings.HasPrefix(ct, "text/plain"):
		if looksLikeDiff(b) {
			return KindDiff, nil
		}
		if looksLikeMermaid(b) {
			return KindMermaid, nil
		}
		if looksLikeFolded(b) {
			return KindFlamegraph, nil
		}
		// Before the JSON gate on purpose: logs ARE NDJSON, so JSON would
		// claim them and render a tree instead of a log.
		if looksLikeLog(b) {
			return KindLog, nil
		}
		if looksLikeJSON(b) {
			return KindJSON, nil
		}
		if looksLikeCSV(b) {
			return KindCSV, nil
		}
		if looksLikeMarkdown(b) {
			return KindMarkdown, nil
		}
		// The fallback. Reached only once every richer gate has declined, so
		// it cannot steal from them; it exists so textual content is rendered
		// with citable lines rather than refused.
		return KindText, nil
	default:
		return "", &UnsupportedError{Cause: "the input is binary"}
	}
}

// textHints maps a caller-supplied type hint (a bare word or a media type
// prefix, lowercased) to the textual kind it selects.
var textHints = []struct {
	exact    []string
	prefixes []string
	kind     ContentKind
}{
	{[]string{"html"}, []string{"text/html"}, KindHTML},
	{[]string{"md", "markdown"}, []string{"text/markdown"}, KindMarkdown},
	{[]string{"diff", "patch"}, []string{"text/x-diff", "text/x-patch"}, KindDiff},
	{[]string{"mermaid", "mmd"}, []string{"text/vnd.mermaid"}, KindMermaid},
	{[]string{"csv", "tsv"}, []string{"text/csv", "text/tab-separated-values"}, KindCSV},
	{[]string{"json", "jsonl", "ndjson"}, []string{"application/json"}, KindJSON},
	{[]string{"flamegraph", "flame", "folded"}, nil, KindFlamegraph},
	{[]string{"log", "logs", "ndjson-log"}, nil, KindLog},
	{[]string{"text", "txt"}, []string{"text/plain"}, KindText},
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// pdfMagic opens every PDF document. The version digits that follow are not
// checked: a viewer that cannot read the version will say so, and rejecting on
// it here would turn an unusual-but-valid file into "unsupported type".
var pdfMagic = []byte("%PDF-")

// HasPDFMagic reports whether the prefix opens with the PDF signature.
func HasPDFMagic(b []byte) bool { return bytes.HasPrefix(b, pdfMagic) }

// mermaidOpeners are the diagram keywords Mermaid accepts on the opening line.
// Matching the opener is what keeps this gate off prose: no English sentence
// begins with "sequenceDiagram".
var mermaidOpeners = []string{
	"graph ", "graph\n", "flowchart ", "sequenceDiagram", "classDiagram",
	"stateDiagram-v2", "stateDiagram", "erDiagram", "journey", "gantt",
	"pie ", "pie\n", "gitGraph", "mindmap", "timeline", "quadrantChart",
	"requirementDiagram", "C4Context", "sankey-beta", "xychart-beta",
	"block-beta", "packet-beta", "architecture-beta", "kanban", "radar-beta",
}

// looksLikeMermaid reports whether the first non-blank line opens a diagram.
// Mermaid's own front-matter and directive prefixes are skipped first, since
// both legally precede the opener.
func looksLikeMermaid(b []byte) bool {
	s := string(b)
	if len(s) > 1024 {
		s = s[:1024]
	}
	for line := range strings.SplitSeq(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || t == "---" || strings.HasPrefix(t, "%%") || strings.HasPrefix(t, "config:") {
			continue
		}
		for _, op := range mermaidOpeners {
			// The opener may be the whole line, so compare against the line
			// plus a newline to let space-suffixed openers match it.
			if strings.HasPrefix(t+"\n", op) {
				return true
			}
		}
		return false
	}
	return false
}

// looksLikeFolded reports whether the content is a folded stack profile:
// every line "frame;frame;frame <count>".
//
// Runs before the CSV gate: a C++ or Rust frame carries commas in its argument
// list, so such a profile would otherwise sniff as CSV. The gate is EVERY
// line, not most: a profile is machine-generated and uniform, so one prose
// line proves it is not one. The semicolon requirement keeps an ordinary
// numbered list out.
func looksLikeFolded(b []byte) bool {
	s := string(b)
	if len(s) > 8192 {
		s = s[:8192]
	}
	lines := strings.Split(s, "\n")
	var n, withSep int
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Frames may contain spaces (a C++ signature does), so the count is
		// the LAST field, never the second.
		idx := strings.LastIndexAny(line, " \t")
		stack := ""
		if idx >= 0 {
			stack = strings.TrimRight(line[:idx], " \t")
		}
		if idx < 0 || stack == "" || !isPositiveInt(line[idx+1:]) {
			// The caller sniffs a PREFIX, so the window's final line is
			// routinely cut mid-count. Only that line is forgiven; a malformed
			// line anywhere earlier is proof this is not a profile.
			if i == len(lines)-1 {
				continue
			}
			return false
		}
		n++
		if strings.Contains(stack, ";") {
			withSep++
		}
	}
	// Two lines is the floor: a single "word 12" is not evidence of anything.
	// Half carrying a separator allows the flat top-level frames a real
	// profile also contains without admitting a list that has none.
	return n >= 2 && withSep*2 >= n
}

func isPositiveInt(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// logTimeFields and logBodyFields are the field names a record is recognised
// by. No log format standardised these, so the union of what the common
// loggers emit is the only workable gate.
var logTimeFields = []string{"@timestamp", "timestamp", "ts", "time", "Time", "eventTime"}

var logBodyFields = []string{"level", "log.level", "severity", "lvl", "levelname", "message", "msg", "body", "Body"}

// looksLikeLog reports whether the content is structured logs as NDJSON.
//
// Runs BEFORE looksLikeJSON, which would otherwise claim the same bytes and
// render a log as a tree. The gate is a timestamp AND a level-or-message: a
// timestamp alone admits any time series, a message alone most config. Only a
// majority of lines need to match, since a real capture carries blank lines
// and OpenSearch bulk action lines.
func looksLikeLog(b []byte) bool {
	s := string(b)
	if len(s) > SniffPrefixLen {
		s = s[:SniffPrefixLen]
	}
	lines := strings.Split(s, "\n")
	var records, hits int
	for i, line := range lines {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") {
			// One non-object line is enough: NDJSON is machine-written and
			// uniform, so prose here means this is something else.
			return false
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			// The sniff window cuts the last line mid-object; anything
			// earlier that will not parse is not NDJSON.
			if i == len(lines)-1 {
				continue
			}
			return false
		}
		// A bulk action line ({"create":{}}, {"index":{...}}) is metadata
		// between documents, not a record. Skipping rather than failing is
		// what lets OpenSearch bulk exports through.
		if isBulkAction(m) {
			continue
		}
		records++
		if hasAnyKey(m, logTimeFields) && hasAnyKey(m, logBodyFields) {
			hits++
		} else if _, ok := m["stream"]; ok {
			if _, ok := m["values"]; ok {
				hits++ // Loki stream object: timestamps live inside values
			}
		}
	}
	return records >= 2 && hits*2 > records
}

func hasAnyKey(m map[string]json.RawMessage, keys []string) bool {
	return slices.ContainsFunc(keys, func(k string) bool { _, ok := m[k]; return ok })
}

// isBulkAction reports whether an NDJSON line is an Elasticsearch/OpenSearch
// bulk action rather than a document: a single key naming an operation.
func isBulkAction(m map[string]json.RawMessage) bool {
	return len(m) == 1 && hasAnyKey(m, []string{"index", "create", "update", "delete"})
}

// looksLikeJSON reports whether the content is a JSON value or a JSONL stream.
// Parsing is the gate rather than punctuation: `{` opens a JSON object and also
// a C function body, and only one of those unmarshals.
//
// The prefix may be truncated mid-value, so a failed parse of the whole input
// falls back to the FIRST LINE, which is complete for JSONL and for any
// pretty-printed document whose opening line is a bare bracket.
func looksLikeJSON(b []byte) bool {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" {
		return false
	}
	if c := trimmed[0]; c != '{' && c != '[' {
		// A bare scalar is valid JSON but indistinguishable from plain text,
		// and rendering `42` as a tree helps nobody.
		return false
	}
	if json.Valid([]byte(trimmed)) {
		return true
	}
	first, _, _ := strings.Cut(trimmed, "\n")
	first = strings.TrimSpace(first)
	if first == "{" || first == "[" {
		return true // pretty-printed, truncated by the sniff window
	}
	return json.Valid([]byte(first)) // JSONL: one complete value per line
}

// csvDelimiters are the separators looksLikeCSV will consider. Pipe is
// deliberately absent: a markdown table is pipe-separated and consistent, and
// it is markdown.
var csvDelimiters = []rune{',', '\t'}

// looksLikeCSV reports whether the prefix is delimiter-separated tabular text:
// a CONSISTENT field count of at least 3 across at least 3 lines. Two-column
// data is given up deliberately: prose wraps at punctuation, so "Hello, world"
// over two lines is a consistent 2-field table. A real 2-column CSV still
// renders under `--type csv`.
func looksLikeCSV(b []byte) bool {
	s := string(b)
	if len(s) > 4096 {
		s = s[:4096]
	}
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	// The sniff window can truncate the final line mid-field, which would show
	// a short count and fail an otherwise consistent file.
	if len(lines) > 3 && !strings.HasSuffix(s, "\n") {
		lines = lines[:len(lines)-1]
	}
	if len(lines) < 3 {
		return false
	}
	for _, d := range csvDelimiters {
		want := countFields(lines[0], d)
		if want < 3 {
			continue
		}
		consistent := true
		for _, line := range lines[1:] {
			if countFields(line, d) != want {
				consistent = false
				break
			}
		}
		if consistent {
			return true
		}
	}
	return false
}

// countFields counts delimiter-separated fields in one line, honouring RFC 4180
// double-quoted fields so an address like "Springfield, IL" counts as one.
func countFields(line string, delim rune) int {
	fields, inQuotes := 1, false
	for _, r := range line {
		switch {
		case r == '"':
			inQuotes = !inQuotes
		case r == delim && !inQuotes:
			fields++
		}
	}
	return fields
}

// looksLikeMarkdown reports whether the first 1 KB carries a markdown
// structural cue. The cue list is deliberately modest, because the failure
// modes are asymmetric: a false positive renders plain text as markdown
// (harmless, one <p>), a false negative rejects a real markdown doc.
func looksLikeMarkdown(b []byte) bool {
	head := b
	if len(head) > 1024 {
		head = head[:1024]
	}
	s := string(head)
	switch {
	case strings.Contains(s, "\n# "), strings.HasPrefix(s, "# "):
		return true // ATX heading
	case strings.Contains(s, "\n## "), strings.HasPrefix(s, "## "):
		return true
	case strings.Contains(s, "\n```"), strings.HasPrefix(s, "```"):
		return true // fenced code block
	case strings.Contains(s, "\n- "), strings.HasPrefix(s, "- "):
		return true // bullet list
	case strings.Contains(s, "\n* "), strings.HasPrefix(s, "* "):
		return true
	case strings.Contains(s, "\n> "), strings.HasPrefix(s, "> "):
		return true // blockquote
	case strings.Contains(s, "](http"):
		return true // inline link
	case strings.Contains(s, "\n---\n"):
		return true // setext/horizontal rule
	}
	return false
}

// hunkHeaderRe matches a unified-diff hunk header: "@@ -<n>[,<n>] +<n>[,<n>] @@".
// The counts after the comma are optional (a single-line hunk omits them); a
// trailing section heading is allowed and not matched. The load-bearing signal
// for diff detection: specific enough that ordinary text never produces it.
var hunkHeaderRe = regexp.MustCompile(`@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@`)

// looksLikeDiff reports whether the first 1 KB is a unified diff. The hunk
// header alone gates: `diff --git`, `--- ` / `+++ ` and `Index:` are neither
// sufficient nor required, so a markdown list carrying `+`/`-` lines is never
// mis-detected. A false positive renders text through diff2html (visibly
// broken); a false negative falls through to markdown.
//
// A hunk header AFTER a markdown code fence is QUOTED, a design doc showing a
// diff, and must render as markdown so its prose renders too; the markdown
// viewer draws the fence through the same diff renderer. The ordering test
// keeps a real diff OF a markdown file working: its hunk header comes first.
func looksLikeDiff(b []byte) bool {
	if len(b) > 1024 {
		b = b[:1024]
	}
	loc := hunkHeaderRe.FindIndex(b)
	if loc == nil {
		return false
	}
	fence := bytes.Index(b, []byte("```"))
	return fence < 0 || fence > loc[0]
}
