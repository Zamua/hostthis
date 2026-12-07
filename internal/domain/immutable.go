package domain

import (
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
)

// ImmutableListName is the archive file naming the path prefixes whose files
// browsers may keep for good (docs/spec/sites.md "Immutable paths"). It is never
// stored or served.
const ImmutableListName = ".hostthis-immutable"

const (
	// MaxImmutableListBytes caps the list file.
	MaxImmutableListBytes = 4 << 10
	// MaxImmutablePrefixes caps the prefixes it names.
	MaxImmutablePrefixes = 16
)

// ErrBadImmutableList refuses a deploy whose immutable list is not valid.
var ErrBadImmutableList = errors.New("bad " + ImmutableListName)

// ParseImmutableList reads one directory prefix per line, relative to the site
// root and ending in "/". Blank lines and lines starting "#" are skipped. The
// root itself cannot be named.
func ParseImmutableList(r io.Reader) ([]string, error) {
	bad := func(format string, a ...any) ([]string, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{ErrBadImmutableList}, a...)...)
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxImmutableListBytes+1))
	if err != nil {
		return bad("%v", err)
	}
	if len(data) > MaxImmutableListBytes {
		return bad("longer than %d bytes", MaxImmutableListBytes)
	}
	var prefixes []string
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		dir := path.Clean(line)
		if line != dir+"/" || path.IsAbs(line) || dir == "." || dir == ".." ||
			strings.HasPrefix(dir, "../") || strings.Contains(line, `\`) {
			return bad("%q is not a directory under the site root such as assets/", line)
		}
		prefixes = append(prefixes, line)
	}
	if len(prefixes) > MaxImmutablePrefixes {
		return bad("more than %d prefixes", MaxImmutablePrefixes)
	}
	return prefixes, nil
}

// ApplyImmutable marks the files under the declared prefixes and clears every
// other mark, such as one carried over from the base version. Only a site has
// immutable files, and a page is never one: a held copy of it would be out of
// reach of every later redeploy or takedown. Call once the manifest holds every file.
func (m Manifest) ApplyImmutable() {
	site := m.ArchiveKind() == KindSite
	for p, e := range m.Files {
		page := strings.HasPrefix(e.ContentType, "text/html") || strings.HasPrefix(e.ContentType, "application/xhtml+xml")
		e.Immutable = site && !page && slices.ContainsFunc(m.ImmutablePrefixes, func(prefix string) bool {
			return strings.HasPrefix(p, prefix)
		})
		m.Files[p] = e
	}
}
