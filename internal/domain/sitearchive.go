package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"path"
	"strings"
)

// Site-archive extraction rules, over format-neutral entries. No guard here is
// about tar: they concern paths, counts and bytes, and would be identical for a
// zip or a directory walk. An adapter owns the codec; this owns the policy.

// ArchiveEntryKind is what an entry is, independent of the archive's encoding.
// A format adapter maps its own type codes onto these.
type ArchiveEntryKind int

const (
	// EntryOther is symlinks, hardlinks, devices, FIFOs. Always rejected: this
	// category carries the link-following and device-node attacks.
	EntryOther ArchiveEntryKind = iota
	EntryFile
	EntryDir
)

// ArchiveEntry is one entry's metadata, format-neutral.
type ArchiveEntry struct {
	Name string // the raw, UNTRUSTED path as the archive declares it
	Size int64  // ADVISORY only; a lying header must not be believed
	Kind ArchiveEntryKind

	// TypeCode is the adapter's own type value, carried only so a rejection
	// message can name what was in the archive. Never decided on.
	TypeCode int
}

// SiteExtractor applies the site-upload guards across a stream of entries and
// accumulates a Manifest. One extractor per archive; not concurrent-safe.
//
// Every guard aborts the whole deploy on trip, so a partially extracted site is
// never published:
//
//   - only regular files and directories.
//   - paths cleaned, and rejected if absolute, containing "..", or escaping the
//     site root.
//   - the running uncompressed total is capped, measured as bytes are read
//     rather than taken from the declared size.
//   - file-count, entry-count, path-length and manifest-size caps.
type SiteExtractor struct {
	capBytes int64
	running  int64
	files    int
	entries  int
	// pathBytes is the running byte length of the manifest's path keys, kept
	// across Adds because re-summing the manifest per file is quadratic in an
	// entry count the client controls. A path is counted once, so it stays
	// exact when an archive repeats one.
	pathBytes int
	man       Manifest
	// keep is the archive's keep list, and keepRel where it was found.
	keep    *KeepList
	keepRel string
	keepErr error
	// immutable holds the immutable list found in each directory that could
	// turn out to be the site root.
	immutable    map[string]immutableList
	immutableErr error
}

type immutableList struct {
	prefixes []string
	err      error
}

// NewSiteExtractor starts an extraction with quotaBudget bytes available. The
// effective cap is min(quotaBudget, MaxSiteBytes).
func NewSiteExtractor(quotaBudget int64) *SiteExtractor {
	return &SiteExtractor{
		capBytes: max(min(quotaBudget, int64(MaxSiteBytes)), 0),
		man:      NewManifest(),

		immutable: map[string]immutableList{},
	}
}

// Add applies every guard to one entry and, if admissible, streams its bytes to
// sink and records it.
//
// The byte cap is enforced on what is actually READ from body, not on ent.Size:
// a header that under-reports could stream past a cap that already approved it.
func (e *SiteExtractor) Add(ent ArchiveEntry, body io.Reader, sink FileSink) error {
	// TOTAL entries are bounded, not just admitted files, or an archive of a
	// million directories would be unbounded.
	e.entries++
	if e.entries > MaxSiteFiles {
		return fmt.Errorf("%w: more than %d archive entries", ErrTooManyFiles, MaxSiteFiles)
	}

	switch ent.Kind {
	case EntryDir:
		// Not recorded (the manifest is files only), but still validated.
		if _, err := cleanArchivePath(ent.Name); err != nil {
			return err
		}
		return nil
	case EntryFile:
		// Fall through.
	default:
		return fmt.Errorf("%w: %q has disallowed type %d", ErrUnsafeArchive, ent.Name, ent.TypeCode)
	}

	rel, err := cleanArchivePath(ent.Name)
	if err != nil {
		return err
	}
	if rel == "" {
		return nil // cleans to nothing (e.g. "./")
	}
	if isJunkPath(rel) {
		// OS-generated sidecar: never published, never counted toward a cap.
		return nil
	}
	if path.Base(rel) == KeepListName {
		return e.addKeepList(rel, body)
	}
	if path.Base(rel) == ImmutableListName {
		// One level deep at most, as a keep list.
		if strings.Count(rel, "/") <= 1 {
			prefixes, err := ParseImmutableList(body)
			e.immutable[path.Dir(rel)] = immutableList{prefixes, err}
		}
		return nil
	}
	if len(rel) > MaxSitePathLen {
		return fmt.Errorf("%w: path %q exceeds %d bytes", ErrTooManyFiles, rel, MaxSitePathLen)
	}

	e.files++
	if e.files > MaxSiteFiles {
		return fmt.Errorf("%w: more than %d files", ErrTooManyFiles, MaxSiteFiles)
	}

	capped := &cappedReader{r: body, running: &e.running, capBytes: e.capBytes}
	hashed := &DigestReader{r: capped, h: sha256.New()}
	ref, compressedSize, err := sink.Store(rel, hashed, ent.Size)
	if err != nil {
		if errors.Is(err, ErrArchiveTooLarge) {
			return ErrArchiveTooLarge
		}
		return fmt.Errorf("store %q: %w", rel, err)
	}
	// The counter can trip exactly at EOF, leaving Store to return cleanly.
	if capped.tripped {
		return ErrArchiveTooLarge
	}

	// Charged only for a path the manifest does not already hold, so the running
	// total equals the sum of the manifest's key lengths even when an archive
	// repeats a path.
	if _, dup := e.man.Files[rel]; !dup {
		e.pathBytes += len(rel)
	}
	e.man.Add(rel, ManifestEntry{
		Key:            ref.Key,
		Offset:         ref.Offset,
		Length:         ref.Length,
		Size:           int(capped.read),
		DecodedSize:    int(capped.read),
		CompressedSize: compressedSize,
		ContentType:    ContentTypeForPath(rel),
		Digest:         hashed.Digest(),
	})

	// Checked incrementally, so a flood of long names aborts before the map
	// grows.
	if e.pathBytes > MaxManifestBytes {
		return fmt.Errorf("%w: manifest path text exceeds %d bytes", ErrTooManyFiles, MaxManifestBytes)
	}
	return nil
}

// Finish returns the manifest. Call once, after the last Add.
func (e *SiteExtractor) Finish() Manifest {
	root := e.stripToRoot()
	list := e.immutable[root]
	e.man.ImmutablePrefixes, e.immutableErr = list.prefixes, list.err
	return e.man
}

// stripToRoot makes the manifest's paths relative to the site root and returns
// the archive directory that is the root ("." for the top).
func (e *SiteExtractor) stripToRoot() string {
	// Strip a shared top-level directory so `tar czf - site/` serves index.html
	// at the root. No-op when files are at root or span multiple directories.
	if e.keep == nil {
		dir := e.man.commonLeadingDir()
		e.man.StripCommonLeadingDir()
		if dir == "" {
			return "."
		}
		return dir
	}
	// A keep list's directory IS the site root: the files it names are
	// root-relative, so the sent files must be stripped to the same root,
	// never by the shared-directory guess.
	root := path.Dir(e.keepRel)
	if root == "." {
		return root
	}
	stripped := make(map[string]ManifestEntry, len(e.man.Files))
	for p, entry := range e.man.Files {
		rel, ok := strings.CutPrefix(p, root+"/")
		if !ok {
			e.keepErr = fmt.Errorf("%w: %s is outside %s/, where %s is", ErrBadKeepList, p, root, KeepListName)
			return root
		}
		stripped[rel] = entry
	}
	e.man.Files = stripped
	return root
}

// ImmutableErr is the site root's immutable list being invalid, read after
// Finish.
func (e *SiteExtractor) ImmutableErr() error { return e.immutableErr }

// KeepErr is a keep list that cannot define the site root, read after Finish.
func (e *SiteExtractor) KeepErr() error { return e.keepErr }

// KeepList is the archive's keep list at the site root, read after Finish.
func (e *SiteExtractor) KeepList() (KeepList, bool) {
	if e.keep == nil {
		return KeepList{}, false
	}
	return *e.keep, true
}

// addKeepList reads a keep list one level deep at most; deeper ones are
// ignored. Neither is stored or counted as a file.
func (e *SiteExtractor) addKeepList(rel string, body io.Reader) error {
	if strings.Count(rel, "/") > 1 {
		return nil
	}
	if e.keep != nil {
		return fmt.Errorf("%w: more than one %s", ErrBadKeepList, KeepListName)
	}
	kl, err := ParseKeepList(body)
	if err != nil {
		return err
	}
	e.keep, e.keepRel = &kl, rel
	return nil
}

// DigestReader hashes what it passes on. A FileSink reads its Digest once the
// file is consumed, which is how a sink can skip storing bytes it already
// holds.
type DigestReader struct {
	r io.Reader
	h hash.Hash
}

func (d *DigestReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	d.h.Write(p[:n])
	return n, err
}

// Digest is the hex SHA-256 of everything read so far.
func (d *DigestReader) Digest() string {
	return hex.EncodeToString(d.h.Sum(nil))
}
