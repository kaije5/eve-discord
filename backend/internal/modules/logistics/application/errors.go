package application

import (
	"errors"
	"fmt"
)

// Failures of the use cases. The adapters map them to fixed answers; none carries cargo, places
// or exit text beyond the module's own fixed sentences.
var (
	// ErrNotFound: no such trip, hold or line in this workspace (another workspace's id included).
	ErrNotFound = errors.New("logistics: not found")
	// ErrConflict: the trip or line changed since the caller read it.
	ErrConflict = errors.New("logistics: the trip changed; reload it and try again")
	// ErrPaused: dispatch is switched off.
	ErrPaused = errors.New("logistics: dispatch is paused")
	// ErrUnavailable: a dependency failed; the cause is for the log only.
	ErrUnavailable = errors.New("logistics: trips are unavailable")
)

// Invalid is a request the caller can fix. Its text is one of the module's fixed, user-safe
// sentences.
type Invalid string

func (e Invalid) Error() string { return string(e) }

// Blocked is a rule that stops the action; its text says what to do.
type Blocked string

func (e Blocked) Error() string { return string(e) }

// DoesNotFit: the load does not fit; Fits units would.
type DoesNotFit struct{ Fits uint64 }

func (e *DoesNotFit) Error() string { return fmt.Sprintf("only %d fit", e.Fits) }

// Insufficient: the stock is short; Available units are free.
type Insufficient struct{ Available uint64 }

func (e *Insufficient) Error() string { return fmt.Sprintf("only %d available", e.Available) }

// unavailable is ErrUnavailable with a cause for logs; it reads as the safe text.
type unavailable struct{ cause error }

func (e *unavailable) Error() string        { return ErrUnavailable.Error() }
func (e *unavailable) Unwrap() error        { return e.cause }
func (e *unavailable) Is(target error) bool { return target == ErrUnavailable }

// Unavailable wraps a dependency failure as ErrUnavailable, keeping the cause for the log.
func Unavailable(cause error) error { return &unavailable{cause: cause} }
