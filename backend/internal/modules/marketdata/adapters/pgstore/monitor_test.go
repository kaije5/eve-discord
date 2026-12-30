package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	mon "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// monitorRig is a migrated database that tests fill with raw rows: the monitor reads the tables
// only, so the rows are written the way the collectors leave them.
type monitorRig struct {
	t    *testing.T
	mon  *pgstore.Monitor
	db   pgtest.Database
	refr time.Duration
}

func newMonitorRig(t *testing.T) monitorRig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 4, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return monitorRig{t: t, db: db, refr: 5 * time.Minute, mon: pgstore.NewMonitor(pool, 5*time.Minute)}
}

// market adds a subscription and returns its id.
func (r monitorRig) market(region, typ int64) int64 {
	r.t.Helper()
	var sid int64
	if err := pgtest.Connect(r.t, r.db).QueryRow(context.Background(),
		`INSERT INTO market_data_subscriptions (region_id, type_id, demand, created_at) VALUES ($1, $2, 0, 0) RETURNING id`, region, typ).Scan(&sid); err != nil {
		r.t.Fatal(err)
	}
	return sid
}

func (r monitorRig) hold(holder string, sid int64, at clock.Millis) {
	r.t.Helper()
	if _, err := pgtest.Connect(r.t, r.db).Exec(context.Background(), `INSERT INTO market_data_demand_holders (holder, subscription_id, created_at) VALUES ($1, $2, $3)`, holder, sid, int64(at)); err != nil {
		r.t.Fatal(err)
	}
}

func (r monitorRig) snapshot(sid int64, observed, fetched clock.Millis) {
	r.t.Helper()
	if _, err := pgtest.Connect(r.t, r.db).Exec(context.Background(),
		`INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, order_count) VALUES ($1, $2, $3, 1)`, sid, int64(observed), int64(fetched)); err != nil {
		r.t.Fatal(err)
	}
}

func (r monitorRig) baseline(sid, window int64, computed clock.Millis) {
	r.t.Helper()
	if _, err := pgtest.Connect(r.t, r.db).Exec(context.Background(),
		`INSERT INTO market_data_baselines (subscription_id, window_days, average, days_used, total_volume, computed_at) VALUES ($1, $2, 1, 1, 1, $3)`, sid, window, int64(computed)); err != nil {
		r.t.Fatal(err)
	}
}

func (r monitorRig) evidence(at clock.Millis) mon.StageEvidence {
	r.t.Helper()
	e, err := r.mon.Collect(context.Background(), at)
	if err != nil {
		r.t.Fatal(err)
	}
	return e
}

func TestTheMonitorIsTheCollectionStage(t *testing.T) {
	if got := newMonitorRig(t).mon.Stage(); got != mon.Collection {
		t.Fatal(got)
	}
}

func TestDemandedListsOnlyMarketsWithHolders(t *testing.T) {
	r := newMonitorRig(t)
	held := r.market(10000002, 34)
	r.market(10000002, 35) // a subscription nobody holds is not demand
	r.hold("market-alerts:a", held, t0+5)
	r.hold("market-alerts:b", held, t0+9)
	got, err := r.mon.Demanded(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %+v", err, got)
	}
	d := got[0]
	if d.Market.Region != 10000002 || d.Market.Type != 34 || d.DemandSince != t0+5 || d.Snapshot != nil || len(d.Baselines) != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestHolderCountsGroupByMarketAndPrefix(t *testing.T) {
	r := newMonitorRig(t)
	a, b := r.market(1, 34), r.market(1, 35)
	r.hold("market-alerts:1", a, t0)
	r.hold("market-alerts:2", a, t0)
	r.hold("market-alerts:3", b, t0)
	r.hold("contracts:1", b, t0)
	got, err := r.mon.HolderCounts(context.Background(), "market-alerts:")
	if err != nil || len(got) != 2 || got[0].Market.Type != 34 || got[0].Count != 2 || got[1].Market.Type != 35 || got[1].Count != 1 {
		t.Fatalf("%v %+v", err, got)
	}
	// The prefix is a literal, not a pattern.
	if got, _ := r.mon.HolderCounts(context.Background(), "market-%"); len(got) != 0 {
		t.Fatalf("a wildcard matched: %+v", got)
	}
}

func TestNoDemandIsExpectedZeroNotMissing(t *testing.T) {
	r := newMonitorRig(t)
	e := r.evidence(t0)
	if e.Expected != 0 || e.Current != 0 || len(e.Outstanding) != 0 || e.OldestDueSince != nil || e.ObservedAt != t0 {
		t.Fatalf("%+v", e)
	}
	if a := mon.Assess(t0, mon.Evidence{Collection: &e}, mon.NewThresholds(5*time.Minute, 15*time.Minute)); a.Stages[0].Status != mon.Idle {
		t.Fatalf("%s", a.Stages[0].Status)
	}
}

func TestASharedMarketCountsOnceAndAFreshSnapshotIsCurrent(t *testing.T) {
	r := newMonitorRig(t)
	sid := r.market(1, 34)
	for _, h := range []string{"a", "b", "c"} {
		r.hold("market-alerts:"+h, sid, t0)
	}
	r.snapshot(sid, t0+1_000, t0+2_000)
	e := r.evidence(t0 + 60_000)
	if e.Expected != 1 || e.Current != 1 || len(e.Outstanding) != 0 || e.LastSuccess == nil || *e.LastSuccess != t0+2_000 {
		t.Fatalf("%+v", e)
	}
}

func TestAMissingSnapshotAgesFromTheDemandStart(t *testing.T) {
	r := newMonitorRig(t)
	sid := r.market(1, 34)
	r.hold("market-alerts:a", sid, t0+100)
	r.hold("market-alerts:b", sid, t0+500)
	e := r.evidence(t0 + 60_000)
	if e.Expected != 1 || e.Current != 0 || e.Outstanding[mon.MarketMissing] != 1 || e.OldestDueSince == nil || *e.OldestDueSince != t0+100 || e.LastSuccess != nil {
		t.Fatalf("%+v", e)
	}
}

func TestASnapshotPastTwoRefreshIntervalsIsStaleAndAgesFromTheLastSuccess(t *testing.T) {
	r := newMonitorRig(t)
	sid := r.market(1, 34)
	r.hold("market-alerts:a", sid, t0)
	r.snapshot(sid, t0, t0+1_000)
	limit := 2 * r.refr
	// Exactly two intervals after the last confirmation it is still current; a millisecond more is stale.
	if e := r.evidence(t0 + 1_000 + clock.Millis(limit.Milliseconds())); e.Current != 1 {
		t.Fatalf("at the limit: %+v", e)
	}
	e := r.evidence(t0 + 1_000 + clock.Millis(limit.Milliseconds()) + 1)
	if e.Current != 0 || e.Outstanding[mon.MarketStale] != 1 || *e.OldestDueSince != t0+1_000 || *e.LastSuccess != t0+1_000 {
		t.Fatalf("%+v", e)
	}
}

func TestAConditionalRefreshKeepsTheMarketCurrent(t *testing.T) {
	// A 304 moves fetched_at, not observed_at; the market is current while it keeps being confirmed.
	r := newMonitorRig(t)
	sid := r.market(1, 34)
	r.hold("market-alerts:a", sid, t0)
	r.snapshot(sid, t0, t0+30*60_000)
	if e := r.evidence(t0 + 30*60_000 + 60_000); e.Current != 1 {
		t.Fatalf("%+v", e)
	}
}

func TestOneStalledMarketIsVisibleAmongHealthyOnes(t *testing.T) {
	r := newMonitorRig(t)
	for i := range 5 {
		sid := r.market(1, int64(100+i))
		r.hold("market-alerts:"+string(rune('a'+i)), sid, t0)
		fetched := t0 + 60_000
		if i == 3 {
			fetched = t0 - 3_600_000
		}
		r.snapshot(sid, fetched, fetched)
	}
	e := r.evidence(t0 + 120_000)
	if e.Expected != 5 || e.Current != 4 || e.Outstanding[mon.MarketStale] != 1 || *e.OldestDueSince != t0-3_600_000 {
		t.Fatalf("%+v", e)
	}
}

func TestDemandedReportsTheStoredBaselineRevision(t *testing.T) {
	r := newMonitorRig(t)
	sid := r.market(1, 34)
	r.hold("market-alerts:a", sid, t0)
	r.snapshot(sid, t0+10, t0+20)
	r.baseline(sid, 7, t0+700)
	r.baseline(sid, 30, t0+3000)
	// A baseline of a market nobody holds is not read.
	other := r.market(1, 35)
	r.baseline(other, 7, t0+5)
	got, err := r.mon.Demanded(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %+v", err, got)
	}
	d := got[0]
	if d.Snapshot == nil || d.Snapshot.ObservedAt != t0+10 || d.Snapshot.FetchedAt != t0+20 || d.Baselines[7] != t0+700 || d.Baselines[30] != t0+3000 || len(d.Baselines) != 2 {
		t.Fatalf("%+v", d)
	}
}

func TestTheEvidenceCarriesNoIdentifier(t *testing.T) {
	r := newMonitorRig(t)
	sid := r.market(1, 34)
	r.hold("market-alerts:secret-user-key", sid, t0)
	e := r.evidence(t0 + 1)
	if len(e.DueUnits) != 0 || len(e.Outcomes) != 0 || e.Crossings != nil {
		t.Fatalf("%+v", e)
	}
}
