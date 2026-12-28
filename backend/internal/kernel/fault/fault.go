// Package fault classifies failures the way the worker system treats them. A fault carries a
// category, a message that is safe to show, and an optional cause for logs. Context
// cancellation and "outcome unknown" are separate from category: they mean "resolve the
// persisted outcome before replaying", not "retry".
package fault

import (
	"context"
	"errors"
	"time"
)

// Category mirrors the ten worker error categories (master prompt §23).
type Category uint8

const (
	Validation Category = iota + 1
	Authentication
	Authorization
	Configuration
	TransientInfra
	PermanentInfra
	RateLimited
	UpstreamProtocol
	MissingData
	StaleData
	categoryEnd
)

var names = [...]string{
	Validation: "validation", Authentication: "authentication", Authorization: "authorization",
	Configuration: "configuration", TransientInfra: "transient_infra", PermanentInfra: "permanent_infra",
	RateLimited: "rate_limited", UpstreamProtocol: "upstream_protocol", MissingData: "missing_data",
	StaleData: "stale_data",
}

func (c Category) String() string {
	if c == 0 || c >= categoryEnd {
		return "unknown"
	}
	return names[c]
}

// AllCategories lists every defined category.
func AllCategories() []Category {
	out := make([]Category, 0, categoryEnd-1)
	for c := Category(1); c < categoryEnd; c++ {
		out = append(out, c)
	}
	return out
}

// Class is how the job system treats a failure.
type Class uint8

const (
	ClassTransient Class = iota + 1
	ClassRateLimit
	ClassPermanent
)

// Retry is a class plus the supplied delay for a rate limit.
type Retry struct {
	Class Class
	After time.Duration
}

// RetryClass maps a category to its retry treatment. Stale data is transient (a later refresh may
// supply evidence); missing data ends the attempt without retry.
func (c Category) RetryClass(retryAfter time.Duration) Retry {
	switch c {
	case TransientInfra, StaleData:
		return Retry{Class: ClassTransient}
	case RateLimited:
		return Retry{Class: ClassRateLimit, After: retryAfter}
	case Validation, Authentication, Authorization, Configuration, PermanentInfra, UpstreamProtocol, MissingData:
		return Retry{Class: ClassPermanent}
	}
	return Retry{}
}

// Error is a classified failure. Error() is the safe message only.
type Error struct {
	Category   Category
	Message    string
	RetryAfter time.Duration
	cause      error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.cause }

// Wrap classifies cause under a safe message.
func Wrap(c Category, safe string, cause error) *Error {
	return &Error{Category: c, Message: safe, cause: cause}
}

func New(c Category, safe string) *Error { return &Error{Category: c, Message: safe} }

func NewRateLimited(after time.Duration, safe string) *Error {
	return &Error{Category: RateLimited, Message: safe, RetryAfter: after}
}

// CategoryOf finds the nearest classification. An unclassified error is PermanentInfra so it can
// never be mistaken for success or silently retried; nil has no category.
func CategoryOf(err error) Category {
	if err == nil {
		return 0
	}
	var f *Error
	if errors.As(err, &f) {
		return f.Category
	}
	return PermanentInfra
}

// RetryOf is the retry treatment of err.
func RetryOf(err error) Retry {
	var f *Error
	if errors.As(err, &f) {
		return f.Category.RetryClass(f.RetryAfter)
	}
	return CategoryOf(err).RetryClass(0)
}

// IsCancellation reports a cancelled or expired context anywhere in the chain.
func IsCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type ambiguous struct{ cause error }

func (a *ambiguous) Error() string { return "outcome unknown: " + a.cause.Error() }
func (a *ambiguous) Unwrap() error { return a.cause }

// Ambiguous marks a failure after which the effect may have happened (a lost response, a
// cancelled commit). The caller must resolve the persisted outcome, replaying the same request
// identity, before doing anything else. It never mints a second key.
func Ambiguous(cause error) error { return &ambiguous{cause} }

func IsAmbiguous(err error) bool {
	var a *ambiguous
	return errors.As(err, &a)
}
