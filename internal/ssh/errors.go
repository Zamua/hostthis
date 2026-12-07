package ssh

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	gossh "github.com/charmbracelet/ssh"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

func requireSlug(argv []string) (domain.Slug, error) {
	if len(argv) < 1 {
		return "", errors.New("missing slug")
	}
	return domain.ParseSlug(argv[0])
}

// emitUsageErr reports a bad-argument or parser failure on stderr and exits
// ExitUsage, the same code the dispatcher uses for a malformed command.
func emitUsageErr(sess gossh.Session, err error) {
	_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: %v\n", err)
	_ = sess.Exit(ExitUsage)
}

func (s *Server) emitServiceErr(sess gossh.Session, err error) {
	switch {
	case errors.Is(err, service.ErrNotFound):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: not found")
	case errors.Is(err, service.ErrContentRefused):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+err.Error())
	case errors.Is(err, service.ErrScreenUnavailable):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: content screening is unavailable; try again in a few minutes")
	case errors.Is(err, service.ErrQuarantined):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: this paste is quarantined by the operator")
	case errors.Is(err, service.ErrInvalidName):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: name must be 1–60 printable chars, no newlines")
	case errors.Is(err, domain.ErrUnsupportedKind):
		msg := domain.ErrUnsupportedKind
		if cause, ok := errors.AsType[*domain.UnsupportedError](err); ok {
			msg = cause
		}
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+msg.Error())
	case errors.Is(err, domain.ErrUnsafeArchive):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrUnsafeArchive.Error())
	case errors.Is(err, domain.ErrTooManyFiles):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrTooManyFiles.Error())
	case errors.Is(err, domain.ErrBaseMoved):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrBaseMoved.Error())
	case errors.Is(err, domain.ErrBusy):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: another change to this paste is still settling; retry shortly")
	case errors.Is(err, domain.ErrStoreBusy):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: busy storing other uploads; try again in a minute")
	case errors.Is(err, domain.ErrPodsUnavailable):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrPodsUnavailable.Error())
	case errors.As(err, new(*domain.PodRefusedError)):
		var refused *domain.PodRefusedError
		errors.As(err, &refused)
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+refused.Error())
	case errors.As(err, new(*SlowUploadError)):
		var slow *SlowUploadError
		errors.As(err, &slow)
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+slow.Error())
	case errors.Is(err, service.ErrBlobWrite):
		ref := errorRef()
		s.Logger.Error("ssh: upload not stored", "ref", ref, "err", err)
		_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: could not store your upload, nothing was saved (ref %s); try again shortly\n", ref)
	case isUserError(err):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+err.Error())
	default:
		// An internal failure's text can name internal endpoints, so it goes to
		// the log under a short reference the user can quote instead.
		ref := errorRef()
		s.Logger.Error("ssh: internal error", "ref", ref, "err", err)
		_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: internal error (ref %s); try again shortly\n", ref)
	}
	_ = sess.Exit(exitForServiceErr(err))
}

// userErrors are the service and domain errors whose text is written for the
// person at the terminal. Any error outside them is internal.
var userErrors = []error{
	service.ErrSlugTaken, service.ErrOverQuota, service.ErrRawTooLarge,
	service.ErrCompressedTooLarge, service.ErrEmptyUpload, service.ErrEmptySite,
	service.ErrSiteArchiveTooLarge, service.ErrSybilRateLimit,
	service.ErrVersionAlreadyDeleted, service.ErrVersionCurrentlyServed,
	service.ErrVersionOutOfRange,
	domain.ErrSlugTaken, domain.ErrOverUserQuota, domain.ErrRoomDataFull,
	domain.ErrAppRoomsFull, domain.ErrVersionCurrentlyServed, domain.ErrArchiveTooLarge,
	domain.ErrTooManyNewKeys, domain.ErrSlugEmpty, domain.ErrSlugWrongLength,
	domain.ErrSlugBadAlphabet, domain.ErrRoomIDEmpty, domain.ErrRoomIDMalformed,
	domain.ErrRoomKeyEmpty, domain.ErrRoomKeyTooLong, domain.ErrRoomKeyNotUTF8,
	domain.ErrRoomKeyReserved, domain.ErrRoomValueNotText, domain.ErrRoomRemovalIncomplete,
	domain.ErrPushInvalid, domain.ErrPushFull, domain.ErrPushRateLimited,
	domain.ErrBadKeepList, domain.ErrBadImmutableList, domain.ErrNoOwner,
}

func isUserError(err error) bool {
	for _, u := range userErrors {
		if errors.Is(err, u) {
			return true
		}
	}
	return errors.As(err, new(*service.RefusedError)) ||
		errors.As(err, new(*domain.PodMovedError)) ||
		errors.As(err, new(*roomsUsageError)) ||
		errors.As(err, new(*OwnerUploadsError)) ||
		errors.As(err, new(*NetworkUploadsError))
}

// errorRef is a short random tag tying a user's generic error line to the
// logged detail.
func errorRef() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// exitForServiceErr maps a service-layer error to its exit code. There is no
// not-owner code: every owner-gated path in service.Manage collapses not-owner
// to ErrNotFound so existence cannot leak across identities, so a
// foreign-identity verb attempt and a missing slug both exit ExitNotFound.
func exitForServiceErr(err error) int {
	if errors.Is(err, service.ErrNotFound) || errors.Is(err, service.ErrQuarantined) {
		return ExitNotFound
	}
	if errors.Is(err, service.ErrContentRefused) {
		return ExitRefused
	}
	if errors.As(err, new(*OwnerUploadsError)) {
		return ExitKeyBusy
	}
	if errors.As(err, new(*NetworkUploadsError)) {
		return ExitNetworkBusy
	}
	return ExitErr
}
