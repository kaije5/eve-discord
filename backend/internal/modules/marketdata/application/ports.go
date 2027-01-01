// Package application holds the market-data use cases: demand (who needs which market), the two
// collections (orders and history) and the read side other modules reach through their own narrow
// interfaces. It knows no SQL, HTTP or Redis; the adapters implement the ports below.
package application

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// SubscriptionID names a shared market's row. It is internal: users and other modules hold
// markets by (region, type).
type SubscriptionID int64

// Job types of the two collections (contracts/messages).
const (
	FetchOrdersType  = "FetchMarketOrders"
	FetchHistoryType = "FetchMarketHistory"
)

// Schedule key prefixes. A schedule exists while at least one holder holds the market.
const (
	OrdersPrefix  = "market-orders:"
	HistoryPrefix = "market-history:"
)

// OrdersKey and HistoryKey are the schedule keys of one market.
func OrdersKey(m market.Market) string { return fmt.Sprintf("%s%d:%d", OrdersPrefix, m.Region, m.Type) }
func HistoryKey(m market.Market) string {
	return fmt.Sprintf("%s%d:%d", HistoryPrefix, m.Region, m.Type)
}

// FetchJob is the payload of both collection jobs. The subscription id is checked against the
// market on every run, so a payload for a deleted or replaced subscription does nothing.
type FetchJob struct {
	SubscriptionID int64  `json:"subscription_id"`
	Region         uint32 `json:"region_id"`
	Type           uint32 `json:"type_id"`
}

// Market is the market the payload names.
func (j FetchJob) Market() market.Market {
	return market.Market{Region: id.Region(j.Region), Type: id.Type(j.Type)}
}

// ScheduleSpec is one recurring job of a subscribed market.
type ScheduleSpec struct {
	Key           string
	Queue         string // registry name of the queue
	JobType       string
	SchemaVersion uint16
	Payload       json.RawMessage
	Interval      time.Duration
}

// Planner says which schedules a subscribed market needs. It is the one place that knows the
// keys, queues, payloads and intervals, so a store only has to keep them in step with demand.
type Planner struct{ OrdersInterval, HistoryInterval time.Duration }

// Specs are the two schedules of a market.
func (p Planner) Specs(id SubscriptionID, m market.Market) []ScheduleSpec {
	payload, _ := json.Marshal(FetchJob{SubscriptionID: int64(id), Region: uint32(m.Region), Type: uint32(m.Type)}) // plain struct: cannot fail
	return []ScheduleSpec{
		{Key: OrdersKey(m), Queue: "MarketOrders", JobType: FetchOrdersType, SchemaVersion: 1, Payload: payload, Interval: p.OrdersInterval},
		{Key: HistoryKey(m), Queue: "MarketHistory", JobType: FetchHistoryType, SchemaVersion: 1, Payload: payload, Interval: p.HistoryInterval},
	}
}

// ReconcileReport counts what a reconcile changed.
type ReconcileReport struct{ Created, Removed int }

// Subscriptions persists demand: holders, the shared subscriptions they point at and the
// schedules that follow demand. Every method is one atomic, idempotent operation. A holder
// holds one market at a time; holding another moves the hold. The store owns lock order and the
// retry of transactions the server aborts.
type Subscriptions interface {
	// Hold creates the subscription and its schedules on first use. An unknown region or an item
	// that cannot be traded is a validation fault.
	Hold(ctx context.Context, holder string, m market.Market, now clock.Millis) (SubscriptionID, error)
	// Release removes a holder; an unknown holder changes nothing. The schedules go with the
	// last holder, the stored data stays until retention.
	Release(ctx context.Context, holder string, now clock.Millis) error
	// ReplaceHolds makes the holders whose key starts with prefix exactly holds, in one
	// transaction. A hold whose market is no longer valid is skipped and its key returned.
	ReplaceHolds(ctx context.Context, prefix string, holds []market.Hold, now clock.Millis) (skipped []string, err error)
	// Reconcile makes the schedules match the subscriptions: missing ones are created, existing
	// ones take the configured interval and keep their next run, schedules without demand go.
	Reconcile(ctx context.Context, now clock.Millis) (ReconcileReport, error)
}

// Event is a message the collection publishes through the transactional outbox, in the same
// commit as the data it announces.
type Event struct {
	Type     string
	Queue    string
	Envelope job.Envelope
}

// SnapshotHead is the stored header of a market's latest snapshot. Expires is zero when ESI
// sent no cache window.
type SnapshotHead struct {
	ObservedAt clock.Millis
	// ETag is the validator of page 1, kept for the monitor and older readers.
	ETag string
	// PageETags are the validators of every page of the stored read, in page order; its length is
	// the page count. Nil for a snapshot stored before they were kept: such a market is read in
	// full, never confirmed.
	PageETags []string
	Expires   clock.Millis
}

// NewSnapshot is a snapshot to store.
type NewSnapshot struct {
	ObservedAt, FetchedAt clock.Millis
	ETag                  string
	// PageETags are the validators of every page, in page order. A snapshot whose observation or
	// validators differ from the stored ones is a new observation and clears its confirmation.
	PageETags  []string
	Expires    clock.Millis
	OrderCount int
	// WithLevels says the price ladders are part of this snapshot (even when none is left). A
	// snapshot written without them answers "not collected" to a depth read, never an empty book.
	WithLevels bool
	Ladders    []domain.LocationLadder
}

// SubscriptionReader finds a subscription.
type SubscriptionReader interface {
	// Subscription returns found=false when the subscription does not exist.
	Subscription(ctx context.Context, id SubscriptionID) (m market.Market, demand int64, found bool, err error)
}

// OrderStore persists order snapshots.
type OrderStore interface {
	SubscriptionReader
	// SnapshotHead is nil when the market was never collected.
	SnapshotHead(ctx context.Context, id SubscriptionID) (*SnapshotHead, error)
	// TouchSnapshot records a 304: ESI confirmed the stored book unchanged at fetchedAt. The fetch
	// time, the confirmation time (never moved back) and the cache window move; the observation,
	// the ETag and the prices stay as they are.
	TouchSnapshot(ctx context.Context, id SubscriptionID, fetchedAt, expires clock.Millis) error
	// StoreSnapshot replaces the snapshot and its location rows and writes ev (when not nil) in
	// one transaction after locking the subscription. It stores nothing and reports false when
	// the stored observation is newer.
	StoreSnapshot(ctx context.Context, id SubscriptionID, snap NewSnapshot, rows []domain.LocationBest, ev *Event) (stored bool, err error)
}

// HistoryUpdate is everything one history commit writes.
type HistoryUpdate struct {
	// Days are upserted; nil on a 304.
	Days []domain.HistoryDay
	// ETag replaces the stored one when not empty; Expires likewise when not zero.
	ETag    string
	Expires clock.Millis
	// FetchedAt is the local time of the fetch.
	FetchedAt clock.Millis
	// ScheduleKey is the history schedule, advanced to Expires when that is later than FetchedAt.
	ScheduleKey string
	// LoadFrom is the first day of the stored history Recompute needs.
	LoadFrom domain.UnixDay
	// Recompute turns the stored days (after the upsert) into the baselines to keep and the event
	// to publish. It is pure: the transaction may run it again.
	Recompute func(stored []domain.HistoryDay) (baselines []market.Baseline, ev *Event)
}

// HistoryStore persists daily history and its baselines.
type HistoryStore interface {
	SubscriptionReader
	// HistoryHead is the stored validator and cache window (zero when none).
	HistoryHead(ctx context.Context, id SubscriptionID) (etag string, expires clock.Millis, err error)
	// RecordHistory runs in one transaction after locking the subscription.
	RecordHistory(ctx context.Context, id SubscriptionID, u HistoryUpdate) error
}

// ReadStore reads what the collections stored. Each method is one consistent read.
type ReadStore interface {
	// Snapshot is the latest snapshot header and its location rows; nil when none was stored.
	Snapshot(ctx context.Context, m market.Market) (*StoredSnapshot, error)
	// History is the stored days from first on and the revision of the stored baseline of the
	// window (zero when none), read together.
	History(ctx context.Context, m market.Market, first domain.UnixDay, window uint32) (days []domain.HistoryDay, revision clock.Millis, err error)
	// HistoryMany answers History for every market in one consistent read. A market with no
	// subscription is absent from the result.
	HistoryMany(ctx context.Context, ms []market.Market, first domain.UnixDay, window uint32) (map[market.Market]StoredHistory, error)
}

// StoredHistory is the stored days of one market and the revision of its stored baseline.
type StoredHistory struct {
	Days     []domain.HistoryDay
	Revision clock.Millis
}

// StoredLevels are the price ladders of one location in a market's latest snapshot. Asks run
// cheapest first, bids highest first.
type StoredLevels struct {
	ObservedAt clock.Millis
	// ConfirmedAt is the last 304 that confirmed this observation; zero when none did.
	ConfirmedAt                  clock.Millis
	Asks, Bids                   []domain.Level
	AsksTruncated, BidsTruncated bool
}

// DepthStore reads stored ladders in one consistent read.
type DepthStore interface {
	// Levels is nil when the market has no snapshot with stored levels (never collected, or
	// written before ladders were kept). A location without a ladder is an empty book.
	Levels(ctx context.Context, m market.Market, location uint64) (*StoredLevels, error)
	// LevelsMany answers Levels for every key in one consistent read. A key with no stored levels
	// is absent from the result, as Levels answers nil for it.
	LevelsMany(ctx context.Context, keys []LevelKey) (map[LevelKey]*StoredLevels, error)
}

// LevelKey names the ladders of one item at one location of its region.
type LevelKey struct {
	Market   market.Market
	Location uint64
}

// StoredSnapshot is the latest complete order snapshot of a market.
type StoredSnapshot struct {
	ObservedAt, FetchedAt clock.Millis
	// ConfirmedAt is the last 304 that confirmed this observation; zero when none did. A price's
	// age is counted from the later of ObservedAt and ConfirmedAt (domain.FreshnessBasis).
	ConfirmedAt clock.Millis
	Locations   []domain.LocationBest
}

// IDs makes the identifiers of the events a collection writes (lowercase version 4 UUIDs).
type IDs interface{ New() string }
