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
	// is a *domain.PodMovedError naming it (docs/SPEC.md "Create").
	Publish(ctx context.Context, p domain.Paste, userCap int64, now time.Time, podLink string) (int64, error)
	Get(domain.Slug) (domain.Paste, error)
	// SumActiveBytesByOwner is the owner's charged total, as Publish checks it.
	SumActiveBytesByOwner(owner string, now time.Time) (int, error)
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
	// Logger records the cleanup of an upload that did not publish; nil
	// discards.
	Logger *slog.Logger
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
// The bytes are written before the row, so a paste exists only with its bytes
// (docs/SPEC.md "Create"). ctx ends the write early (a client that left); the
// metadata commit runs to its end regardless, so its outcome is never left
// unknown.
func (u *Upload) Create(ctx context.Context, body io.Reader, owner domain.Owner, name string, typeHint string) (Result, error) {
	if name != "" && !validName(name) {
		return Result{}, ErrInvalidName
	}
	staged, err := streamUpload(body, u.StagingDir)
	defer staged.discard()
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
	now := u.Now().UTC()
	if overQuota(u.Repo, u.Logger, owner, staged.CompressedSize, now) {
		return Result{}, ErrOverQuota
	}
	// The upload id decides where the bytes are stored (docs/SPEC.md "Pod
	// storage"). It is minted for no pod link; the commit checks that against
	// the owner's link and names the right one when it differs.
	podLink := ""
	uploadID := domain.NewUploadIDForLink(podLink)
	p := domain.Paste{
		Identity:      owner.Identity(),
		Generation:    domain.NewPasteGeneration(),
		Status:        domain.PasteStatusReady,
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
	// Publish so concurrent uploads cannot both pass and both insert. A moved
	// pod link spends an attempt too, so a link that keeps changing cannot
	// loop.
	const maxRetries = 5
	written := "" // the upload id whose object is in the store
	for attempt := 1; attempt <= maxRetries; attempt++ {
		if written != p.UploadID {
			if err := writeUpload(ctx, u.Blob, u.Logger, p.UploadID, staged); err != nil {
				return Result{}, err
			}
			written = p.UploadID
		}
		p.Slug = domain.NewRandomSlug()
		ownerBytes, err := u.Repo.Publish(context.Background(), p, int64(domain.UserQuotaBytes), now, podLink)
		if moved, ok := errors.AsType[*domain.PodMovedError](err); ok {
			discardUpload(u.Blob, u.Logger, p.UploadID)
			podLink = moved.Link
			p.UploadID = domain.NewUploadIDForLink(podLink)
			p.Manifest = documentManifest(domain.UploadObjectKey(p.UploadID, 0), kind, staged)
			continue
		}
		switch class, terr := classifyCommitErr(err); class {
		case commitOK:
			return Result{Paste: p, OwnerBytes: ownerBytes}, nil
		case commitSlugTaken:
			u.log(slog.LevelInfo, "upload: slug taken, re-minting", "slug", p.Slug, "attempt", attempt, "max", maxRetries)
			continue
		default:
			abandonUpload(u.Blob, u.Logger, p.UploadID, err)
			// The translated refusal sentinel, or the raw error verbatim.
			return Result{}, terr
		}
	}
	if written == p.UploadID {
		discardUpload(u.Blob, u.Logger, p.UploadID)
	}
	return Result{}, ErrSlugTaken
}
