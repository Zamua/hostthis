package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/Zamua/hostthis/internal/archive"
	"github.com/Zamua/hostthis/internal/domain"
)

// DirectoryRepo is what a directory deploy needs of the paste store: a site or
// knowledge base is a paste whose version holds N manifest entries.
type DirectoryRepo interface {
	Get(domain.Slug) (domain.Paste, error)
	InsertWithQuotaCheck(ctx context.Context, p domain.Paste, userCap int64, now time.Time) error
	AppendManifestVersion(ctx context.Context, slug domain.Slug, generation string, kind domain.ContentKind,
		uploadID string, m domain.Manifest, size int, userCap int64, now time.Time, base int) (domain.AppendResult, error)
	HeadManifest(domain.Slug) (int, domain.Manifest, error)
	// Delete re-checks wantIdentity + wantCreatedAt inside its {slug}
	// transaction, so a delete+re-mint of the slug by another identity in the
	// window cannot destroy the new owner's paste. It answers with the upload id
	// of every version it removed.
	Delete(slug domain.Slug, wantIdentity domain.Identity, wantCreatedAt time.Time) (uploadIDs []string, err error)
	SumActiveBytesByOwner(owner string, now time.Time) (int, error)
}

// DeploySite is the application service for a static-site upload: safe-untar,
// one object per file under the deploy's own upload prefix, manifest,
// persisted paste. The per-identity quota is enforced BOTH mid-untar (the
// decompression-bomb guard) AND at persistence time (InsertWithQuotaCheck).
type DeploySite struct {
	Pastes DirectoryRepo
	Blob   BlobUnit
	Now    func() time.Time
	// Logger records object deletions that fail after the outcome is decided.
	// nil discards.
	Logger *slog.Logger
	// Screen, when set, screens each deploy before it is committed.
	Screen *ScreenGate
	// MaxArchiveBytes caps the compressed archive read; 0 means
	// domain.MaxSiteArchiveBytes.
	MaxArchiveBytes int64
	// UploadIDs mints each upload's id, which decides where its bytes are
	// stored (docs/spec/blobs.md "Pod storage"). nil stores them in the bucket.
	UploadIDs UploadIDSource
	// StagingDir holds file spill files; "" is the OS temp dir.
	StagingDir string
}

// ErrSiteArchiveTooLarge is returned when the compressed archive itself
// exceeded the site archive cap, whatever it would have expanded to.
var ErrSiteArchiveTooLarge = fmt.Errorf("site archive exceeds the %d MiB cap", domain.MaxSiteArchiveBytes>>20)

// SiteDeployer is the site surface the SSH layer consumes, an interface so
// cache invalidation can be a decorator the composition root layers on.
type SiteDeployer interface {
	Deploy(ctx context.Context, body io.Reader, owner domain.Owner) (SiteResult, error)
	DeployToSlug(ctx context.Context, slug domain.Slug, body io.Reader, owner domain.Owner) (SiteResult, error)
	Delete(slug domain.Slug, owner domain.Owner) error
	Have(slug domain.Slug, owner domain.Owner) (Held, error)
}

// Held is a site head as a keep list: its version and each file's digest,
// for the files a keep list can name.
type Held struct {
	Base  int
	Files []HeldFile
}

// HeldFile is one keepable file of a site head.
type HeldFile struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

// Have reads an owned site's head as a keep list (docs/spec/blobs.md "Redeploy
// reuse"), sorted by path. A foreign or non-site slug is ErrNotFound.
func (d *DeploySite) Have(slug domain.Slug, owner domain.Owner) (Held, error) {
	_, ver, man, err := d.head(slug, owner)
	if err != nil {
		return Held{}, err
	}
	held := Held{Base: ver, Files: []HeldFile{}}
	for _, p := range slices.Sorted(maps.Keys(man.Files)) {
		if e := man.Files[p]; e.Digest != "" && domain.KeepablePath(p) {
			held.Files = append(held.Files, HeldFile{Path: p, Digest: e.Digest})
		}
	}
	return held, nil
}

var _ SiteDeployer = (*DeploySite)(nil)

// NewDeploySite wires defaults.
func NewDeploySite(pastes DirectoryRepo, blob BlobUnit) *DeploySite {
	return &DeploySite{Pastes: pastes, Blob: blob, Now: time.Now}
}

// SiteResult is what Deploy produced for the SSH layer to format.
type SiteResult struct {
	Paste domain.Paste
	// Version is the version this deploy created: 1 for a new site.
	Version int
	// WasPinned reports a redeploy of a site pinned to an older version, which
	// therefore still serves that one.
	WasPinned bool
}

// ErrEmptySite is returned when an archive safe-untars to zero files.
var ErrEmptySite = errors.New("archive contains no files")

// maxDeployRetries bounds the slug reservation retry budget.
const maxDeployRetries = 5

// Deploy reads a gzip-tar archive from body, untars it safely, stores the
// files, and persists a new paste owned by owner. body is consumed once,
// mid-untar, so peak memory is one file at a time, never the inflated archive.
//
// Returns:
//   - domain.ErrUnsupportedKind: not a valid gzip-tar
//   - ErrOverQuota: the archive expands past the owner's remaining quota,
//     caught mid-untar by the decompression-bomb guard or at persistence time
//     by the atomic check
//   - ErrTooManyFiles-family errors surfaced verbatim via domain
func (d *DeploySite) Deploy(ctx context.Context, body io.Reader, owner domain.Owner) (SiteResult, error) {
	now := d.Now().UTC()
	man, uploadID, err := d.extract(ctx, body, owner, now, nil)
	if err != nil {
		return SiteResult{}, err
	}

	p := domain.Paste{
		Generation: domain.NewPasteGeneration(),
		Identity:   owner.Identity(),
		Status:     domain.PasteStatusReady,
		// The shape is decided here, from THIS deploy's manifest, and stored on
		// the row; serving never re-derives it.
		Kind:     man.ArchiveKind(),
		UploadID: uploadID,
		Manifest: man,
		// The quota counts every manifest path's compressed size.
		Size:      man.CompressedSize(),
		CreatedAt: now,
		UpdatedAt: now,
	}

	// Objects are keyed by upload, not slug, so a collision retries only the
	// metadata insert. The one-shot archive never needs to be read again.
	for range maxDeployRetries {
		p.Slug = domain.NewRandomSlug()
		err := d.Pastes.InsertWithQuotaCheck(context.Background(), p, int64(domain.UserQuotaBytes), now)
		if errors.Is(err, domain.ErrSlugTaken) {
			continue
		}
		if err != nil {
			abandonUpload(d.Blob, d.Logger, uploadID, err)
			_, terr := classifyCommitErr(err)
			return SiteResult{}, terr
		}
		return SiteResult{Paste: p, Version: 1}, nil
	}
	discardUpload(d.Blob, d.Logger, uploadID)
	return SiteResult{}, ErrSlugTaken
}

// extract safe-untars body into a fresh upload under the owner's remaining
// budget and returns the manifest and that upload's id. The decompression-bomb
// guard aborts the instant the running total would cross that budget, so a
// site can never be extracted over-quota. Other sink errors pass through the
// classifier; ErrUnsafeArchive / ErrTooManyFiles surface verbatim so the
// SSH layer can message them precisely. A failed extract deletes whatever it
// staged.
func (d *DeploySite) extract(ctx context.Context, body io.Reader, owner domain.Owner, now time.Time, base *siteBase) (domain.Manifest, string, error) {
	used, err := d.Pastes.SumActiveBytesByOwner(owner.String(), now)
	if err != nil {
		return domain.Manifest{}, "", fmt.Errorf("sum paste bytes: %w", err)
	}
	// Every retained version stays charged, so a redeploy gets no credit.
	budget := domain.Allowance{Cap: int64(domain.UserQuotaBytes), Used: int64(used)}.Remaining()

	uploadID, err := d.UploadIDs.next(owner)
	if err != nil {
		return domain.Manifest{}, "", fmt.Errorf("upload id: %w", err)
	}
	sink := &blobSink{ctx: ctx, blob: d.Blob, uploadID: uploadID, base: base.standalone(), stagingDir: d.StagingDir}
	defer sink.Close()
	if d.Screen.applies(owner) {
		bundle, err := newScreenBundle(d.StagingDir)
		if err != nil {
			discardUpload(d.Blob, d.Logger, uploadID)
			return domain.Manifest{}, "", err
		}
		defer bundle.discard()
		sink.bundle = bundle
	}
	limit := d.MaxArchiveBytes
	if limit <= 0 {
		limit = domain.MaxSiteArchiveBytes
	}
	capped := &archiveCapReader{r: body, left: limit}
	man, keep, err := archive.Untar(capped, sink, budget)
	if err == nil && keep != nil {
		err = d.applyKeepList(man, *keep, base, sink)
	}
	if err == nil {
		// After the keep list, so carried files are marked by this deploy.
		man.ApplyImmutable()
		err = sink.Flush()
	}
	switch {
	// First: the codec reports a cut-off stream as whatever it was decoding.
	case err != nil && capped.hit:
		err = ErrSiteArchiveTooLarge
	case errors.Is(err, domain.ErrArchiveTooLarge):
		err = ErrOverQuota
	case errors.Is(err, domain.ErrUnsupportedKind):
		// The untar's own detail stays out of the user's terminal.
		err = &domain.UnsupportedError{Cause: "not a valid .tar.gz archive"}
	case errors.Is(err, domain.ErrBadKeepList), errors.Is(err, domain.ErrBadImmutableList),
		errors.Is(err, domain.ErrBaseMoved):
	case err != nil:
		_, err = classifyCommitErr(err)
	case len(man.Files) == 0:
		err = ErrEmptySite
	case sink.bundle != nil:
		// Last: nothing is committed, so a refusal leaves only these bytes.
		err = d.Screen.checkBundle(owner, sink.bundle)
	}
	if err != nil {
		discardUpload(d.Blob, d.Logger, uploadID)
		return domain.Manifest{}, "", err
	}
	return man, uploadID, nil
}

// archiveCapReader passes at most left bytes and fails, rather than ending the
// stream, once r has more.
type archiveCapReader struct {
	r    io.Reader
	left int64
	hit  bool
}

var errArchiveCap = errors.New("site archive cap exceeded")

func (c *archiveCapReader) Read(p []byte) (int, error) {
	if c.hit {
		return 0, errArchiveCap
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	if int64(n) > c.left {
		c.hit = true
		return int(c.left), errArchiveCap
	}
	c.left -= int64(n)
	return n, err
}

// ownedDirectory reads a directory owner holds. A document's slug and another
// identity's both answer ErrNotFound, so existence and ownership never leak.
func (d *DeploySite) ownedDirectory(slug domain.Slug, owner domain.Owner) (domain.Paste, error) {
	p, err := d.Pastes.Get(slug)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return domain.Paste{}, ErrNotFound
	case err != nil:
		return domain.Paste{}, fmt.Errorf("get site: %w", err)
	case !p.Kind.IsDirectory() || p.Identity != owner.Identity():
		return domain.Paste{}, ErrNotFound
	}
	return p, nil
}

// head is ownedDirectory with the latest live version and its manifest, the
// base a redeploy reuses from.
func (d *DeploySite) head(slug domain.Slug, owner domain.Owner) (domain.Paste, int, domain.Manifest, error) {
	p, err := d.ownedDirectory(slug, owner)
	if err != nil {
		return domain.Paste{}, 0, domain.Manifest{}, err
	}
	ver, man, err := d.Pastes.HeadManifest(slug)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return domain.Paste{}, 0, domain.Manifest{}, ErrNotFound
	case err != nil:
		return domain.Paste{}, 0, domain.Manifest{}, fmt.Errorf("read site head: %w", err)
	}
	return p, ver, man, nil
}

// Delete removes an owned static site by slug, then deletes every removed
// version's bytes. A non-site slug and a foreign-owned site both collapse to
// ErrNotFound, the same sentinel the paste-delete path returns, so existence
// and ownership never leak.
func (d *DeploySite) Delete(slug domain.Slug, owner domain.Owner) error {
	existing, err := d.ownedDirectory(slug, owner)
	if err != nil {
		return err
	}
	uploads, err := d.Pastes.Delete(slug, existing.Identity, existing.CreatedAt)
	if err != nil {
		return err
	}
	for _, id := range uploads {
		discardUpload(d.Blob, d.Logger, id)
	}
	return nil
}

// DeployToSlug appends a SITE version at an existing owned slug. Same pipeline
// as Deploy, but it targets slug instead of minting one and charges the complete
// retained version.
//
// The untar budget is the owner's remaining allowance. Prior versions remain
// retained and charged, so a targeted redeploy receives no replacement credit.
// Returns:
//   - ErrNotFound: slug is not a site owned by owner
//   - domain.ErrUnsupportedKind: not a valid gzip-tar
//   - ErrOverQuota: over the per-identity cap
//   - ErrEmptySite: the archive safe-untars to zero files
func (d *DeploySite) DeployToSlug(ctx context.Context, slug domain.Slug, body io.Reader, owner domain.Owner) (SiteResult, error) {
	now := d.Now().UTC()

	// Verify ownership BEFORE reading the body.
	existing, baseVer, baseMan, err := d.head(slug, owner)
	if err != nil {
		return SiteResult{}, err
	}
	base := &siteBase{ver: baseVer, man: baseMan}

	man, uploadID, err := d.extract(ctx, body, owner, now, base)
	if err != nil {
		return SiteResult{}, err
	}

	// A redeploy re-decides the shape from its own manifest, so adding a root
	// index.html turns a knowledge base into a site at the same slug.
	kind := man.ArchiveKind()
	// The generation read above fences a delete and re-mint of the slug while
	// the archive streamed.
	appended, err := d.Pastes.AppendManifestVersion(context.Background(), slug, existing.Generation, kind,
		uploadID, man, man.CompressedSize(), int64(domain.UserQuotaBytes), now, baseVer)
	if err != nil {
		abandonUpload(d.Blob, d.Logger, uploadID, err)
	}
	switch class, terr := classifyCommitErr(err); {
	case class == commitOK:
		p := existing
		p.Kind, p.UploadID, p.Manifest, p.Size, p.UpdatedAt = kind, uploadID, man, man.CompressedSize(), now
		return SiteResult{Paste: p, Version: appended.NewVer, WasPinned: appended.WasPinned}, nil
	case errors.Is(err, domain.ErrNotFound):
		// Deleted between the ownership check and the swap.
		// Same shape the up-front check would have yielded.
		return SiteResult{}, ErrNotFound
	default:
		return SiteResult{}, terr
	}
}

// blobSink stores an archive's files as objects of one upload: small files
// into packs, others alone. A path the archive repeats leaves its earlier
// bytes unreferenced in that same prefix, which the upload's delete still
// covers.
type blobSink struct {
	// ctx ends the sink's blob writes early.
	ctx      context.Context
	blob     BlobUnit
	uploadID string
	// base maps the digest of each standalone file of the version this deploy
	// is computed against to its entry; a file matching one is not stored.
	base       map[string]domain.ManifestEntry
	stagingDir string
	next       int
	pack       domain.BlobPack
	packKey    string
	// bundle, when set, keeps what screening needs of each stored file.
	bundle *screenBundle
}

func (s *blobSink) nextKey() string {
	key := domain.UploadObjectKey(s.uploadID, s.next)
	s.next++
	return key
}

func (s *blobSink) Store(p string, r io.Reader, size int64) (domain.BlobRef, int, error) {
	if s.bundle == nil {
		return s.store(p, r, r, size)
	}
	read, record := s.bundle.capture(p, r)
	ref, n, err := s.store(p, r, read, size)
	if err == nil {
		record()
	}
	return ref, n, err
}

// store reads the file from read; r is the reader untar handed over, which
// says whether it carries a digest.
func (s *blobSink) store(p string, r, read io.Reader, size int64) (domain.BlobRef, int, error) {
	if domain.Packable(size) {
		return s.storePacked(p, read)
	}
	if d, ok := r.(*domain.DigestReader); ok && len(s.base) > 0 {
		return s.storeUnlessHeld(p, read, d)
	}
	key := s.nextKey()
	// No buffer: the body streams through the compressor into the object store,
	// so an in-flight file costs the compressor window and a copy buffer rather
	// than its own size. The untar guard admits a single file up to the owner's
	// whole remaining allowance, so buffering would size peak memory to the
	// QUOTA.
	compressedSize, err := s.blob.StageEncoding(s.ctx, key, read)
	if err != nil {
		return domain.BlobRef{}, 0, storeErr(p, err)
	}
	return domain.BlobRef{Key: key}, compressedSize, nil
}

// storeUnlessHeld spills the file to disk while hashing it, then points at the
// base's object when that holds the same bytes, and stores the spill
// otherwise. Disk, not memory, is the buffer.
// read yields the file through d, so d's digest covers every byte read.
func (s *blobSink) storeUnlessHeld(p string, read io.Reader, d *domain.DigestReader) (domain.BlobRef, int, error) {
	spill, err := os.CreateTemp(s.stagingDir, "hostthis-file-*")
	if err != nil {
		return domain.BlobRef{}, 0, fmt.Errorf("create file spill: %w", err)
	}
	defer os.Remove(spill.Name()) //nolint:errcheck
	defer spill.Close()           //nolint:errcheck
	if _, err := io.Copy(spill, read); err != nil {
		return domain.BlobRef{}, 0, storeErr(p, err)
	}
	if held, ok := s.base[d.Digest()]; ok {
		return held.Ref(), held.CompressedSize, nil
	}
	if _, err := spill.Seek(0, io.SeekStart); err != nil {
		return domain.BlobRef{}, 0, fmt.Errorf("rewind file spill: %w", err)
	}
	key := s.nextKey()
	compressedSize, err := s.blob.StageEncoding(s.ctx, key, spill)
	if err != nil {
		return domain.BlobRef{}, 0, storeErr(p, err)
	}
	return domain.BlobRef{Key: key}, compressedSize, nil
}

func (s *blobSink) storePacked(p string, r io.Reader) (domain.BlobRef, int, error) {
	return s.intoPack(p, func(pack domain.BlobPack) (int64, int64, error) { return pack.Append(r) })
}

// appendStored adds an already-encoded member to the open pack.
func (s *blobSink) appendStored(p string, r io.Reader) (domain.BlobRef, int, error) {
	return s.intoPack(p, func(pack domain.BlobPack) (int64, int64, error) { return pack.AppendStored(r) })
}

func (s *blobSink) intoPack(p string, add func(domain.BlobPack) (int64, int64, error)) (domain.BlobRef, int, error) {
	if s.pack == nil {
		key := s.nextKey()
		pack, err := s.blob.OpenPack(key)
		if err != nil {
			return domain.BlobRef{}, 0, fmt.Errorf("open pack: %w", err)
		}
		s.pack, s.packKey = pack, key
	}
	off, n, err := add(s.pack)
	if err != nil {
		return domain.BlobRef{}, 0, storeErr(p, err)
	}
	ref := domain.BlobRef{Key: s.packKey, Offset: off, Length: n}
	if domain.PackFull(s.pack.Len()) {
		if err := s.Flush(); err != nil {
			return domain.BlobRef{}, 0, err
		}
	}
	return ref, int(n), nil
}

// Flush writes the open pack, if any. Every reference a manifest holds is
// durable once the last Flush returns.
func (s *blobSink) Flush() error {
	if s.pack == nil {
		return nil
	}
	err := s.pack.Commit(s.ctx)
	_ = s.pack.Close()
	s.pack = nil
	if err != nil {
		return fmt.Errorf("blob put pack: %w", err)
	}
	return nil
}

// Close drops an unwritten pack's local state.
func (s *blobSink) Close() {
	if s.pack != nil {
		_ = s.pack.Close()
		s.pack = nil
	}
}

// siteBase is the version a redeploy is computed against.
type siteBase struct {
	ver int
	man domain.Manifest
}

// standalone indexes the base's unpacked files by digest. Packs are never
// shared, so a packed file is not offered.
func (b *siteBase) standalone() map[string]domain.ManifestEntry {
	if b == nil {
		return nil
	}
	out := map[string]domain.ManifestEntry{}
	for _, e := range b.man.Files {
		if e.Digest != "" && e.Key != "" && e.Length == 0 {
			out[e.Digest] = e
		}
	}
	return out
}

// applyKeepList carries each listed base file into man: a standalone file by
// reference, a packed one copied into this deploy's pack. Any mismatch
// refuses the whole deploy (docs/spec/blobs.md "Redeploy reuse").
func (d *DeploySite) applyKeepList(man domain.Manifest, keep domain.KeepList, base *siteBase, sink *blobSink) error {
	if base == nil {
		return fmt.Errorf("%w: a new site has no base to keep from", domain.ErrBadKeepList)
	}
	if keep.Base != base.ver {
		return fmt.Errorf("%w: it was made for version %d, the latest is %d; run have again",
			domain.ErrBadKeepList, keep.Base, base.ver)
	}
	packed := map[string][]keptMember{}
	for _, p := range slices.Sorted(maps.Keys(keep.Paths)) {
		if _, sent := man.Files[p]; sent {
			return fmt.Errorf("%w: %s is both listed and sent", domain.ErrBadKeepList, p)
		}
		held, ok := base.man.Files[p]
		if !ok || held.Digest == "" || held.Digest != keep.Paths[p] {
			return fmt.Errorf("%w: %s does not match version %d", domain.ErrBadKeepList, p, base.ver)
		}
		if held.Length == 0 {
			man.Add(p, held)
			continue
		}
		packed[held.Key] = append(packed[held.Key], keptMember{path: p, entry: held})
	}
	for _, key := range slices.Sorted(maps.Keys(packed)) {
		if err := d.copyMembers(key, packed[key], man, sink); err != nil {
			return err
		}
	}
	return nil
}

type keptMember struct {
	path  string
	entry domain.ManifestEntry
}

// copyMembers reads one base pack once, in offset order, and moves each kept
// member's stored bytes into this deploy's pack unchanged.
func (d *DeploySite) copyMembers(key string, members []keptMember, man domain.Manifest, sink *blobSink) error {
	slices.SortFunc(members, func(a, b keptMember) int { return cmp.Compare(a.entry.Offset, b.entry.Offset) })
	rc, err := d.Blob.ReadStored(context.Background(), key)
	if err != nil {
		return fmt.Errorf("read kept pack %q: %w", key, err)
	}
	defer rc.Close() //nolint:errcheck
	var pos int64
	for _, m := range members {
		if _, err := io.CopyN(io.Discard, rc, m.entry.Offset-pos); err != nil {
			return fmt.Errorf("read kept pack %q: %w", key, err)
		}
		ref, n, err := sink.appendStored(m.path, io.LimitReader(rc, m.entry.Length))
		if err != nil {
			return err
		}
		if n != int(m.entry.Length) {
			return fmt.Errorf("read kept pack %q: member at %d is short", key, m.entry.Offset)
		}
		pos = m.entry.Offset + m.entry.Length
		e := m.entry
		e.Key, e.Offset, e.Length, e.CompressedSize = ref.Key, ref.Offset, ref.Length, n
		man.Add(m.path, e)
	}
	return nil
}

// storeErr keeps the untar's cap sentinel intact, so SafeUntar can tell a
// too-large archive from a real I/O failure.
func storeErr(p string, err error) error {
	if errors.Is(err, domain.ErrArchiveTooLarge) {
		return domain.ErrArchiveTooLarge
	}
	return fmt.Errorf("blob put %q: %w", p, err)
}
