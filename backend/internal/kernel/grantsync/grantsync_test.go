package grantsync_test

import (
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
)

func at(v int64) *clock.Millis { m := clock.Millis(v); return &m }

// Mirrors the wait_until helper of the Rust sources: a missing or past expiry is no wait.
func TestUntilIsTheWaitToAFutureExpiryAndZeroOtherwise(t *testing.T) {
	now := clock.Millis(1_000_000)
	for name, tc := range map[string]struct {
		expires *clock.Millis
		want    time.Duration
	}{
		"unknown":   {nil, 0},
		"past":      {at(999_999), 0},
		"now":       {at(1_000_000), 0},
		"in a bit":  {at(1_000_001), time.Millisecond},
		"in 30 min": {at(1_000_000 + 1_800_000), 30 * time.Minute},
	} {
		if got := grantsync.Until(tc.expires, now); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// Option's max in the reference: None is below every Some.
func TestLaterTakesTheSlowerCacheAndKnowsWhenNeitherIsKnown(t *testing.T) {
	if grantsync.Later(nil, nil) != nil {
		t.Fatal("two unknown expiries are unknown")
	}
	if v := grantsync.Later(nil, at(5)); v == nil || *v != 5 {
		t.Fatal("one known")
	}
	if v := grantsync.Later(at(9), nil); v == nil || *v != 9 {
		t.Fatal("one known")
	}
	if v := grantsync.Later(at(9), at(5)); *v != 9 {
		t.Fatal("later")
	}
	if v := grantsync.Later(at(5), at(9)); *v != 9 {
		t.Fatal("later")
	}
}
