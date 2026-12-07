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
	line := userLine(err)
	switch {
	case line == "" && errors.Is(err, service.ErrBlobWrite):
		ref := errorRef()
		s.Logger.Error("ssh: upload not stored", "ref", ref, "err", err)
		line = fmt.Sprintf("could not store your upload, nothing was saved (ref %s); try again shortly", ref)
	case line == "":
		// An internal failure's text can name internal endpoints, so it goes to
		// the log under a short reference the user can quote instead.
		ref := errorRef()
		s.Logger.Error("ssh: internal error", "ref", ref, "err", err)
		line = fmt.Sprintf("internal error (ref %s); try again shortly", ref)
	}
	_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+line)
	_ = sess.Exit(exitForServiceErr(err))
}

// userLine is what the person at the terminal reads for err, or "" when err is
// internal and its text is only logged.
func userLine(err error) string {
	var (
		unsupported *domain.UnsupportedError
		refused     *domain.PodRefusedError
		slow        *SlowUploadError
	)
	switch {
	case errors.Is(err, service.ErrNotFound):
		return "not found"
	case errors.Is(err, service.ErrContentRefused):
		return err.Error()
	case errors.Is(err, service.ErrScreenUnavailable):
		return "content screening is unavailable; try again in a few minutes"
	case errors.Is(err, service.ErrQuarantined):
		return "this paste is quarantined by the operator"
	case errors.Is(err, service.ErrInvalidName):
		return "name must be 1–60 printable chars, no newlines"
	case errors.Is(err, domain.ErrUnsupportedKind):
		if errors.As(err, &unsupported) {
			return unsupported.Error()
		}
		return domain.ErrUnsupportedKind.Error()
	case errors.Is(err, domain.ErrUnsafeArchive):
		return domain.ErrUnsafeArchive.Error()
	case errors.Is(err, domain.ErrTooManyFiles):
		return domain.ErrTooManyFiles.Error()
	case errors.Is(err, domain.ErrBaseMoved):
		return domain.ErrBaseMoved.Error()
	case errors.Is(err, domain.ErrBusy):
		return "another change to this paste is still settling; retry shortly"
	case errors.Is(err, domain.ErrStoreBusy):
		return "busy storing other uploads; try again in a minute"
	case errors.Is(err, domain.ErrPodsUnavailable):
		return domain.ErrPodsUnavailable.Error()
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &slow):
		return slow.Error()
	case errors.Is(err, service.ErrBlobWrite):
		return ""
	case isUserError(err):
		return err.Error()
	}
	return ""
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
