// Package clock is the only source of time for domain and application code. Instants are UTC
// milliseconds since the Unix epoch (Millis); durations are time.Duration. Nothing sleeps in
// tests: a Manual clock is advanced explicitly.
package clock

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"sync/atomic"
	"time"
)

// Millis is a UTC instant in milliseconds since the Unix epoch, stored as BIGINT and sent to
// browsers as a decimal string.
type Millis int64

// Plus adds a duration, saturating at the int64 range. A negative duration moves back.
func (m Millis) Plus(d time.Duration) Millis {
	add := int64(d / time.Millisecond)
	s := int64(m) + add
	if add > 0 && s < int64(m) {
		return math.MaxInt64
	}
	if add < 0 && s > int64(m) {
		return math.MinInt64
	}
	return Millis(s)
}

func (m Millis) Time() time.Time { return time.UnixMilli(int64(m)).UTC() }

// FromTime truncates to whole milliseconds.
func FromTime(t time.Time) Millis { return Millis(t.UnixMilli()) }

func (m Millis) MarshalJSON() ([]byte, error) {
	return []byte(`"` + strconv.FormatInt(int64(m), 10) + `"`), nil
}

func (m *Millis) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("clock: unix milliseconds must be a decimal string")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return errors.New("clock: not a decimal unix millisecond value")
	}
	*m = Millis(n)
	return nil
}

// Clock reports the current instant.
type Clock interface{ Now() Millis }

// System is the wall clock.
type System struct{}

func (System) Now() Millis { return FromTime(time.Now()) }

// Manual is a settable clock, safe for concurrent use.
type Manual struct{ v atomic.Int64 }

func NewManual(start Millis) *Manual {
	m := &Manual{}
	m.v.Store(int64(start))
	return m
}

func (m *Manual) Now() Millis { return Millis(m.v.Load()) }

func (m *Manual) Advance(d time.Duration) {
	for {
		cur := m.v.Load()
		if m.v.CompareAndSwap(cur, int64(Millis(cur).Plus(d))) {
			return
		}
	}
}

func (m *Manual) Set(t Millis) { m.v.Store(int64(t)) }
