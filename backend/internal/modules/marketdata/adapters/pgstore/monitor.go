package pgstore

import (
	"context"
	"errors"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	mon "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Work-verification evidence for market collection (ADR 0026): which markets have demand, whether
// each has a current snapshot, and how demand compares with holds. Each market counts once
// however many holders it has. Reads are batched aggregates; nothing here writes.
var (
	demandedMarkets = pg.Static("marketdata.monitor.demanded",
		`SELECT s.id, s.region_id, s.type_id, MIN(h.created_at), sn.observed_at, sn.fetched_at
FROM market_data_demand_holders h
JOIN market_data_subscriptions s ON s.id = h.subscription_id
LEFT JOIN market_data_snapshots sn ON sn.subscription_id = s.id
GROUP BY s.id, sn.observed_at, sn.fetched_at ORDER BY s.id`)
	demandedBaselines = pg.Static("marketdata.monitor.baselines",
		`SELECT subscription_id, window_days, computed_at FROM market_data_baselines
WHERE subscription_id IN (SELECT subscription_id FROM market_data_demand_holders)`)
	holderCounts = pg.Static("marketdata.monitor.holder_counts",
		`SELECT s.region_id, s.type_id, COUNT(*)
FROM market_data_demand_holders h
JOIN market_data_subscriptions s ON s.id = h.subscription_id
WHERE starts_with(h.holder, $1)
GROUP BY s.id ORDER BY s.id`)
)

// MonitorDB is what the monitor needs; *pg.Pool satisfies it.
type MonitorDB interface {
	InTx(ctx context.Context, opts pg.TxOptions, fn func(ctx context.Context, tx *pg.Tx) error) error
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
}

// Monitor reports the collection stage's evidence and the demand facts other stages read through
// the kernel ports (mon.MarketInputs, mon.DemandAudit).
type Monitor struct {
	db MonitorDB
	// staleAfter: a snapshot confirmed longer ago than this is outstanding (stale). The assessment
	// rules own the warn and fail ages; this only decides which markets are not current.
	staleAfter time.Duration
}

// NewMonitor returns the monitor over db (a *pg.Pool); a market is stale after two refresh
// intervals without confirmation.
func NewMonitor(db MonitorDB, ordersRefresh time.Duration) *Monitor {
	return &Monitor{db: db, staleAfter: 2 * ordersRefresh}
}

var (
	_ mon.StageProvider = (*Monitor)(nil)
	_ mon.MarketInputs  = (*Monitor)(nil)
	_ mon.DemandAudit   = (*Monitor)(nil)
)

func outOfRange() error { return errors.New("marketdata: a subscription row is out of range") }

func marketOf(region, typ int64) (market.Market, error) {
	if region < 0 || region > 1<<32-1 || typ < 0 || typ > 1<<32-1 {
		return market.Market{}, outOfRange()
	}
	return market.Market{Region: id.Region(region), Type: id.Type(typ)}, nil
}

// Demanded reads one row per held market (the holders table is the truth for demand), with its
// snapshot and baseline revisions, in one repeatable-read transaction so the markets and their
// baselines come from the same state.
func (m *Monitor) Demanded(ctx context.Context) ([]mon.DemandedMarket, error) {
	var out []mon.DemandedMarket
	err := m.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		type row struct {
			sid, region, typ, since int64
			observed, fetched       *int64
		}
		rows, err := tx.Query(ctx, demandedMarkets)
		if err != nil {
			return err
		}
		var got []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.sid, &r.region, &r.typ, &r.since, &r.observed, &r.fetched); err != nil {
				rows.Close()
				return err
			}
			got = append(got, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		brows, err := tx.Query(ctx, demandedBaselines)
		if err != nil {
			return err
		}
		windows := map[int64]map[uint32]clock.Millis{}
		for brows.Next() {
			var sid, window, computed int64
			if err := brows.Scan(&sid, &window, &computed); err != nil {
				brows.Close()
				return err
			}
			if window < 0 || window > 1<<32-1 {
				brows.Close()
				return outOfRange()
			}
			if windows[sid] == nil {
				windows[sid] = map[uint32]clock.Millis{}
			}
			windows[sid][uint32(window)] = clock.Millis(computed)
		}
		brows.Close()
		if err := brows.Err(); err != nil {
			return err
		}
		for _, r := range got {
			mk, err := marketOf(r.region, r.typ)
			if err != nil {
				return err
			}
			d := mon.DemandedMarket{Market: mk, DemandSince: clock.Millis(r.since), Baselines: windows[r.sid]}
			if d.Baselines == nil {
				d.Baselines = map[uint32]clock.Millis{}
			}
			if r.observed != nil && r.fetched != nil {
				d.Snapshot = &mon.SnapshotState{ObservedAt: clock.Millis(*r.observed), FetchedAt: clock.Millis(*r.fetched)}
			}
			out = append(out, d)
		}
		return nil
	})
	return out, err
}

// HolderCounts counts, per held market, the holders whose key starts with prefix.
func (m *Monitor) HolderCounts(ctx context.Context, prefix string) ([]mon.HolderCount, error) {
	rows, err := m.db.Query(ctx, holderCounts, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mon.HolderCount
	for rows.Next() {
		var region, typ, n int64
		if err := rows.Scan(&region, &typ, &n); err != nil {
			return nil, err
		}
		mk, err := marketOf(region, typ)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, outOfRange()
		}
		out = append(out, mon.HolderCount{Market: mk, Count: uint64(n)})
	}
	return out, rows.Err()
}

// Stage is the stage this monitor reports.
func (*Monitor) Stage() mon.Stage { return mon.Collection }

// Collect partitions the demanded markets into current, stale and missing at cutoff. A market is
// current when a complete fetch or a 304 confirmed it within the stale limit of cutoff
// (fetched_at, so a valid conditional refresh counts); a partial fetch stores nothing and so never
// counts.
func (m *Monitor) Collect(ctx context.Context, cutoff clock.Millis) (mon.StageEvidence, error) {
	demanded, err := m.Demanded(ctx)
	if err != nil {
		return mon.StageEvidence{}, err
	}
	return classify(demanded, cutoff, m.staleAfter), nil
}

func classify(demanded []mon.DemandedMarket, cutoff clock.Millis, staleAfter time.Duration) mon.StageEvidence {
	limit := staleAfter.Milliseconds()
	e := mon.StageEvidence{ObservedAt: cutoff, Expected: uint64(len(demanded)), Outstanding: map[mon.Reason]uint64{},
		Outcomes: map[mon.Outcome]uint64{}, DueUnits: map[uint64]clock.Millis{}}
	for _, d := range demanded {
		var reason mon.Reason
		var since clock.Millis
		due := false
		if d.Snapshot == nil {
			reason, since, due = mon.MarketMissing, d.DemandSince, true
		} else {
			if e.LastSuccess == nil || d.Snapshot.FetchedAt > *e.LastSuccess {
				at := d.Snapshot.FetchedAt
				e.LastSuccess = &at
			}
			if int64(cutoff)-int64(d.Snapshot.FetchedAt) > limit {
				reason, since, due = mon.MarketStale, d.Snapshot.FetchedAt, true
			}
		}
		if !due {
			e.Current++
			continue
		}
		e.Outstanding[reason]++
		if e.OldestDueSince == nil || since < *e.OldestDueSince {
			s := since
			e.OldestDueSince = &s
		}
	}
	return e
}
