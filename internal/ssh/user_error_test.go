package ssh

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

// Only errors written for the user reach the terminal verbatim; a transport
// failure, which can name internal endpoints, does not.
func TestIsUserError(t *testing.T) {
	for _, err := range []error{
		service.ErrRawTooLarge,
		fmt.Errorf("deploy: %w", domain.ErrTooManyNewKeys),
		fmt.Errorf("%w; use `unpin` to clear", service.ErrVersionOutOfRange),
		&service.RefusedError{Rule: "r", Message: "m"},
		&roomsUsageError{msg: "usage"},
	} {
		if !isUserError(err) {
			t.Errorf("%v: want a user error", err)
		}
	}
	for _, err := range []error{
		errors.New("worker: /cells/paste/x: status 500: boom"),
		fmt.Errorf("blob put %q: %w", "k", errors.New("dial tcp 10.0.0.9:443: refused")),
	} {
		if isUserError(err) {
			t.Errorf("%v: want an internal error", err)
		}
	}
	if a, b := errorRef(), errorRef(); len(a) != 8 || a == b {
		t.Errorf("errorRef: %q %q", a, b)
	}
}
