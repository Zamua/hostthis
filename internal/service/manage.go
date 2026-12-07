package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/mime"
)

// PasteAdmin is the persistence interface for everything except "create a new
// paste". internal/worker.PasteRepo satisfies it.
type PasteAdmin interface {
	Get(domain.Slug) (domain.Paste, error)
	ListByOwner(owner string) ([]domain.Paste, error)
	// Delete and SetName take the caller-authorized paste identity + CreatedAt
	// so the storage layer can re-check them INSIDE its {slug} transaction: the
	// service ownership check runs outside any transaction, so a delete+re-mint
	// of the same slug in the window would otherwise let the op hit a different
	// paste. CreatedAt is immutable per paste, so it names the exact instance.
	// Delete answers with the upload id of every version it removed, taken
	// inside its commit: a read afterwards could name a re-minted slug's uploads.
	Delete(slug domain.Slug, wantIdentity domain.Identity, wantCreatedAt time.Time) (uploadIDs []string, err error)
	SetName(slug domain.Slug, name string, wantIdentity domain.Identity, wantCreatedAt time.Time) error
	SetPinnedVersion(domain.Slug, string, domain.Version) error
	Unpin(domain.Slug, string) error
	// AppendVersionWithQuotaCheck records uploadID on the new version, so a
	// later delete can name the prefix holding its bytes.
	AppendVersionWithQuotaCheck(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
		uploadID string, manifest domain.Manifest, size int, userCap int64, now time.Time) (domain.AppendResult, error)
	ListVersions(domain.Slug) ([]domain.Version, error)
	GetVersion(domain.Slug, int) (domain.Version, error)
	// IsVersionServed reports whether ver is the version the URL serves,
	// decided from the authoritative head + rows (never a disposable read
	// cache), so the delete guard below can never free the served blob.
	IsVersionServed(domain.Slug, int) (bool, error)
	// DeleteVersion answers with the tombstoned version's upload id, empty for
	// a version recorded without one.
	DeleteVersion(domain.Slug, string, int) (domain.VersionRelease, error)
	SumActiveBytesByOwner(owner string, now time.Time) (int, error)
	OwnerFirstSeen(owner string) (time.Time, error)
	// OwnerSummary is whoami's roll-up in one call: count + first-seen +
	// paste bytes + site bytes. The used total is PasteBytes + SiteBytes,
	// so a repo whose site bytes already live in the paste sum reports
	// SiteBytes zero.
	OwnerSummary(owner string, now time.Time) (domain.OwnerSummary, error)
	// DropStaleOwnerEntry removes slug from owner's OWN index when the
	// authoritative paste row is ABSENT and the entry is old enough to be
	// residue rather than a mid-insert (a crash between Delete's two
	// transactions strands one). When a paste row exists, any owner, or the
	// entry is young, it drops nothing and reports false, so existence stays
	// collapsed to not-found. True means the guarded drop was attempted; a
	// stamp-changing race makes it a no-op a later delete retries. A repo whose
	// delete cannot strand residue always reports false.
	DropStaleOwnerEntry(slug domain.Slug, owner string) (bool, error)
}

// ErrNotFound is returned when a paste / version doesn't exist. An owner-gated
// read of a slug owned by someone else maps here too, so existence never leaks
// to outsiders.
var ErrNotFound = errors.New("service: not found")

// ErrQuarantined tells an owner their paste is quarantined by the operator.
var ErrQuarantined = errors.New("service: this paste is quarantined by the operator")

// ErrInvalidName is returned by Create and Rename when the name violates the length /
// unicode rules.
var ErrInvalidName = errors.New("service: name must be 1–60 printable Unicode chars, no newlines")

// Manage is the verb-level service. Each method maps to one ssh verb (or HTTP
// endpoint) and is owner-gated.
type Manage struct {
	// Sniff classifies bytes for DetectKind's text-only rule. A PORT
	// (domain.MIMESniffer).
	Sniff   domain.MIMESniffer
	Repo    PasteAdmin
	Blob    BlobUnit    // per-upload writes, streaming reads, prefix deletes
	KeyGate *KeyGate    // optional; populates WhoamiInfo.Session when set
	Screen  *ScreenGate // optional; screens each update before it is committed
	// UploadIDs mints each upload's id, which decides where its bytes are
	// stored (docs/SPEC.md "Pod storage"). nil stores them in the bucket.
	UploadIDs UploadIDSource
	// StagingDir holds upload spill files; "" is the OS temp dir.
	StagingDir string
	Now        func() time.Time
	// Logger records object deletions that fail after the outcome is decided.
	// nil discards.
	Logger *slog.Logger
}

func NewManage(repo PasteAdmin, blob BlobUnit) *Manage {
	return &Manage{Repo: repo, Blob: blob, Now: time.Now, Sniff: mime.Detect}
}

// requireOwner returns the paste if owner owns it, else ErrNotFound.
func (m *Manage) requireOwner(slug domain.Slug, owner domain.Owner) (domain.Paste, error) {
	p, err := m.Repo.Get(slug)
	if err != nil {
		// Only the owner learns that the slug exists and why it is withheld.
		if q, ok := errors.AsType[*domain.QuarantinedError](err); ok && q.Identity == owner.Identity() {
			return domain.Paste{}, ErrQuarantined
		}
		return domain.Paste{}, ErrNotFound
	}
	if p.Identity != owner.Identity() {
		// Don't leak existence; surface as ErrNotFound at the boundary.
		return domain.Paste{}, ErrNotFound
	}
	return p, nil
}

// List returns the owner's pastes.
func (m *Manage) List(owner domain.Owner) ([]domain.Paste, error) {
	return m.Repo.ListByOwner(owner.String())
}

// Show streams the bytes + paste metadata for owner-controlled read. The
// caller MUST Close the reader.
//
// Streamed: the DECOMPRESSED document can be an order of magnitude larger than
// the compressed per-paste cap that bounds everything else (docs/SPEC.md
// "Reads are constant-memory too").
func (m *Manage) Show(slug domain.Slug, owner domain.Owner) (domain.Paste, io.ReadCloser, error) {
	p, err := m.requireOwner(slug, owner)
	if err != nil {
		return domain.Paste{}, nil, err
	}
	root := p.RootEntry()
	if root.Key == "" {
		return domain.Paste{}, nil, ErrNotFound
	}
	rc, _, err := m.Blob.Read(context.Background(), root)
	if err != nil {
		return domain.Paste{}, nil, fmt.Errorf("blob: %w", err)
	}
	return p, rc, nil
}

// UpdateResult tells the SSH layer whether the paste was pinned at update
// time, in which case the new version was saved but is not being served.
type UpdateResult struct {
	Paste     domain.Paste
	PrevKind  domain.ContentKind // the kind the slug held before this update
	NewKind   domain.ContentKind // the kind this update was detected as
	NewSize   int                // this update's bytes, before compression
	NewVer    int
	WasPinned bool
	PinnedAt  int // ver_num of the still-served version if WasPinned
}

// Update appends a new version to an existing slug. On an UNPINNED paste the
// new version also becomes the served one; on a PINNED paste the pin holds and
// the new version is recorded but not served.
//
// ctx ends the blob write early (a client that left); the metadata commit
// runs to its end regardless, so its outcome is never left unknown.
func (m *Manage) Update(ctx context.Context, slug domain.Slug, owner domain.Owner, body io.Reader, typeHint string) (UpdateResult, error) {
	uploadID, err := m.UploadIDs.next(owner)
	if err != nil {
		return UpdateResult{}, fmt.Errorf("upload id: %w", err)
	}
	staged, err := streamUpload(body, m.StagingDir)
	defer staged.discard()
	switch {
	case errors.Is(err, errRawCapExceeded):
		return UpdateResult{}, ErrRawTooLarge
	case errors.Is(err, errCompressedCapExceeded):
		return UpdateResult{}, ErrCompressedTooLarge
	case err != nil:
		return UpdateResult{}, fmt.Errorf("%w: %w", errStaging, err)
	}
	if staged.RawSize == 0 {
		return UpdateResult{}, ErrEmptyUpload
	}
	existing, err := m.requireOwner(slug, owner)
	if err != nil {
		return UpdateResult{}, err
	}
	kind, err := domain.DetectKind(staged.Prefix, typeHint, m.Sniff)
	if err != nil {
		return UpdateResult{}, err
	}
	// KindSite (a gzip-tar archive) is not a paste: accepting it here would
	// skip the deploy pipeline's safe-untar guards.
	if kind == domain.KindSite {
		return UpdateResult{}, &domain.UnsupportedError{Cause: "a .tar.gz site is uploaded without --type"}
	}
	if err := m.Screen.checkStaged(owner, staged, existing.Name); err != nil {
		return UpdateResult{}, err
	}
	now := m.Now().UTC()
	key := domain.UploadObjectKey(uploadID, 0)
	if err := m.Blob.StagePrecompressed(ctx, key, staged.File, staged.encodedSize()); err != nil {
		// A failed put can still leave a partial object, and no metadata names it.
		discardUpload(m.Blob, m.Logger, uploadID)
		if class, terr := classifyCommitErr(err); class != commitOther {
			return UpdateResult{}, terr
		}
		return UpdateResult{}, fmt.Errorf("blob write: %w", err)
	}
	res, err := m.Repo.AppendVersionWithQuotaCheck(
		context.Background(), slug, existing.Generation, kind, uploadID, documentManifest(key, kind, staged),
		staged.CompressedSize, int64(domain.UserQuotaBytes), now,
	)
	if err != nil {
		abandonUpload(m.Blob, m.Logger, uploadID, err)
		_, terr := classifyCommitErr(err)
		return UpdateResult{}, terr
	}
	p, err := m.Repo.Get(slug) // re-read so caller sees the updated UpdatedAt
	if err != nil {
		return UpdateResult{}, err
	}
	return UpdateResult{
		Paste:     p,
		PrevKind:  existing.Kind,
		NewKind:   kind,
		NewSize:   int(staged.RawSize),
		NewVer:    res.NewVer,
		WasPinned: res.WasPinned,
		PinnedAt:  existing.PinnedVersion,
	}, nil
}

// Rename sets the human label. Empty string clears it.
func (m *Manage) Rename(slug domain.Slug, owner domain.Owner, name string) error {
	p, err := m.requireOwner(slug, owner)
	if err != nil {
		return err
	}
	if name != "" {
		if !validName(name) {
			return ErrInvalidName
		}
	}
	return m.Repo.SetName(slug, name, p.Identity, p.CreatedAt)
}

// Delete removes a paste and its versions, then deletes every removed version's
// bytes. A delete whose paste row is already gone but whose slug lingers in the
// caller's own index heals that residue and succeeds (docs/SPEC.md "Delete
// heals its own lost tail").
func (m *Manage) Delete(slug domain.Slug, owner domain.Owner) error {
	p, err := m.requireOwner(slug, owner)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		// A crash between delete's two transactions can strand the slug in the
		// caller's own index with no row behind it. Dropping that residue is
		// this verb's job. The repo drops nothing unless the row is absent AND
		// the slug sits in the CALLER's index, so a live slug, whoever owns it,
		// still answers not-found.
		healed, herr := m.Repo.DropStaleOwnerEntry(slug, owner.String())
		if herr != nil {
			return fmt.Errorf("heal stale owner entry: %w", herr)
		}
		if !healed {
			return ErrNotFound
		}
		return nil
	}
	uploads, err := m.Repo.Delete(slug, p.Identity, p.CreatedAt)
	if err != nil {
		return err
	}
	// Bytes go only after the removal commits, so no read that starts
	// afterwards follows a row to missing objects.
	for _, id := range uploads {
		discardUpload(m.Blob, m.Logger, id)
	}
	return nil
}

// Versions returns the slug's full history (newest first), including
// tombstoned rows, which the `versions` verb renders with a `deleted` marker.
func (m *Manage) Versions(slug domain.Slug, owner domain.Owner) ([]domain.Version, error) {
	if _, err := m.requireOwner(slug, owner); err != nil {
		return nil, err
	}
	return m.Repo.ListVersions(slug)
}

// DeleteVersionResult reports what DeleteVersion did so the SSH layer can
// format messaging like "deleted v2. freed 187.3k.".
type DeleteVersionResult struct {
	VerNum     int
	FreedBytes int
}

// ErrVersionAlreadyDeleted is returned when the target version is already a
// tombstone. The caller chooses soft success or hard error.
var ErrVersionAlreadyDeleted = errors.New("service: version already deleted")

// ErrVersionOutOfRange is a version number below 1.
var ErrVersionOutOfRange = errors.New("version must be >= 1")

// ErrVersionCurrentlyServed is returned when the target version is the one the
// URL serves. Freeing it requires `pin` to a different version, or `unpin`.
var ErrVersionCurrentlyServed = errors.New("service: version is currently served by the URL; pin a different version first")

// DeleteVersion tombstones a single version, then deletes its bytes.
// Refused when:
//   - paste doesn't exist or owner doesn't match → ErrNotFound
//   - target version doesn't exist → ErrNotFound
//   - target is already tombstoned → ErrVersionAlreadyDeleted
//   - target is the version the URL currently serves → ErrVersionCurrentlyServed
//
// The freed byte count is the charge the delete released, which is less than
// the version's size when its neighbours share its objects.
func (m *Manage) DeleteVersion(slug domain.Slug, owner domain.Owner, verNum int) (DeleteVersionResult, error) {
	paste, err := m.requireOwner(slug, owner)
	if err != nil {
		return DeleteVersionResult{}, err
	}
	if verNum < 1 {
		return DeleteVersionResult{}, ErrVersionOutOfRange
	}
	target, err := m.Repo.GetVersion(slug, verNum)
	if err != nil {
		return DeleteVersionResult{}, ErrNotFound
	}
	if target.Deleted {
		return DeleteVersionResult{VerNum: verNum, FreedBytes: 0}, ErrVersionAlreadyDeleted
	}

	// The served-version guard decides from the authoritative head + rows, not
	// from any read cache (docs/SPEC.md "The version index cache"): a stale
	// cache must never let this free the served version's blob.
	served, err := m.Repo.IsVersionServed(slug, verNum)
	if err != nil {
		return DeleteVersionResult{}, err
	}
	if served {
		return DeleteVersionResult{}, ErrVersionCurrentlyServed
	}

	release, err := m.Repo.DeleteVersion(slug, paste.Generation, verNum)
	if err != nil {
		if errors.Is(err, domain.ErrVersionCurrentlyServed) {
			return DeleteVersionResult{}, ErrVersionCurrentlyServed
		}
		return DeleteVersionResult{}, err
	}
	discardRelease(m.Blob, m.Logger, release)
	// No cache purge: the served bytes did not change, only an older
	// version's bytes that no URL surface exposed.
	if !release.Listed {
		return DeleteVersionResult{VerNum: verNum, FreedBytes: target.Size}, nil
	}
	return DeleteVersionResult{VerNum: verNum, FreedBytes: release.Freed}, nil
}

// Pin makes the public URL serve verNum and stick there across later updates.
func (m *Manage) Pin(slug domain.Slug, owner domain.Owner, verNum int) (domain.Version, error) {
	paste, err := m.requireOwner(slug, owner)
	if err != nil {
		return domain.Version{}, err
	}
	if verNum < 1 {
		return domain.Version{}, fmt.Errorf("%w; use `unpin` to clear", ErrVersionOutOfRange)
	}
	ver, err := m.Repo.GetVersion(slug, verNum)
	if err != nil {
		return domain.Version{}, ErrNotFound
	}
	if err := m.Repo.SetPinnedVersion(slug, paste.Generation, ver); err != nil {
		return domain.Version{}, err
	}
	return ver, nil
}

// Unpin clears a sticky pin, reverting the URL to "always serve the latest
// version".
func (m *Manage) Unpin(slug domain.Slug, owner domain.Owner) error {
	paste, err := m.requireOwner(slug, owner)
	if err != nil {
		return err
	}
	return m.Repo.Unpin(slug, paste.Generation)
}

// WhoamiInfo is the per-owner summary the `whoami` verb renders.
type WhoamiInfo struct {
	Owner      domain.Owner
	Active     int
	FirstSeen  time.Time
	UsedBytes  int         // compressed bytes summed across active non-deleted versions, plus RoomBytes
	RoomBytes  int         // bytes the owner's apps hold in rooms
	QuotaBytes int         // domain.UserQuotaBytes, surfaced so the SSH formatter need not import domain
	Session    SessionInfo // per-session keygate state; zero value if KeyGate isn't wired
}

// Whoami populates WhoamiInfo for an owner. An empty subnet,
// or a nil KeyGate, leaves the session fields zero.
func (m *Manage) Whoami(owner domain.Owner, subnet string) (WhoamiInfo, error) {
	sum, err := m.Repo.OwnerSummary(owner.String(), m.Now().UTC())
	if err != nil {
		return WhoamiInfo{}, err
	}
	info := WhoamiInfo{
		Owner:     owner,
		Active:    sum.Active,
		FirstSeen: sum.FirstSeen,
		// Paste + site bytes: the same combined total the quota check
		// enforces, so whoami never under-reports against the cap.
		UsedBytes:  int(sum.PasteBytes + sum.SiteBytes + sum.RoomBytes),
		RoomBytes:  int(sum.RoomBytes),
		QuotaBytes: domain.UserQuotaBytes,
	}
	if m.KeyGate != nil && subnet != "" {
		// Best-effort: a keygate error leaves the session fields zero rather
		// than failing whoami.
		if s, err := m.KeyGate.Inspect(owner, subnet); err == nil {
			info.Session = s
		}
	}
	return info, nil
}

// validName holds the spec's rule: 1-60 printable Unicode chars, which leaves
// out newlines and every other control character.
func validName(s string) bool {
	n := utf8.RuneCountInString(s)
	if n == 0 || n > 60 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
