package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
)

// discardUpload deletes an upload's objects. A failure is logged, not
// returned: the caller's outcome is already decided, and a leaked prefix costs
// space, never a read. An empty id is a version recorded without an upload id,
// which owns nothing to delete.
func discardUpload(blob BlobUnit, logger *slog.Logger, uploadID string) {
	if uploadID == "" {
		return
	}
	if err := blob.DeleteUpload(context.Background(), uploadID); err != nil && logger != nil {
		logger.Warn("upload: delete objects", "upload", uploadID, "err", err)
	}
}

// discardRelease deletes what a version delete freed. Failures are logged, as
// for discardUpload.
func discardRelease(blob BlobUnit, logger *slog.Logger, rel domain.VersionRelease) {
	if !rel.Listed {
		discardUpload(blob, logger, rel.Upload)
		return
	}
	for _, prefix := range rel.Prefixes {
		id, ok := domain.UploadIDOfPrefix(prefix)
		if !ok {
			if logger != nil {
				logger.Warn("release: skip malformed prefix", "prefix", prefix)
			}
			continue
		}
		discardUpload(blob, logger, id)
	}
	for _, key := range rel.Keys {
		if err := blob.DeleteObject(context.Background(), key); err != nil && logger != nil {
			logger.Warn("object: delete", "key", key, "err", err)
		}
	}
}

// ErrBlobWrite marks a document whose bytes could not be stored: nothing was
// saved.
var ErrBlobWrite = errors.New("blob write")

// overQuota reports that size more bytes cannot fit the owner's quota, so a
// write bound to be refused is not made. The commit stays the authority: a
// total that cannot be read refuses nothing.
func overQuota(repo interface {
	SumActiveBytesByOwner(string, time.Time) (int, error)
}, logger *slog.Logger, owner domain.Owner, size int, now time.Time) bool {
	used, err := repo.SumActiveBytesByOwner(owner.String(), now)
	if err != nil {
		if logger != nil {
			logger.Warn("upload: quota pre-check unreadable", "err", err)
		}
		return false
	}
	return int64(size) > domain.Allowance{Cap: int64(domain.UserQuotaBytes), Used: int64(used)}.Remaining()
}

// writeUpload stores a staged document as the one object of uploadID. A failed
// put can still leave a partial object that no metadata names, so it is
// deleted.
func writeUpload(ctx context.Context, blob BlobUnit, logger *slog.Logger, uploadID string, staged stagedUpload) error {
	// Rewound for a second write of the same body, under another upload id.
	_, err := staged.File.Seek(0, io.SeekStart)
	if err == nil {
		err = blob.StagePrecompressed(ctx, domain.UploadObjectKey(uploadID, 0), staged.File, staged.encodedSize())
	}
	if err == nil {
		return nil
	}
	discardUpload(blob, logger, uploadID)
	if class, terr := classifyCommitErr(err); class != commitOther {
		return terr
	}
	return fmt.Errorf("%w: %w", ErrBlobWrite, err)
}

// abandonUpload discards the objects staged for a metadata write that failed,
// but only when the failure proves the write never lands. A lost response can
// still publish later through the backend's recovery, and deleting its bytes
// would break the version it publishes, so those objects are kept.
func abandonUpload(blob BlobUnit, logger *slog.Logger, uploadID string, commitErr error) {
	if refusedCommit(commitErr) {
		discardUpload(blob, logger, uploadID)
		return
	}
	if logger != nil {
		logger.Warn("upload: metadata outcome unknown, objects kept", "upload", uploadID, "err", commitErr)
	}
}

// refusedCommit reports whether a metadata write was definitively refused.
func refusedCommit(err error) bool {
	for _, refusal := range []error{
		domain.ErrOverUserQuota, domain.ErrSlugTaken,
		domain.ErrNotFound, domain.ErrTooManyFiles, domain.ErrBusy,
		domain.ErrBaseMoved, domain.ErrBadReuse,
	} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}
