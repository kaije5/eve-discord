package application

import "errors"

// Failures of the use cases. The web adapter maps them to fixed answers; none carries contract
// data.
var (
	ErrNotFound = errors.New("contracts: not found")
	// ErrConflict: the row changed since the caller read it.
	ErrConflict    = errors.New("contracts: the entry changed")
	ErrUnavailable = errors.New("contracts: unavailable")
	// ErrDisabled: the module is switched off.
	ErrDisabled = errors.New("contracts: the module is switched off")
)

// Invalid is a request the caller can fix. Its text is safe to show.
type Invalid string

func (e Invalid) Error() string { return string(e) }
