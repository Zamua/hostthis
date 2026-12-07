package domain

import "errors"

// The persistence-outcome sentinel vocabulary every storage backend returns
// and every caller matches with errors.Is (docs/spec/metadata.md "The storage contract
// and its conformance suite"). The storage package re-exports each under a
// storage.Err... alias of the SAME value, so errors.Is holds under either name.
//
// The message text is stable contract, "storage:" prefix included: sentinel
// messages reach user-facing output (SSH stderr, HTTP error bodies).
var (
	// ErrNotFound is returned by any repo when a lookup misses.
	ErrNotFound = errors.New("storage: not found")

	// ErrSlugTaken is returned by an insert when the chosen slug
	// already exists (as a paste OR a site), and by room creation when
	// the minted (app, id) pair collides. The caller retries with a
	// fresh slug/id.
	ErrSlugTaken = errors.New("storage: slug already taken")

	// ErrOverUserQuota is returned when accepting a write would push an
	// identity's active bytes past its per-user cap.
	ErrOverUserQuota = errors.New("storage: would exceed user quota")

	// ErrRoomDataFull is returned when accepting a write would push a
	// single room past its per-room byte or key-count cap. The prior
	// value is left intact. The service layer maps it to a 413.
	ErrRoomDataFull = errors.New("storage: room is at its data cap")

	// ErrAppRoomsFull is returned when accepting a room creation or a
	// write would push an APP's aggregate room bytes past the per-app
	// cap. The service layer maps it to a 507.
	ErrAppRoomsFull = errors.New("storage: app room storage is at capacity")

	// ErrVersionCurrentlyServed is returned when a version mutation would
	// remove the bytes currently selected by the paste's serving head.
	ErrVersionCurrentlyServed = errors.New("storage: version is currently served")

	// ErrBaseMoved refuses a redeploy whose base is no longer the head: the
	// site changed while it ran, and it never rebases.
	ErrBaseMoved = errors.New("the site changed while this deploy ran; nothing was saved, retry")

	// ErrBadReuse refuses a version that names objects it may not share.
	ErrBadReuse = errors.New("storage: version shares an object outside its base")

	// ErrBusy is returned when a paste mutation is refused, having persisted
	// nothing, because another change to that paste has not settled yet.
	ErrBusy = errors.New("storage: another change to this paste is still settling; retry shortly")

	// ErrStoreBusy is returned when a blob write waited too long for admission
	// to the blob store, having written nothing. Retrying later can succeed.
	ErrStoreBusy = errors.New("storage: busy storing other uploads; try again in a minute")

	// ErrTooManyNewKeys is returned by AdmitNewKey when the subnet has
	// hit its fresh-key quota for the window (the Sybil rate limit).
	ErrTooManyNewKeys = errors.New("storage: too many new keys from this network")
)

// ErrRoomValueNotText is a room value the default room rules refuse: binary,
// too large, or carrying a long base64 run (docs/spec/rooms.md "Default room rules").
var ErrRoomValueNotText = errors.New("room values must be small text/JSON; host files as a site (tar czf - dir | ssh hostthis.dev)")

// ErrQuarantined is a slug the operator has quarantined (docs/spec/moderation.md
// "Quarantine"). Its QuarantinedError also matches ErrNotFound, so every
// reader serves a quarantined slug as absent unless it asks otherwise.
var ErrQuarantined = errors.New("storage: quarantined by the operator")

// QuarantinedError names the quarantined slug's owner, so only that owner is
// told why it is unavailable.
type QuarantinedError struct {
	Identity Identity
}

func (e *QuarantinedError) Error() string { return ErrQuarantined.Error() }

func (e *QuarantinedError) Is(target error) bool {
	return target == ErrQuarantined || target == ErrNotFound
}
