package application

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// OrdersResult is what a source returns for one market: either a complete order book or a
// confirmation. NotModified means every stored page answered 304 and the page count is unchanged;
// it is never set for a market of which any page was not confirmed.
type OrdersResult struct {
	NotModified bool
	Orders      []domain.Order
	ObservedAt  clock.Millis
	// ETag is the validator of page 1; PageETags are those of every page, in page order.
	ETag      string
	PageETags []string
	// Expires is zero when the source sent no cache window.
	Expires        clock.Millis
	SkippedInvalid int
}

// OrdersSource is where orders come from: ESI in production, a controlled server in tests. A
// result is complete (every page, one Last-Modified), a confirmation of the whole stored market, or
// an error. pageETags are the stored validators of every page (nil when none are stored): the
// source asks for each page conditionally and reads the whole market again when any page changed.
type OrdersSource interface {
	Orders(ctx context.Context, m market.Market, pageETags []string) (OrdersResult, error)
}

// CollectOutcome says what one run did.
type CollectOutcome uint8

const (
	// Skipped: no demand, a stale schedule or the cache window has not passed. No request was sent.
	Skipped CollectOutcome = iota + 1
	NotModified
	// Older: the source returned an older observation than the stored one; nothing changed.
	Older
	Stored
)

func (o CollectOutcome) String() string {
	switch o {
	case Skipped:
		return "skipped"
	case NotModified:
		return "not_modified"
	case Older:
		return "older"
	case Stored:
		return "stored"
	}
	return "invalid"
}

// OrdersCollector fetches every page of one market, reduces it to per-location best prices and
// stores it with its outbox event in one transaction. A market is never half-updated.
type OrdersCollector struct {
	store   OrderStore
	source  OrdersSource
	clk     clock.Clock
	ids     IDs
	publish bool
	log     *slog.Logger
}

// NewOrdersCollector returns a collector. publishEvents writes a MarketSnapshotUpdated outbox row
// with each stored snapshot; leave it off until a module consumes the evaluation queue, or the
// queue only grows.
func NewOrdersCollector(store OrderStore, source OrdersSource, clk clock.Clock, ids IDs, publishEvents bool, log *slog.Logger) *OrdersCollector {
	if log == nil {
		log = slog.Default()
	}
	return &OrdersCollector{store: store, source: source, clk: clk, ids: ids, publish: publishEvents, log: log}
}

// Collect runs one FetchMarketOrders job. correlation is the job's correlation id.
func (c *OrdersCollector) Collect(ctx context.Context, j FetchJob, correlation string) (CollectOutcome, error) {
	id := SubscriptionID(j.SubscriptionID)
	m := j.Market()
	stored, demand, found, err := c.store.Subscription(ctx, id)
	if err != nil {
		return 0, err
	}
	if !found || stored != m || demand == 0 {
		return Skipped, nil
	}
	head, err := c.store.SnapshotHead(ctx, id)
	if err != nil {
		return 0, err
	}
	if head != nil && head.Expires != 0 && c.clk.Now() < head.Expires {
		return Skipped, nil
	}
	var pageETags []string
	if head != nil {
		pageETags = head.PageETags
	}
	res, err := c.source.Orders(ctx, m, pageETags)
	if err != nil {
		return 0, err
	}
	now := c.clk.Now()
	// A whole market confirmed by 304s, or read in full and found identical to the stored one (the
	// same observation and the same validator of every page), confirms the stored observation.
	if res.NotModified || sameBook(head, res) {
		if err := c.store.TouchSnapshot(ctx, id, now, res.Expires); err != nil {
			return 0, err
		}
		return NotModified, nil
	}
	if res.SkippedInvalid > 0 {
		c.log.Warn("dropped orders with unusable prices", "region", m.Region, "type", m.Type, "count", res.SkippedInvalid)
	}
	var ev *Event
	if c.publish {
		payload, err := json.Marshal(market.SnapshotUpdated{Region: uint32(m.Region), Type: uint32(m.Type), ObservedAt: int64(res.ObservedAt)})
		if err != nil {
			return 0, err
		}
		ev = c.event(market.SnapshotUpdatedType, market.EventQueue, fmt.Sprintf("snapshot:%d:%d", id, res.ObservedAt), correlation, now, payload)
	}
	ok, err := c.store.StoreSnapshot(ctx, id, NewSnapshot{ObservedAt: res.ObservedAt, FetchedAt: now, ETag: res.ETag, PageETags: res.PageETags,
		Expires: res.Expires, OrderCount: len(res.Orders), WithLevels: true, Ladders: domain.Ladders(res.Orders)}, domain.Aggregate(res.Orders), ev)
	if err != nil {
		return 0, err
	}
	if !ok {
		return Older, nil
	}
	return Stored, nil
}

// sameBook reports whether a full read is exactly the stored observation: the same time and the
// same validators for the same number of pages. Without stored validators nothing is the same.
func sameBook(head *SnapshotHead, res OrdersResult) bool {
	return head != nil && len(head.PageETags) > 0 && res.ObservedAt == head.ObservedAt && slices.Equal(res.PageETags, head.PageETags)
}

func (c *OrdersCollector) event(typ, queue, key, correlation string, now clock.Millis, payload json.RawMessage) *Event {
	return &Event{Type: typ, Queue: queue, Envelope: job.Envelope{JobID: c.ids.New(), JobType: typ, SchemaVersion: 1,
		CreatedAt: int64(now), ScheduledFor: int64(now), CorrelationID: correlation, IdempotencyKey: key, Payload: payload}}
}
