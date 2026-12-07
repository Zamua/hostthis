// Package service orchestrates use cases. It depends on domain and
// on small interfaces it declares for the infrastructure it needs.
// The concrete adapters live in internal/storage and are wired in
// cmd/hostthisd.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/mime"
)

// PasteRepo is the persistence interface the upload service needs.
// internal/worker.PasteRepo satisfies it.
type PasteRepo interface {
	// Publish commits a new paste: quota checked, charge reserved and row
	// written in one step, answering the owner's charged total after it.
	// podLink is the owner's pod link id ("" for none) p's upload id was minted
	// for; when the owner's link is another, nothing is written and the error
	// is a *domain.PodMovedError naming it (docs/SPEC.md "Create: the
	// synchronous half").
	Publish(ctx context.Context, p domain.Paste, userCap int64, now time.Time, podLink string) (int64, error)
	Get(domain.Slug) (domain.Paste, error)
	// MarkReady / MarkFailed advance a still-PENDING paste only (MarkFailed
	// also releases its reservation), so a late finalizer cannot resurrect a
	// paste already failed; both no-op on a non-pending paste. MarkReady
	// reports a paste that is gone, absent or under another generation, as
	// domain.ErrNotFound; MarkFailed no-ops there. docs/SPEC.md "Paste
	// lifecycle status".
	MarkReady(domain.Paste) error
	MarkFailed(domain.Paste) error
}

// ErrSlugTaken is returned when the internal slug re-mint retry budget is
// exhausted.
var ErrSlugTaken = errors.New("service: slug taken (after retries)")

// Upload is the application service for new paste creation.
type Upload struct {
	Repo PasteRepo
	// Screen, when set, screens each upload before it is committed.
	Screen *ScreenGate
	// Blob is the byte plane; each upload writes under its own prefix.
	Blob BlobUnit
	Now  func() time.Time
	// Sniff is the domain.MIMESniffer port. Overridable so a test can drive a
	// branch without hunting for bytes that sniff a particular way.
	Sniff domain.MIMESniffer
	// StagingDir holds upload spill files; "" is the OS temp dir.
	StagingDir string
	// finalizeWG tracks this instance's in-flight background finalizers.
	finalizeWG sync.WaitGroup
	// Logger records background-finalize outcomes: the blob write runs after
	// Create returned the URL, so a failure there cannot reach the caller.
	// nil discards.
	Logger *slog.Logger
	// onFinalizeDone is called after each background finalize completes,
	// success or failure. Test seam for waiting on the async half; nil in
	// production.
	onFinalizeDone func()
	// markReadyWaits overrides the package's ready-flip retry pauses. Test
	// seam; nil in production.
	markReadyWaits []time.Duration
}

// NewUpload wires defaults.
func NewUpload(repo PasteRepo, blob BlobUnit) *Upload {
	return &Upload{Repo: repo, Blob: blob, Now: time.Now, Sniff: mime.Detect}
}

func (u *Upload) log(level slog.Level, msg string, args ...any) {
	if u.Logger != nil {
		u.Logger.Log(context.Background(), level, msg, args...)
	}
}

// Result is what Create produced, for the SSH and HTTP layers to format.
type Result struct {
	Paste domain.Paste
	// OwnerBytes is the owner's charged total after the create, as the quota
	// counts it; 0 when the create did not report one.
	OwnerBytes int64
}

// ErrOverQuota is returned when accepting the upload would push the identity's
// total active COMPRESSED bytes above UserQuotaBytes. The number is derived
// from the constant so the message cannot drift from the enforced limit.
var ErrOverQuota = fmt.Errorf("would exceed your %s quota; delete a paste to free space", domain.QuotaLabel())

// ErrRawTooLarge is returned when the raw input exceeded the fast-fail cap.
// The server stopped reading before any compression check could run.
var ErrRawTooLarge = errors.New("upload exceeds 100 MiB before compression")

// ErrCompressedTooLarge is returned when the input compressed under zstd to
// more than MaxPasteBytes.
var ErrCompressedTooLarge = errors.New("upload exceeds the 10 MiB cap after compression")

// ErrEmptyUpload is returned for a body with no bytes.
var ErrEmptyUpload = errors.New("empty upload")

// errStaging marks a failure to stage the body on local disk, before any
// write reaches storage.
var errStaging = errors.New("staging")

// Create persists a new paste owned by owner, the identity of the uploader's
// ssh public key. That identity gates quota: its active pastes plus this body
// cannot exceed UserQuotaBytes.
//
// body is consumed in a single streaming pass; type detection runs on the
// captured prefix so the source is never re-read. Unsupported types return
// domain.ErrUnsupportedKind for the caller to surface verbatim.
//
// ctx bounds only the synchronous work: the background write of a new paste
// outlives the request, so a client that leaves after its URL does not undo it.
func (u *Upload) Create(ctx context.Context, body io.Reader, owner domain.Owner, name string, typeHint string) (Result, error) {
	if name != "" && !validName(name) {
		return Result{}, ErrInvalidName
	}
	staged, err := streamUpload(body, u.StagingDir)
	// Freed here EXCEPT where ownership transfers to the finalize goroutine,
	// which discards it itself once the background write is done.
	transferred := false
	defer func() {
		if !transferred {
			staged.discard()
		}
	}()
	switch {
	case errors.Is(err, errRawCapExceeded):
		return Result{}, ErrRawTooLarge
	case errors.Is(err, errCompressedCapExceeded):
		return Result{}, ErrCompressedTooLarge
	case err != nil:
		return Result{}, fmt.Errorf("%w: %w", errStaging, err)
	}
	if staged.RawSize == 0 {
		return Result{}, ErrEmptyUpload
	}
	kind, err := domain.DetectKind(staged.Prefix, typeHint, u.Sniff)
	if err != nil {
		return Result{}, err
	}
	// Archives go to DeploySite, which the transport picks before calling
	// Create. Persisting a raw gzip as a single document would skip every
	// untar guard.
	if kind == domain.KindSite {
		return Result{}, &domain.UnsupportedError{Cause: "a .tar.gz site is uploaded without --type"}
	}
	if err := u.Screen.checkStaged(owner, staged, name); err != nil {
		return Result{}, err
	}
	// The store admits the write before the row is committed: once a URL is
	// handed out, the background write no longer waits behind other uploads,
	// and a store too busy to take it refuses the upload here instead.
	writeCtx, releaseWrite, err := u.Blob.AdmitWrite(context.Background(), staged.encodedSize())
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if !transferred {
			releaseWrite()
		}
	}()
	now := u.Now().UTC()
	// The upload id decides where the bytes are stored (docs/SPEC.md "Pod
	// storage"). It is minted for no pod link; the commit checks that against
	// the owner's link and names the right one when it differs.
	podLink := ""
	uploadID := domain.NewUploadIDForLink(podLink)
	p := domain.Paste{
		Identity:      owner.Identity(),
		Generation:    domain.NewPasteGeneration(),
		Status:        domain.PasteStatusPending,
		Kind:          kind,
		UploadID:      uploadID,
		Size:          staged.CompressedSize,
		Name:          name,
		PinnedVersion: 0, // unpinned by default - public URL follows the latest version
		CreatedAt:     now,
		UpdatedAt:     now,
		Manifest:      documentManifest(domain.UploadObjectKey(uploadID, 0), kind, staged),
	}
	// Retry on slug collision; SlugAlphabet's 32^8 slugs make a collision
	// inside 5 retries vanishingly unlikely. The quota check lives INSIDE
	// Publish so concurrent uploads cannot both pass and both insert, and it
	// runs before any URL is handed out (docs/SPEC.md "Create: the synchronous
	// half"). A moved pod link spends an attempt too, so a link that keeps
	// changing cannot loop.
	const maxRetries = 5
	for attempt := 1; attempt <= maxRetries; attempt++ {
		p.Slug = domain.NewRandomSlug()
		ownerBytes, err := u.Repo.Publish(context.Background(), p, int64(domain.UserQuotaBytes), now, podLink)
		if moved, ok := errors.AsType[*domain.PodMovedError](err); ok {
			podLink = moved.Link
			p.UploadID = domain.NewUploadIDForLink(podLink)
			p.Manifest = documentManifest(domain.UploadObjectKey(p.UploadID, 0), kind, staged)
			continue
		}
		switch class, terr := classifyCommitErr(err); class {
		case commitOK:
			// The bytes land after the row, so the caller gets its URL now and
			// the finalizer flips the status when they are durable. Ownership
			// of the spill file transfers to the goroutine.
			transferred = true
			u.startFinalize(writeCtx, releaseWrite, p, staged)
			return Result{Paste: p, OwnerBytes: ownerBytes}, nil
		case commitSlugTaken:
			u.log(slog.LevelInfo, "upload: slug taken, re-minting", "slug", p.Slug, "attempt", attempt, "max", maxRetries)
			continue
		default:
			// The translated refusal sentinel, or the raw error verbatim.
			return Result{}, terr
		}
	}
	return Result{}, ErrSlugTaken
}

// WaitFinalize blocks until every background finalize this Upload started has
// completed, so a graceful shutdown does not strand pending pastes for the
// reconciler to age out. Per-instance: a package-level WaitGroup would couple
// unrelated servers and parallel tests.
func (u *Upload) WaitFinalize() { u.finalizeWG.Wait() }

// startFinalize runs the background half of Create (write the blob, then flip
// the paste's status) so the SSH/HTTP caller never blocks on the blob write.
func (u *Upload) startFinalize(writeCtx context.Context, releaseWrite func(), paste domain.Paste, staged stagedUpload) {
	u.finalizeWG.Go(func() {
		// The goroutine owns the spill file and the store's admission of its
		// write: the request has already returned.
		defer staged.discard()
		defer releaseWrite()
		u.finalize(writeCtx, paste, staged)
		if u.onFinalizeDone != nil {
			u.onFinalizeDone()
		}
	})
}

// finalize writes the staged bytes and transitions the paste: ready on success,
// failed (reservation released) otherwise. The repo guards the transitions so a
// finalize racing the reconciler's age-out cannot resurrect a failed paste.
// Errors are logged, not returned: the caller already has its URL.
//
// Streams from the spill file: buffering would make resident memory scale with
// concurrent uploads times payload size (docs/SPEC.md "Writes are
// constant-memory").
func (u *Upload) finalize(writeCtx context.Context, paste domain.Paste, staged stagedUpload) {
	if err := u.Blob.StagePrecompressed(writeCtx, paste.RootEntry().Key, staged.File, staged.encodedSize()); err != nil {
		// Flip to failed and release the reservation so the paste stops
		// charging quota and a read serves the error page.
		u.log(slog.LevelWarn, "upload: finalize: blob write failed", "slug", paste.Slug, "err", err)
		if ferr := u.Repo.MarkFailed(paste); ferr != nil {
			u.log(slog.LevelWarn, "upload: finalize: mark failed", "slug", paste.Slug, "err", ferr)
		}
		// No read ever serves this prefix, including whatever the failed write
		// left in it.
		discardUpload(u.Blob, u.Logger, paste.UploadID)
		return
	}
	u.markReady(paste)
}

// markReadyWaits are the pauses before each retry of a failed ready flip.
var markReadyWaits = []time.Duration{time.Second, 4 * time.Second, 15 * time.Second}

// markReady flips a finalized paste to ready. The bytes are durable by now, and
// nothing ages a pending paste out, so a failed flip would leave it a loading
// page for good; it is retried a bounded number of times instead. A retry is
// safe: MarkReady no-ops on a paste that is no longer pending.
func (u *Upload) markReady(paste domain.Paste) {
	waits := markReadyWaits
	if u.markReadyWaits != nil {
		waits = u.markReadyWaits
	}
	for attempt := 0; ; attempt++ {
		err := u.Repo.MarkReady(paste)
		if err == nil {
			return
		}
		if errors.Is(err, domain.ErrNotFound) {
			// The paste is gone and nothing else names this upload, so the
			// object just written would leak.
			discardUpload(u.Blob, u.Logger, paste.UploadID)
			return
		}
		if attempt == len(waits) {
			u.log(slog.LevelWarn, "upload: finalize: mark ready: gave up", "slug", paste.Slug, "err", err, "attempts", attempt+1)
			return
		}
		u.log(slog.LevelWarn, "upload: finalize: mark ready: retrying", "slug", paste.Slug, "err", err)
		time.Sleep(waits[attempt])
	}
}
