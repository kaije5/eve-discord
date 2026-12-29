package domain

import (
	"math"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

const msPerDay = 86_400_000

// UnixDay is a UTC calendar day, as days since 1970-01-01.
type UnixDay int32

// DayContaining is the UTC day that holds the instant.
func DayContaining(at clock.Millis) UnixDay {
	d := floorDiv(int64(at), msPerDay)
	return UnixDay(max(min(d, math.MaxInt32), math.MinInt32))
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// HistoryDay is the market's record of one complete day.
type HistoryDay struct {
	Day        UnixDay
	Average    money.Price
	Volume     uint64
	OrderCount uint32
}

// ComputeBaseline is sum(average x volume) / sum(volume) over the window complete days before
// today (today is incomplete), rounded half up to hundredths (ADR 0009). Gaps are skipped, a day
// with a zero average is dropped, and an empty window or zero total volume gives ok=false: a
// baseline is never zero. A later duplicate of a day replaces the earlier one.
func ComputeBaseline(days []HistoryDay, today UnixDay, windowDays uint32) (b market.Baseline, ok bool, err error) {
	first := int64(today) - int64(windowDays)
	byDay := map[UnixDay]HistoryDay{}
	for _, d := range days {
		if int64(d.Day) >= first && d.Day < today && d.Average.Hundredths() > 0 {
			byDay[d.Day] = d
		}
	}
	var used []money.Day
	var total uint64
	for _, d := range byDay {
		if d.Volume == 0 {
			continue
		}
		if total > math.MaxUint64-d.Volume {
			return market.Baseline{}, false, money.ErrOverflow
		}
		total += d.Volume
		used = append(used, money.Day{Average: d.Average, Volume: d.Volume})
	}
	avg, ok, err := money.WeightedAverage(used)
	if err != nil || !ok {
		return market.Baseline{}, false, err
	}
	return market.Baseline{Average: avg, WindowDays: windowDays, DaysUsed: uint32(len(used)), TotalVolume: total}, true, nil
}
