package application

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// HistoryResult is what a source returns for one market's daily history.
type HistoryResult struct {
	NotModified bool
	Days        []domain.HistoryDay
	ETag        string
	Expires     clock.Millis
}

// HistorySource is where history comes from.
type HistorySource interface {
	History(ctx context.Context, m market.Market, ifNoneMatch string) (HistoryResult, error)
}

// HistoryCollector fetches the daily history of one market, stores it and recomputes the
// baselines of every supported window in the same transaction.
type HistoryCollector struct {
	store   HistoryStore
	source  HistorySource
	clk     clock.Clock
	ids     IDs
	periods []uint32
	publish bool
}

// NewHistoryCollector returns a collector keeping a baseline for each of periodsDays.
// publishEvents writes a MarketBaselineUpdated row, at most one per market and UTC day.
func NewHistoryCollector(store HistoryStore, source HistorySource, clk clock.Clock, ids IDs, periodsDays []uint32, publishEvents bool) *HistoryCollector {
	return &HistoryCollector{store: store, source: source, clk: clk, ids: ids, periods: append([]uint32(nil), periodsDays...), publish: publishEvents}
}

// Collect runs one FetchMarketHistory job.
func (c *HistoryCollector) Collect(ctx context.Context, j FetchJob, correlation string) (CollectOutcome, error) {
	id := SubscriptionID(j.SubscriptionID)
	m := j.Market()
	stored, demand, found, err := c.store.Subscription(ctx, id)
	if err != nil {
		return 0, err
	}
	if !found || stored != m || demand == 0 {
		return Skipped, nil
	}
	etag, expires, err := c.store.HistoryHead(ctx, id)
	if err != nil {
		return 0, err
	}
	if expires != 0 && c.clk.Now() < expires {
		return Skipped, nil
	}
	res, err := c.source.History(ctx, m, etag)
	if err != nil {
		return 0, err
	}
	now := c.clk.Now()
	today := domain.DayContaining(now)
	var longest uint32
	for _, p := range c.periods {
		longest = max(longest, p)
	}
	u := HistoryUpdate{Days: res.Days, ETag: res.ETag, Expires: res.Expires, FetchedAt: now, ScheduleKey: HistoryKey(m),
		LoadFrom: domain.UnixDay(int64(today) - int64(longest)),
		Recompute: func(stored []domain.HistoryDay) ([]market.Baseline, *Event) {
			var out []market.Baseline
			for _, w := range c.periods {
				if b, ok, err := domain.ComputeBaseline(stored, today, w); err == nil && ok {
					out = append(out, b)
				}
			}
			if len(out) == 0 || !c.publish {
				return out, nil
			}
			payload, _ := json.Marshal(market.BaselineUpdated{Region: uint32(m.Region), Type: uint32(m.Type), UTCDay: int32(today)}) // plain struct: cannot fail
			// One event per market and UTC day: the idempotency key repeats within a day.
			return out, &Event{Type: market.BaselineUpdatedType, Queue: market.EventQueue, Envelope: job.Envelope{JobID: c.ids.New(),
				JobType: market.BaselineUpdatedType, SchemaVersion: 1, CreatedAt: int64(now), ScheduledFor: int64(now),
				CorrelationID: correlation, IdempotencyKey: fmt.Sprintf("baseline:%d:%d", id, today), Payload: payload}}
		}}
	if err := c.store.RecordHistory(ctx, id, u); err != nil {
		return 0, err
	}
	if res.NotModified {
		return NotModified, nil
	}
	return Stored, nil
}
