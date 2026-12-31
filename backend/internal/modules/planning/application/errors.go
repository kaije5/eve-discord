package application

import (
	"errors"
	"fmt"
)

// Failures of the use cases. The adapters map them to fixed answers; none carries names, types or
// quantities beyond the module's own fixed sentences.
var (
	// ErrNotFound: no such goal or suggestion in this workspace (another workspace's id included).
	ErrNotFound = errors.New("planning: not found")
	// ErrConflict: the goal or suggestion changed or is in the wrong state.
	ErrConflict = errors.New("planning: the goal changed; reload it and try again")
	// ErrSuggestionsOff: suggestions are switched off.
	ErrSuggestionsOff = errors.New("planning: suggestions are switched off")
	// ErrPlanStarted: a part's industry plan is running or finished, so planning will not drop the
	// goal that backs it. The pilot finishes or cancels the plan in industry first.
	ErrPlanStarted = errors.New("planning: that part's industry plan is already under way; finish or cancel it in industry first")
	// ErrUnavailable: a dependency failed; the cause is for the log only.
	ErrUnavailable = errors.New("planning: planning is unavailable")
)

// Invalid is a request the caller can fix. Its text is one of the module's fixed, user-safe
// sentences.
type Invalid string

func (e Invalid) Error() string { return string(e) }

// Exceeds: an export above the delivered surplus; Available units can still be exported.
type Exceeds struct{ Available uint64 }

func (e *Exceeds) Error() string {
	return fmt.Sprintf("only %d of delivered surplus can be exported", e.Available)
}

// unavailable is ErrUnavailable with a cause for logs; it reads as the safe text.
type unavailable struct{ cause error }

func (e *unavailable) Error() string        { return ErrUnavailable.Error() }
func (e *unavailable) Unwrap() error        { return e.cause }
func (e *unavailable) Is(target error) bool { return target == ErrUnavailable }

// Unavailable wraps a dependency failure as ErrUnavailable, keeping the cause for the log.
func Unavailable(cause error) error { return &unavailable{cause: cause} }
