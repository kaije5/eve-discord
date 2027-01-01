package domain_test

import (
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"pgregory.net/rapid"
)

const (
	limit = 15 * time.Minute
	base  = clock.Millis(1_800_000_000_000)
)

func at(d time.Duration) clock.Millis { return base + clock.Millis(d.Milliseconds()) }

// A 304 confirms the book as it is now: the age is counted from the later of the observation and
// the confirmation, and a missing confirmation (zero) changes nothing.
func TestTheFreshnessBasisIsTheLaterOfTheObservationAndTheConfirmation(t *testing.T) {
	for _, c := range []struct {
		name                string
		observed, confirmed clock.Millis
		want                clock.Millis
	}{
		{"never confirmed", at(0), 0, at(0)},
		{"confirmed after the observation", at(0), at(20 * time.Minute), at(20 * time.Minute)},
		{"confirmed at the observation", at(0), at(0), at(0)},
		{"a confirmation older than the observation is ignored", at(10 * time.Minute), at(5 * time.Minute), at(10 * time.Minute)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := domain.FreshnessBasis(c.observed, c.confirmed); got != c.want {
				t.Fatalf("basis = %d, want %d", got, c.want)
			}
		})
	}
}

// The age boundary: exactly the limit is still fresh, one millisecond more is stale, counted from
// the confirmation when there is one.
func TestTheAgeBoundaryIsCountedFromTheConfirmation(t *testing.T) {
	observed := at(0)
	for _, c := range []struct {
		name      string
		confirmed clock.Millis
		now       clock.Millis
		want      market.FreshnessKind
		age       time.Duration
	}{
		{"unconfirmed, at the limit", 0, at(limit), market.Fresh, 0},
		{"unconfirmed, one millisecond past", 0, at(limit) + 1, market.Stale, limit + time.Millisecond},
		{"confirmed 20 min in, 30 min in", at(20 * time.Minute), at(30 * time.Minute), market.Fresh, 0},
		{"confirmed 20 min in, exactly the limit after", at(20 * time.Minute), at(20*time.Minute + limit), market.Fresh, 0},
		{"confirmed 20 min in, one millisecond past", at(20 * time.Minute), at(20*time.Minute+limit) + 1, market.Stale, limit + time.Millisecond},
		{"confirmed in the future of now is fresh", at(40 * time.Minute), at(30 * time.Minute), market.Fresh, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			basis := domain.FreshnessBasis(observed, c.confirmed)
			got := domain.FreshnessOf(&basis, c.now, limit)
			if got.Kind != c.want || got.Age != c.age {
				t.Fatalf("freshness = %+v, want kind %v age %v", got, c.want, c.age)
			}
		})
	}
}

// Whatever the two times are, the answer depends on the later one only, and a confirmation never
// makes a price older.
func TestTheConfirmationNeverMakesAPriceOlder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		observed := clock.Millis(rapid.Int64Range(0, 1<<40).Draw(t, "observed"))
		confirmed := clock.Millis(rapid.Int64Range(0, 1<<40).Draw(t, "confirmed"))
		now := clock.Millis(rapid.Int64Range(0, 1<<40).Draw(t, "now"))
		l := time.Duration(rapid.Int64Range(0, int64(time.Hour/time.Millisecond)).Draw(t, "limit")) * time.Millisecond
		basis := domain.FreshnessBasis(observed, confirmed)
		if basis < observed {
			t.Fatalf("basis %d older than the observation %d", basis, observed)
		}
		plain := domain.FreshnessOf(&observed, now, l)
		confirmedFresh := domain.FreshnessOf(&basis, now, l)
		if plain.Kind == market.Fresh && confirmedFresh.Kind != market.Fresh {
			t.Fatalf("a fresh price became %v after a confirmation", confirmedFresh.Kind)
		}
		wantFresh := now <= basis || time.Duration(now-basis)*time.Millisecond <= l
		if (confirmedFresh.Kind == market.Fresh) != wantFresh {
			t.Fatalf("now %d basis %d limit %v: kind %v", now, basis, l, confirmedFresh.Kind)
		}
	})
}
