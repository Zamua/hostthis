package domain

import (
	"errors"
	"path"
	"strconv"
	"strings"
	"time"
)

// Site is the aggregate for a static-site upload: a directory of files served
// off a single slug. The Manifest maps each safe relative path to the object
// holding its bytes, every one under UploadID's prefix.
type Site struct {
	Slug     Slug
	Identity Identity // owner; "key:<fp>" - quota AND ownership gate
	// Kind is the directory shape this deploy landed as, decided from its own
	// manifest (ArchiveKind) and stored: site or knowledgebase.
	Kind     ContentKind
	UploadID string   // prefix holding this deploy's objects
	Manifest Manifest // path -> object key + size + content-type
	// Base is the version a redeploy was computed against; zero shares
	// nothing (docs/SPEC.md "Redeploy reuse").
	Base      int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ManifestEntry is one file in a site. ContentType is a function of the
// path's extension alone, no I/O.
type ManifestEntry struct {
	// Key is the object holding the file's bytes, under its upload's prefix.
	// An entry without one names no bytes.
	Key string
	// Offset and Length locate the file's stored bytes inside a pack. A zero
	// Length is the whole object.
	Offset int64 `json:",omitempty"`
	Length int64 `json:",omitempty"`
	// Size is the decoded bytes, for display. Entries written before
	// DecodedSize existed may hold 0 or the stored length here, so no read
	// trusts it.
	Size int
	// DecodedSize is the decoded bytes, recorded by every current write path;
	// the read path's Content-Length. 0 is unknown, an empty file included.
	DecodedSize    int    `json:",omitempty"`
	CompressedSize int    // stored post-zstd bytes; the quota basis (matches how pastes charge)
	ContentType    string // by extension; see ContentTypeForPath

	// Kind is the RENDER kind (markdown, diff, ...), richer than ContentType:
	// several kinds share text/plain and are told apart by sniffing. A
	// single-document paste keeps its detected kind; a file inside a directory
	// leaves it empty and is served raw.
	Kind string
	// Digest is the hex SHA-256 of the decoded bytes. A redeploy reuses by it,
	// and it is the entry's ETag. Empty on entries written before it.
	Digest string `json:",omitempty"`
	// Title is a single document's title for link previews (DocumentTitle),
	// stored with the version it describes. Empty on a file inside a
	// directory, on a document with none, and on entries written before it.
	Title string `json:",omitempty"`
	// Immutable marks a site file under a prefix the owner declared
	// immutable.
	Immutable bool `json:",omitempty"`
}

// Ref is where the entry's stored bytes live.
func (e ManifestEntry) Ref() BlobRef {
	return BlobRef{Key: e.Key, Offset: e.Offset, Length: e.Length}
}

// Validator is the entry's HTTP validator: its content digest, which follows
// the bytes wherever they are stored. Without one, the key suffices, since
// objects never change, plus the offset when several files share one pack.
func (e ManifestEntry) Validator() string {
	if e.Digest != "" {
		return "sha256-" + e.Digest
	}
	if e.Length > 0 {
		return e.Key + "@" + strconv.FormatInt(e.Offset, 10)
	}
	return e.Key
}

// DecodedLength is the entry's recorded decoded length, and whether it has
// one.
func (e ManifestEntry) DecodedLength() (int, bool) {
	if e.DecodedSize <= 0 {
		return 0, false
	}
	return e.DecodedSize, true
}

// Manifest maps each safe, site-root-relative path to its blob ref. Pure
// value object: every operation on it is I/O-free.
//
// Paths are always cleaned, slash-separated, and relative (never leading "/"),
// enforced by the safe-untar that produces them.
type Manifest struct {
	Files map[string]ManifestEntry
	// ImmutablePrefixes is what the deploy's archive declared, for
	// ApplyImmutable. Not stored: the entries carry the result.
	ImmutablePrefixes []string `json:"-"`
}

// Limits on a single site deploy. These bound the untar so a hostile archive
// cannot exhaust file descriptors, inodes, or metadata-store space even when
// each file is tiny.
const (
	// MaxSiteFiles caps the number of regular-file entries in one site.
	MaxSiteFiles = 5000
	// MaxSitePathLen caps a single entry's cleaned path length, so a
	// pathological deep/long name can't bloat the manifest.
	MaxSitePathLen = 1024
	// MaxManifestBytes bounds the total size of all path strings in a
	// manifest, a guard on metadata-store footprint independent of the file
	// count.
	MaxManifestBytes = 1 << 20 // 1 MiB of path text
	// MaxSiteBytes caps the total UNCOMPRESSED bytes a single site may extract
	// to; the effective cap is the smaller of this and the identity's remaining
	// quota. Its own value rather than an alias of UserQuotaBytes because that
	// is a var and a const cannot reference one; MaxSiteBytesMatchesQuota pins
	// the two equal.
	MaxSiteBytes = 1 << 30 // 1 GiB, tracking UserQuotaBytes
	// MaxSiteArchiveBytes caps the COMPRESSED archive one deploy reads. The
	// uncompressed cap alone does not bound the read, since gzip members and
	// deflate blocks that inflate to nothing can stream forever. The headroom
	// covers gzip and tar framing around MaxSiteBytes of incompressible files.
	MaxSiteArchiveBytes = MaxSiteBytes + 64<<20
)

// Errors the safe-untar surfaces. All abort the whole deploy: a
// half-extracted site is never persisted.
var (
	// ErrUnsafeArchive is the zip-slip / tar-traversal guard: a tar entry that
	// is not a regular file or directory (symlink, hardlink, device, FIFO), or
	// whose path is absolute, contains "..", or otherwise escapes the site root.
	ErrUnsafeArchive = errors.New("archive contains an unsafe entry (symlink, traversal, non-regular file, or a name that is not UTF-8)")
	// ErrArchiveTooLarge is the decompression-bomb guard: the running
	// uncompressed total would exceed the site/quota byte cap mid-stream.
	ErrArchiveTooLarge = errors.New("archive expands beyond the allowed size")
	// ErrTooManyFiles is returned when the entry count would exceed
	// MaxSiteFiles or the manifest path text would exceed MaxManifestBytes.
	ErrTooManyFiles = errors.New("archive has too many files")
)

// NewManifest returns an empty manifest.
func NewManifest() Manifest { return Manifest{Files: make(map[string]ManifestEntry)} }

// Add records one file at the cleaned relative path. The caller (the
// safe-untar) is responsible for having cleaned + validated the path.
func (m Manifest) Add(p string, e ManifestEntry) { m.Files[p] = e }

// commonLeadingDir returns the single top-level directory shared by EVERY
// file, or "" when the files live at the root or span more than one top-level
// directory.
func (m Manifest) commonLeadingDir() string {
	prefix := ""
	first := true
	for p := range m.Files {
		before, _, ok := strings.Cut(p, "/")
		if !ok {
			return "" // a file sits at the root; nothing to strip
		}
		top := before
		if first {
			prefix, first = top, false
		} else if top != prefix {
			return "" // files span multiple top-level dirs
		}
	}
	return prefix
}

// StripCommonLeadingDir removes a single shared top-level directory from every
// path when ALL files live under it, so `tar czf - site/` serves index.html at
// the root. No-op otherwise. Stripping a shared prefix preserves distinctness,
// so it can never collide two entries onto one key.
func (m *Manifest) StripCommonLeadingDir() {
	dir := m.commonLeadingDir()
	if dir == "" {
		return
	}
	stripped := make(map[string]ManifestEntry, len(m.Files))
	for p, e := range m.Files {
		stripped[strings.TrimPrefix(p, dir+"/")] = e
	}
	m.Files = stripped
}

// Lookup resolves a request path to a manifest entry, applying the
// directory-index rule:
//
//   - "" or "/" or any path ending in "/" resolves to "<dir>index.html"
//     if that entry exists.
//   - an exact path match serves that file.
//   - a path that names a directory (its "<p>/index.html" exists) also
//     resolves to that index, so "/blog" and "/blog/" both work.
//
// No SPA fallback and no traversal here: an unmatched path is a clean miss the
// HTTP layer turns into a 404.
func (m Manifest) Lookup(reqPath string) (ManifestEntry, bool) {
	clean := strings.TrimPrefix(reqPath, "/")

	if clean == "" || strings.HasSuffix(clean, "/") {
		// A single document keys its one entry at Root, having no filename to
		// be known by; a directory keys files by their path and answers "/"
		// with its index. Checking Root first is what lets one lookup resolve
		// either shape.
		if clean == "" {
			if e, ok := m.Files[Root]; ok {
				return e, true
			}
		}
		idx := clean + "index.html"
		if e, ok := m.Files[idx]; ok {
			return e, true
		}
		return ManifestEntry{}, false
	}

	if e, ok := m.Files[clean]; ok {
		return e, true
	}

	// Bare directory name (no trailing slash) with an index.html under it.
	if e, ok := m.Files[clean+"/index.html"]; ok {
		return e, true
	}

	return ManifestEntry{}, false
}

// File resolves reqPath to the entry stored at EXACTLY that path, with none of
// Lookup's directory-index rule: in a knowledge base a directory is a place to
// list, so resolving "/guide" or "/guide/" to a nested index.html would serve
// that HTML raw where the shell owes a listing.
//
// The root resolves only to the Root KEY, which a single document keys its one
// entry at, having no filename to be known by. A directory keys nothing there,
// so its root misses and belongs to whatever serves it.
func (m Manifest) File(reqPath string) (ManifestEntry, bool) {
	if reqPath == "" || reqPath == Root {
		e, ok := m.Files[Root]
		return e, ok
	}
	clean := strings.TrimPrefix(reqPath, "/")
	if strings.HasSuffix(clean, "/") {
		return ManifestEntry{}, false
	}
	e, ok := m.Files[clean]
	return e, ok
}

// fileType is one known extension's serving policy: the content type its files
// are served as, and whether a manifest MISS on it is a 404 (a real static
// asset) rather than the SPA index (a client-side route).
type fileType struct {
	contentType string
	asset       bool
}

// fileTypes is the ONE table of known file extensions, so an extension cannot
// be admitted as an asset while having no content type.
//
// Enumerating the ASSET set rather than the route set makes a novel route
// shape default to the SPA index instead of a 404. ".html" is deliberately not
// an asset: a missing ".html" path is a pre-rendered route the build did not
// emit, so it routes through the SPA too (SPEC.md "SPA fallback").
var fileTypes = map[string]fileType{
	// Markup + prose: known types, but a miss is a ROUTE, not a 404.
	".html": {contentType: "text/html; charset=utf-8"},
	".htm":  {contentType: "text/html; charset=utf-8"},
	// A site serves markdown raw; rendering it is the single-file paste and
	// knowledge base path. Plain text so it isn't run as markup.
	".md":       {contentType: "text/plain; charset=utf-8"},
	".markdown": {contentType: "text/plain; charset=utf-8"},

	// Scripts, styles, structured data.
	".css":         {contentType: "text/css; charset=utf-8", asset: true},
	".js":          {contentType: "text/javascript; charset=utf-8", asset: true},
	".mjs":         {contentType: "text/javascript; charset=utf-8", asset: true},
	".cjs":         {contentType: "text/javascript; charset=utf-8", asset: true},
	".json":        {contentType: "application/json; charset=utf-8", asset: true},
	".map":         {contentType: "application/json; charset=utf-8", asset: true},
	".xml":         {contentType: "application/xml; charset=utf-8", asset: true},
	".txt":         {contentType: "text/plain; charset=utf-8", asset: true},
	".csv":         {contentType: "text/csv; charset=utf-8", asset: true},
	".pdf":         {contentType: "application/pdf", asset: true},
	".wasm":        {contentType: "application/wasm", asset: true},
	".webmanifest": {contentType: "application/manifest+json; charset=utf-8", asset: true},

	// Images.
	".png":  {contentType: "image/png", asset: true},
	".jpg":  {contentType: "image/jpeg", asset: true},
	".jpeg": {contentType: "image/jpeg", asset: true},
	".gif":  {contentType: "image/gif", asset: true},
	".webp": {contentType: "image/webp", asset: true},
	".avif": {contentType: "image/avif", asset: true},
	".svg":  {contentType: "image/svg+xml", asset: true},
	".ico":  {contentType: "image/x-icon", asset: true},
	".bmp":  {contentType: "image/bmp", asset: true},

	// Fonts.
	".woff":  {contentType: "font/woff", asset: true},
	".woff2": {contentType: "font/woff2", asset: true},
	".ttf":   {contentType: "font/ttf", asset: true},
	".otf":   {contentType: "font/otf", asset: true},
	".eot":   {contentType: "application/vnd.ms-fontobject", asset: true},

	// Media: a missing one must 404, not get served the index.html as text/html.
	".mp4":  {contentType: "video/mp4", asset: true},
	".webm": {contentType: "video/webm", asset: true},
	".mov":  {contentType: "video/quicktime", asset: true},
	".m4v":  {contentType: "video/x-m4v", asset: true},
	".ogv":  {contentType: "video/ogg", asset: true},
	".mp3":  {contentType: "audio/mpeg", asset: true},
	".wav":  {contentType: "audio/wav", asset: true},
	".ogg":  {contentType: "audio/ogg", asset: true},
	".flac": {contentType: "audio/flac", asset: true},
	".m4a":  {contentType: "audio/mp4", asset: true},
	".aac":  {contentType: "audio/aac", asset: true},

	// Pre-compressed bundles + opaque data. Brotli has no registered media
	// type, and .bin/.dat carry arbitrary bytes, so the download default IS
	// their correct type.
	".gz":  {contentType: "application/gzip", asset: true},
	".br":  {contentType: "application/octet-stream", asset: true},
	".zip": {contentType: "application/zip", asset: true},
	".bin": {contentType: "application/octet-stream", asset: true},
	".dat": {contentType: "application/octet-stream", asset: true},
}

// assetExtensions is the SPA fallback's asset set, DERIVED from fileTypes so
// the two can never disagree about which extensions exist.
var assetExtensions = func() map[string]struct{} {
	out := make(map[string]struct{}, len(fileTypes))
	for ext, ft := range fileTypes {
		if ft.asset {
			out[ext] = struct{}{}
		}
	}
	return out
}()

// LooksLikeAsset reports whether reqPath's LAST segment has a known
// static-asset extension, so "/users/123/edit" is a route and "/img/logo.png"
// is an asset. The rule a manifest MISS is judged by: a route-shaped miss
// resolves to a page, an asset-shaped one stays a 404.
func LooksLikeAsset(reqPath string) bool {
	ext := strings.ToLower(path.Ext(path.Base(reqPath)))
	_, ok := assetExtensions[ext]
	return ok
}

// NotFoundPage is a site's own not-found page, by the static-host
// convention: a site holding one at its root is a multi-page site, whose
// every miss serves that page with a 404 and never falls back to index.html.
const NotFoundPage = "404.html"

// NotFoundPage returns the site's root 404.html, when it has a stored one.
func (m Manifest) NotFoundPage() (ManifestEntry, bool) {
	e, ok := m.Files[NotFoundPage]
	return e, ok && e.Key != ""
}

// LookupWithSPAFallback resolves reqPath like Lookup, but on a miss a path
// that looks like a client-side ROUTE (no extension, or ".html") resolves to
// the site's ROOT index.html, while a missing static ASSET stays a miss. A
// site with a NotFoundPage has no fallback: every miss stays a miss, which
// the read path answers with that page.
//
//   - hit && !viaFallback: a direct manifest entry.
//   - hit && viaFallback: the root index.html for a client-side route, served
//     200 exactly as if "/" were requested.
//   - !hit: a 404, a missing asset, a route on a site with no root index, or
//     any miss on a site with a NotFoundPage.
func (m Manifest) LookupWithSPAFallback(reqPath string) (entry ManifestEntry, hit, viaFallback bool) {
	if e, ok := m.Lookup(reqPath); ok {
		return e, true, false
	}
	if _, ok := m.NotFoundPage(); ok || LooksLikeAsset(reqPath) {
		return ManifestEntry{}, false, false
	}
	if e, ok := m.Files["index.html"]; ok {
		return e, true, true
	}
	return ManifestEntry{}, false, false
}

// ArchiveKind is the shape an extracted archive is stored as: a root index.html
// makes it a site, anything else a knowledge base. The root lookup is the whole
// rule, so an archive is accepted whatever else it holds.
func (m Manifest) ArchiveKind() ContentKind {
	if _, ok := m.Lookup(Root); ok {
		return KindSite
	}
	return KindKnowledgeBase
}

// IsMarkdownPath reports whether a path is markdown by extension: what a
// knowledge base renders in its shell, as opposed to links to as a raw file.
func IsMarkdownPath(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".md", ".markdown":
		return true
	}
	return false
}

// Size is the total UNCOMPRESSED bytes of every file, counted per PATH: every
// path is its own stored object, identical bytes included.
func (m Manifest) Size() int {
	var total int
	for _, e := range m.Files {
		total += e.Size
	}
	return total
}

// CompressedSize is the total STORED (post-zstd) bytes of every file, counted
// per PATH on the same basis as Size. The quota basis.
func (m Manifest) CompressedSize() int {
	var total int
	for _, e := range m.Files {
		total += e.CompressedSize
	}
	return total
}

// ContentTypeForPath maps a file extension to a content-type, purely by name,
// through fileTypes. An unknown extension gets application/octet-stream so it
// is served as a download, never mislabeled as text/html (which would let
// arbitrary bytes run as script on the origin).
//
// The ONE place content-type is decided for site files: it is a domain
// decision (a property of the name), not an infrastructure one.
func ContentTypeForPath(p string) string {
	if ft, ok := fileTypes[strings.ToLower(path.Ext(p))]; ok {
		return ft.contentType
	}
	return "application/octet-stream"
}

// VersionRelease is what deleting one version frees: whole upload prefixes and
// single objects, decided in the delete's commit from its live neighbours, and
// the bytes of charge released. Listed is false for an answer that names only
// Upload, from a store that predates reuse.
type VersionRelease struct {
	Upload   string
	Prefixes []string
	Keys     []string
	Freed    int
	Listed   bool
}
