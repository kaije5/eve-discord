package clock_test

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

func TestPlusSaturates(t *testing.T) {
	if got := clock.Millis(math.MaxInt64 - 5).Plus(10 * time.Second); got != math.MaxInt64 {
		t.Fatalf("got %d", got)
	}
	if got := clock.Millis(1000).Plus(250 * time.Millisecond); got != 1250 {
		t.Fatalf("got %d", got)
	}
	if got := clock.Millis(10).Plus(-time.Hour); got != math.MinInt64+0 && got > 10 {
		t.Fatalf("negative durations must not move time forward: %d", got)
	}
}

func TestManualClockAdvancesWithoutSleeping(t *testing.T) {
	m := clock.NewManual(10)
	if m.Now() != 10 {
		t.Fatal("start")
	}
	m.Advance(2 * time.Second)
	if m.Now() != 2010 {
		t.Fatalf("advance: %d", m.Now())
	}
	m.Set(5)
	if m.Now() != 5 {
		t.Fatal("set")
	}
	var _ clock.Clock = m
	var _ clock.Clock = clock.System{}
}

func TestMillisTextOnTheWire(t *testing.T) {
	raw, _ := json.Marshal(clock.Millis(1765000000000))
	if string(raw) != `"1765000000000"` {
		t.Fatalf("wire %s", raw)
	}
	var back clock.Millis
	if err := json.Unmarshal(raw, &back); err != nil || back != 1765000000000 {
		t.Fatalf("%v %v", back, err)
	}
	if err := json.Unmarshal([]byte(`1765000000000`), &back); err == nil {
		t.Fatal("bare numbers are not the wire form")
	}
}

func TestTimeConversions(t *testing.T) {
	at := time.Date(2026, 12, 28, 18, 0, 0, 999_000_000, time.FixedZone("x", 3600))
	ms := clock.FromTime(at)
	if ms.Time().UTC() != time.Date(2026, 12, 28, 17, 0, 0, 999_000_000, time.UTC) {
		t.Fatalf("round trip: %v", ms.Time())
	}
	if clock.FromTime(time.Time{}) != clock.Millis(-62135596800000) {
		t.Fatal("zero time")
	}
}
