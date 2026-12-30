// Package grantsync is what a synchronisation source reports to the grants runner. It lives in the
// kernel so that a feature module and the grants module share one result type without importing
// each other: the grants module declares the Source port it consumes, each feature module's source
// satisfies it structurally, and this is the only type they have in common.
package grantsync

import (
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// Report is what a source tells the runner after a run that committed.
type Report struct {
	// NextEligibleIn is the ESI cache expiry relative to the run: the source is not run again
	// before it. Zero when ESI named none; the runner still waits half the source's interval.
	NextEligibleIn time.Duration
}

// Until is the wait from now until expires, as a source reports it. An expiry that is not known
// (nil), not in the future or not representable gives zero, never a negative wait.
func Until(expires *clock.Millis, now clock.Millis) time.Duration {
	if expires == nil || *expires <= now {
		return 0
	}
	return time.Duration(int64(*expires)-int64(now)) * time.Millisecond
}

// Later is the later of two optional expiries, nil when neither is known: a source that reads two
// resources waits for the slower cache.
func Later(a, b *clock.Millis) *clock.Millis {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *b > *a:
		return b
	}
	return a
}
