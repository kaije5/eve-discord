package domain_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"pgregory.net/rapid"
)

func day(n int32, avg int64, vol uint64) domain.HistoryDay {
	return domain.HistoryDay{Day: domain.UnixDay(n), Average: mustPrice(avg), Volume: vol}
}

func mustPrice(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

const today = domain.UnixDay(1000)

func TestBaselineIsVolumeWeighted(t *testing.T) {
	// 100.00 x 1 and 200.00 x 3 give 175.00.
	b, ok, err := domain.ComputeBaseline([]domain.HistoryDay{day(999, 10_000, 1), day(998, 20_000, 3)}, today, 7)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if b.Average.Hundredths() != 17_500 || b.DaysUsed != 2 || b.TotalVolume != 4 || b.WindowDays != 7 {
		t.Fatalf("got %+v", b)
	}
}

func TestBaselineSkipsGapsTodayAndDaysOutsideTheWindow(t *testing.T) {
	days := []domain.HistoryDay{
		day(1000, 99_999, 100), // today: incomplete
		day(999, 10_000, 1),
		day(996, 30_000, 1), // 997 and 998 are simply absent
		day(993, 50_000, 1), // first day of a 7-day window is 993
		day(992, 90_000, 1), // outside
	}
	b, ok, err := domain.ComputeBaseline(days, today, 7)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if b.DaysUsed != 3 || b.Average.Hundredths() != 30_000 {
		t.Fatalf("got %+v", b)
	}
}

func TestBaselineDropsNonPositiveAveragesAndEmptyWindowsGiveNoBaseline(t *testing.T) {
	if _, ok, _ := domain.ComputeBaseline([]domain.HistoryDay{day(999, 0, 50)}, today, 7); ok {
		t.Fatal("a day with a zero average counts")
	}
	if _, ok, _ := domain.ComputeBaseline([]domain.HistoryDay{day(999, 100, 0)}, today, 7); ok {
		t.Fatal("zero total volume must give no baseline, never zero")
	}
	if _, ok, _ := domain.ComputeBaseline(nil, today, 7); ok {
		t.Fatal("no days must give no baseline")
	}
}

func TestBaselineRoundsHalfUp(t *testing.T) {
	// (1 x 1 + 2 x 1) / 2 = 1.5 hundredths -> 2.
	b, ok, _ := domain.ComputeBaseline([]domain.HistoryDay{day(999, 1, 1), day(998, 2, 1)}, today, 7)
	if !ok || b.Average.Hundredths() != 2 {
		t.Fatalf("got %+v ok=%v", b, ok)
	}
}

func TestBaselineSurvivesProductsBeyondInt64(t *testing.T) {
	big := int64(9_000_000_000_000_000_000) // x volume overflows int64 many times over
	b, ok, err := domain.ComputeBaseline([]domain.HistoryDay{day(999, big, 1_000_000_000_000)}, today, 7)
	if err != nil || !ok || b.Average.Hundredths() != big {
		t.Fatalf("got %+v ok=%v err=%v", b, ok, err)
	}
}

func TestUnixDayContainsTheInstantInUTC(t *testing.T) {
	if got := domain.DayContaining(clock.Millis(86_399_999)); got != 0 {
		t.Fatalf("last ms of day 0 is day %d", got)
	}
	if got := domain.DayContaining(clock.Millis(86_400_000)); got != 1 {
		t.Fatalf("first ms of day 1 is day %d", got)
	}
	if got := domain.DayContaining(clock.Millis(-1)); got != -1 {
		t.Fatalf("before the epoch is day %d", got)
	}
}

func TestBaselineAverageStaysBetweenTheDailyAverages(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 7).Draw(t, "days")
		var days []domain.HistoryDay
		lo, hi := int64(1<<62), int64(0)
		for i := 0; i < n; i++ {
			avg := rapid.Int64Range(1, 1_000_000_000).Draw(t, "avg")
			days = append(days, day(int32(999-i), avg, uint64(rapid.IntRange(1, 1_000_000).Draw(t, "vol"))))
			lo, hi = min(lo, avg), max(hi, avg)
		}
		b, ok, err := domain.ComputeBaseline(days, today, 7)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		if h := b.Average.Hundredths(); h < lo || h > hi {
			t.Fatalf("average %d outside [%d,%d]", h, lo, hi)
		}
	})
}
