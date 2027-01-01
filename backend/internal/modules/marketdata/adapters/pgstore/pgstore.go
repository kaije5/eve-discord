// Package pgstore is the PostgreSQL adapter of market data. It owns the market_data_* tables and
// the schedules that follow demand. Lock order everywhere: subscription creation, the holder key,
// the holder row, then subscription rows by ascending id; collection takes the subscription row
// first. No transaction spans a network call.
package pgstore

import (
	"context"
	"errors"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	regionExists = pg.Static("marketdata.catalog.region_exists",
		`SELECT EXISTS (SELECT 1 FROM market_data_regions WHERE region_id = $1)`)
	typeMarketable = pg.Static("marketdata.catalog.type_marketable",
		`SELECT EXISTS (SELECT 1 FROM market_data_types WHERE type_id = $1 AND marketable = 1)`)
	itemName   = pg.Static("marketdata.catalog.item_name", `SELECT name FROM market_data_types WHERE type_id = $1`)
	regionName = pg.Static("marketdata.catalog.region_name", `SELECT name FROM market_data_regions WHERE region_id = $1`)
	stationRow = pg.Static("marketdata.catalog.station", `SELECT name, region_id FROM market_data_stations WHERE station_id = $1`)

	lockCreationShared = pg.Static("marketdata.demand.lock_creation_shared",
		`SELECT pg_advisory_xact_lock_shared(hashtextextended('market-data:subscriptions', 0))`)
	lockCreationExclusive = pg.Static("marketdata.demand.lock_creation_exclusive",
		`SELECT pg_advisory_xact_lock(hashtextextended('market-data:subscriptions', 0))`)
	lockHolder = pg.Static("marketdata.demand.lock_holder",
		`SELECT pg_advisory_xact_lock(hashtextextended('market-data:holder:' || $1, 0))`)
	ensureSubscription = pg.Static("marketdata.subscriptions.ensure",
		`INSERT INTO market_data_subscriptions (region_id, type_id, demand, created_at)
VALUES ($1, $2, 0, $3) ON CONFLICT (region_id, type_id) DO NOTHING`)
	subscriptionID = pg.Static("marketdata.subscriptions.id_of_market",
		`SELECT id FROM market_data_subscriptions WHERE region_id = $1 AND type_id = $2`)
	lockSubscription = pg.Static("marketdata.subscriptions.lock",
		`SELECT id FROM market_data_subscriptions WHERE id = $1 FOR UPDATE`)
	lockSubscriptionForCollection = pg.Static("marketdata.subscriptions.lock_for_collection",
		`SELECT id FROM market_data_subscriptions WHERE id = $1 FOR NO KEY UPDATE`)
	subscriptionByID = pg.Static("marketdata.subscriptions.by_id",
		`SELECT region_id, type_id, demand FROM market_data_subscriptions WHERE id = $1`)
	allSubscriptions = pg.Static("marketdata.subscriptions.all_locked",
		`SELECT id, region_id, type_id, demand FROM market_data_subscriptions ORDER BY id FOR UPDATE`)
	recount = pg.Static("marketdata.subscriptions.recount",
		`UPDATE market_data_subscriptions SET demand =
(SELECT COUNT(*) FROM market_data_demand_holders WHERE subscription_id = $1)
WHERE id = $1 RETURNING demand`)
	holderSubscription = pg.Static("marketdata.holders.subscription_for_update",
		`SELECT subscription_id FROM market_data_demand_holders WHERE holder = $1 FOR UPDATE`)
	putHolder = pg.Static("marketdata.holders.put",
		`INSERT INTO market_data_demand_holders (holder, subscription_id, created_at) VALUES ($1, $2, $3)
ON CONFLICT (holder) DO UPDATE SET subscription_id = excluded.subscription_id`)
	removeHolder = pg.Static("marketdata.holders.remove",
		`DELETE FROM market_data_demand_holders WHERE holder = $1 RETURNING subscription_id`)
	holdersWithPrefix = pg.Static("marketdata.holders.with_prefix",
		`SELECT holder FROM market_data_demand_holders WHERE starts_with(holder, $1) ORDER BY holder COLLATE "C"`)

	snapshotHeadRow = pg.Static("marketdata.snapshots.head",
		`SELECT observed_at, etag, expires_at, page_etags FROM market_data_snapshots WHERE subscription_id = $1`)
	touchSnapshot = pg.Static("marketdata.snapshots.touch",
		`UPDATE market_data_snapshots SET fetched_at = $1, confirmed_at = GREATEST(COALESCE(confirmed_at, $1), $1),
expires_at = COALESCE($2, expires_at) WHERE subscription_id = $3`)
	upsertSnapshot = pg.Static("marketdata.snapshots.upsert",
		`INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, etag, expires_at, order_count, levels_stored, page_etags)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (subscription_id) DO UPDATE SET observed_at = excluded.observed_at, fetched_at = excluded.fetched_at,
confirmed_at = CASE WHEN excluded.observed_at = market_data_snapshots.observed_at
AND excluded.page_etags IS NOT DISTINCT FROM market_data_snapshots.page_etags THEN market_data_snapshots.confirmed_at END,
etag = excluded.etag, page_etags = excluded.page_etags, expires_at = excluded.expires_at, order_count = excluded.order_count,
levels_stored = excluded.levels_stored`)
	clearLocations = pg.Static("marketdata.snapshots.clear_locations",
		`DELETE FROM market_data_snapshot_locations WHERE subscription_id = $1`)
	clearLevels = pg.Static("marketdata.snapshots.clear_levels",
		`DELETE FROM market_data_snapshot_levels WHERE subscription_id = $1`)
	insertLocation = pg.Static("marketdata.snapshots.insert_location",
		`INSERT INTO market_data_snapshot_locations (subscription_id, location_id, best_sell, sell_volume, best_buy, buy_volume)
VALUES ($1, $2, $3, $4, $5, $6)`)
	setLocationFlags = pg.Static("marketdata.snapshots.set_location_flags",
		`UPDATE market_data_snapshot_locations SET asks_truncated = $1, bids_truncated = $2 WHERE subscription_id = $3 AND location_id = $4`)
	insertLevel = pg.Static("marketdata.snapshots.insert_level",
		`INSERT INTO market_data_snapshot_levels (subscription_id, location_id, side, rank, price, volume) VALUES ($1, $2, $3, $4, $5, $6)`)
	levelsHead = pg.Static("marketdata.snapshots.levels_head",
		`SELECT observed_at, COALESCE(confirmed_at, 0), levels_stored FROM market_data_snapshots WHERE subscription_id = $1`)
	locationFlags = pg.Static("marketdata.snapshots.location_flags",
		`SELECT asks_truncated, bids_truncated FROM market_data_snapshot_locations WHERE subscription_id = $1 AND location_id = $2`)
	readLevels = pg.Static("marketdata.snapshots.levels",
		`SELECT side, price, volume FROM market_data_snapshot_levels WHERE subscription_id = $1 AND location_id = $2 ORDER BY side COLLATE "C", rank`)
	subscriptionsOf = pg.Static("marketdata.subscriptions.ids_of_markets",
		`SELECT s.id, s.region_id, s.type_id
FROM unnest($1::bigint[], $2::bigint[]) AS k(region_id, type_id)
JOIN market_data_subscriptions s ON s.region_id = k.region_id AND s.type_id = k.type_id`)
	levelsHeads = pg.Static("marketdata.snapshots.levels_heads",
		`SELECT subscription_id, observed_at, COALESCE(confirmed_at, 0) FROM market_data_snapshots WHERE subscription_id = ANY($1) AND levels_stored = 1`)
	locationFlagsMany = pg.Static("marketdata.snapshots.location_flags_many",
		`SELECT f.subscription_id, f.location_id, f.asks_truncated, f.bids_truncated
FROM unnest($1::bigint[], $2::bigint[]) AS k(subscription_id, location_id)
JOIN market_data_snapshot_locations f ON f.subscription_id = k.subscription_id AND f.location_id = k.location_id`)
	readLevelsMany = pg.Static("marketdata.snapshots.levels_many",
		`SELECT l.subscription_id, l.location_id, l.side, l.price, l.volume
FROM unnest($1::bigint[], $2::bigint[]) AS k(subscription_id, location_id)
JOIN market_data_snapshot_levels l ON l.subscription_id = k.subscription_id AND l.location_id = k.location_id
ORDER BY l.subscription_id, l.location_id, l.side COLLATE "C", l.rank`)
	snapshotHeader = pg.Static("marketdata.snapshots.header",
		`SELECT observed_at, fetched_at, COALESCE(confirmed_at, 0) FROM market_data_snapshots WHERE subscription_id = $1`)
	snapshotLocations = pg.Static("marketdata.snapshots.locations",
		`SELECT location_id, best_sell, sell_volume, best_buy, buy_volume
FROM market_data_snapshot_locations WHERE subscription_id = $1 ORDER BY location_id`)

	historyState = pg.Static("marketdata.history.state",
		`SELECT etag, expires_at FROM market_data_history_state WHERE subscription_id = $1`)
	putHistoryState = pg.Static("marketdata.history.put_state",
		`INSERT INTO market_data_history_state (subscription_id, etag, expires_at, fetched_at) VALUES ($1, $2, $3, $4)
ON CONFLICT (subscription_id) DO UPDATE SET etag = COALESCE(excluded.etag, market_data_history_state.etag),
expires_at = COALESCE(excluded.expires_at, market_data_history_state.expires_at), fetched_at = excluded.fetched_at`)
	upsertDay = pg.Static("marketdata.history.upsert_day",
		`INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (subscription_id, day) DO UPDATE SET average = excluded.average, volume = excluded.volume, order_count = excluded.order_count`)
	daysFrom = pg.Static("marketdata.history.days_from",
		`SELECT day, average, volume, order_count FROM market_data_history WHERE subscription_id = $1 AND day >= $2 ORDER BY day`)
	clearBaselines = pg.Static("marketdata.baselines.clear", `DELETE FROM market_data_baselines WHERE subscription_id = $1`)
	insertBaseline = pg.Static("marketdata.baselines.insert",
		`INSERT INTO market_data_baselines (subscription_id, window_days, average, days_used, total_volume, computed_at)
VALUES ($1, $2, $3, $4, $5, $6)`)
	daysFromMany = pg.Static("marketdata.history.days_from_many",
		`SELECT subscription_id, day, average, volume, order_count FROM market_data_history WHERE subscription_id = ANY($1) AND day >= $2 ORDER BY subscription_id, day`)
	baselineRevisions = pg.Static("marketdata.baselines.revisions",
		`SELECT subscription_id, computed_at FROM market_data_baselines WHERE subscription_id = ANY($1) AND window_days = $2`)
	baselineRevision = pg.Static("marketdata.baselines.revision",
		`SELECT computed_at FROM market_data_baselines WHERE subscription_id = $1 AND window_days = $2`)
)

// Store implements the market-data ports over PostgreSQL.
type Store struct {
	db      *pg.Pool
	planner application.Planner
}

// New returns a store. The planner decides the schedules that follow demand.
func New(db *pg.Pool, planner application.Planner) *Store { return &Store{db: db, planner: planner} }

var (
	_ application.Subscriptions = (*Store)(nil)
	_ application.OrderStore    = (*Store)(nil)
	_ application.HistoryStore  = (*Store)(nil)
	_ application.ReadStore     = (*Store)(nil)
)

// infra classifies a database failure for the job system: nothing about it says retrying is
// pointless, so it is transient. A classified fault and a cancelled context stay what they are.
func infra(op string, err error) error {
	if err == nil {
		return nil
	}
	var f *fault.Error
	if errors.As(err, &f) || fault.IsCancellation(err) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "market data store: "+op+" failed", err)
}

func corrupt(what string) error {
	return fault.New(fault.PermanentInfra, "market data store: a stored "+what+" is out of range")
}

func mkt(region, typ int64) (market.Market, error) {
	if region < 0 || region > 0xFFFFFFFF || typ < 0 || typ > 0xFFFFFFFF {
		return market.Market{}, corrupt("market")
	}
	return market.Market{Region: id.Region(region), Type: id.Type(typ)}, nil
}

func millisOrNil(m clock.Millis) *int64 {
	if m == 0 {
		return nil
	}
	v := int64(m)
	return &v
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func priceOrNil(p *money.Price) *int64 {
	if p == nil {
		return nil
	}
	v := p.Hundredths()
	return &v
}

func clampInt64(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}

// ---- demand

// lockRows locks subscription rows in ascending id order, one statement each.
func lockRows(ctx context.Context, tx *pg.Tx, ids ...int64) error {
	sorted := append([]int64(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	for i, v := range sorted {
		if i > 0 && v == sorted[i-1] {
			continue
		}
		if err := tx.QueryRow(ctx, lockSubscription, v).Scan(new(int64)); err != nil && !errors.Is(err, pg.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s *Store) scheduleSpec(sp application.ScheduleSpec, now clock.Millis) (jobstore.ScheduleSpec, error) {
	q, ok := jobs.QueueByName(sp.Queue)
	if !ok {
		return jobstore.ScheduleSpec{}, fault.New(fault.Configuration, "schedule names an unknown queue")
	}
	return jobstore.ScheduleSpec{Key: sp.Key, Queue: q, JobType: sp.JobType, SchemaVersion: sp.SchemaVersion,
		Payload: sp.Payload, Interval: sp.Interval, FirstRunAt: now}, nil
}

func (s *Store) holdIn(ctx context.Context, tx *pg.Tx, holder string, m market.Market, now clock.Millis) (int64, error) {
	var ok bool
	if err := tx.QueryRow(ctx, regionExists, int64(m.Region)).Scan(&ok); err != nil {
		return 0, err
	}
	if !ok {
		return 0, fault.New(fault.Validation, "unknown region")
	}
	if err := tx.QueryRow(ctx, typeMarketable, int64(m.Type)).Scan(&ok); err != nil {
		return 0, err
	}
	if !ok {
		return 0, fault.New(fault.Validation, "item cannot be traded on the market")
	}
	if _, err := tx.Exec(ctx, lockCreationShared); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, lockHolder, holder); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, ensureSubscription, int64(m.Region), int64(m.Type), int64(now)); err != nil {
		return 0, err
	}
	var sub int64
	if err := tx.QueryRow(ctx, subscriptionID, int64(m.Region), int64(m.Type)).Scan(&sub); err != nil {
		return 0, err
	}
	// The holder row, then subscription rows by ascending id. The recount below is only correct
	// while no other writer of these holders runs.
	moved := int64(-1)
	var prev int64
	switch err := tx.QueryRow(ctx, holderSubscription, holder).Scan(&prev); {
	case err == nil:
		if prev != sub {
			moved = prev
		}
	case !errors.Is(err, pg.ErrNoRows):
		return 0, err
	}
	lock := []int64{sub}
	if moved >= 0 {
		lock = append(lock, moved)
	}
	if err := lockRows(ctx, tx, lock...); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, putHolder, holder, sub, int64(now)); err != nil {
		return 0, err
	}
	if err := tx.QueryRow(ctx, recount, sub).Scan(new(int64)); err != nil {
		return 0, err
	}
	for _, sp := range s.planner.Specs(application.SubscriptionID(sub), m) {
		spec, err := s.scheduleSpec(sp, now)
		if err != nil {
			return 0, err
		}
		if _, err := jobstore.InsertScheduleIfAbsent(ctx, tx, spec, now); err != nil {
			return 0, err
		}
	}
	if moved >= 0 {
		if err := afterLoss(ctx, tx, moved); err != nil {
			return 0, err
		}
	}
	return sub, nil
}

// afterLoss recounts a subscription that lost a holder and removes its schedules at zero demand.
// Stored snapshots stay until retention.
func afterLoss(ctx context.Context, tx *pg.Tx, sub int64) error {
	if err := lockRows(ctx, tx, sub); err != nil {
		return err
	}
	var demand int64
	if err := tx.QueryRow(ctx, recount, sub).Scan(&demand); err != nil {
		return err
	}
	if demand > 0 {
		return nil
	}
	var region, typ, d int64
	if err := tx.QueryRow(ctx, subscriptionByID, sub).Scan(&region, &typ, &d); err != nil {
		return err
	}
	m, err := mkt(region, typ)
	if err != nil {
		return err
	}
	for _, key := range []string{application.OrdersKey(m), application.HistoryKey(m)} {
		if err := jobstore.RemoveSchedule(ctx, tx, key); err != nil {
			return err
		}
	}
	return nil
}

// Hold implements application.Subscriptions.
func (s *Store) Hold(ctx context.Context, holder string, m market.Market, now clock.Millis) (application.SubscriptionID, error) {
	var sub int64
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) (err error) {
		sub, err = s.holdIn(ctx, tx, holder, m, now)
		return err
	})
	return application.SubscriptionID(sub), infra("hold", err)
}

func releaseIn(ctx context.Context, tx *pg.Tx, holder string) error {
	if _, err := tx.Exec(ctx, lockHolder, holder); err != nil {
		return err
	}
	var sub int64
	switch err := tx.QueryRow(ctx, removeHolder, holder).Scan(&sub); {
	case errors.Is(err, pg.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return afterLoss(ctx, tx, sub)
}

// Release implements application.Subscriptions.
func (s *Store) Release(ctx context.Context, holder string, _ clock.Millis) error {
	return infra("release", s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		return releaseIn(ctx, tx, holder)
	}))
}

func holdersOf(ctx context.Context, tx *pg.Tx, prefix string) ([]string, error) {
	rows, err := tx.Query(ctx, holdersWithPrefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ReplaceHolds implements application.Subscriptions. holdIn checks that the region and item are
// valid before it writes anything, so a hold that fails validation leaves nothing behind and the
// holder's previous hold is released.
func (s *Store) ReplaceHolds(ctx context.Context, prefix string, holds []market.Hold, now clock.Millis) ([]string, error) {
	var skipped []string
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		skipped = nil
		wanted := map[string]bool{}
		for _, h := range holds {
			wanted[h.Holder] = true
		}
		current, err := holdersOf(ctx, tx, prefix)
		if err != nil {
			return err
		}
		for _, h := range current {
			if !wanted[h] {
				if err := releaseIn(ctx, tx, h); err != nil {
					return err
				}
			}
		}
		for _, h := range holds {
			_, err := s.holdIn(ctx, tx, h.Holder, h.Market, now)
			var f *fault.Error
			if errors.As(err, &f) && f.Category == fault.Validation {
				if err := releaseIn(ctx, tx, h.Holder); err != nil {
					return err
				}
				skipped = append(skipped, h.Holder)
				continue
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return skipped, infra("replace holds", err)
}

// Reconcile implements application.Subscriptions.
func (s *Store) Reconcile(ctx context.Context, now clock.Millis) (application.ReconcileReport, error) {
	var rep application.ReconcileReport
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		rep = application.ReconcileReport{}
		if _, err := tx.Exec(ctx, lockCreationExclusive); err != nil {
			return err
		}
		type sub struct {
			id     int64
			m      market.Market
			demand int64
		}
		rows, err := tx.Query(ctx, allSubscriptions)
		if err != nil {
			return err
		}
		var subs []sub
		for rows.Next() {
			var v sub
			var region, typ int64
			if err := rows.Scan(&v.id, &region, &typ, &v.demand); err != nil {
				rows.Close()
				return err
			}
			if v.m, err = mkt(region, typ); err != nil {
				rows.Close()
				return err
			}
			subs = append(subs, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		wanted := map[string]bool{}
		for _, v := range subs {
			if v.demand <= 0 {
				continue
			}
			for _, sp := range s.planner.Specs(application.SubscriptionID(v.id), v.m) {
				wanted[sp.Key] = true
				spec, err := s.scheduleSpec(sp, now)
				if err != nil {
					return err
				}
				added, err := jobstore.InsertScheduleIfAbsent(ctx, tx, spec, now)
				if err != nil {
					return err
				}
				if added {
					rep.Created++
				} else if err := jobstore.SetScheduleInterval(ctx, tx, sp.Key, sp.Interval, now); err != nil {
					return err
				}
			}
		}
		for _, prefix := range []string{application.OrdersPrefix, application.HistoryPrefix} {
			keys, err := jobstore.ScheduleKeysWithPrefix(ctx, tx, prefix)
			if err != nil {
				return err
			}
			for _, k := range keys {
				if !wanted[k] {
					if err := jobstore.RemoveSchedule(ctx, tx, k); err != nil {
						return err
					}
					rep.Removed++
				}
			}
		}
		return nil
	})
	return rep, infra("reconcile", err)
}

// ---- collection

// Subscription implements application.SubscriptionReader.
func (s *Store) Subscription(ctx context.Context, sid application.SubscriptionID) (market.Market, int64, bool, error) {
	var region, typ, demand int64
	switch err := s.db.QueryRow(ctx, subscriptionByID, int64(sid)).Scan(&region, &typ, &demand); {
	case errors.Is(err, pg.ErrNoRows):
		return market.Market{}, 0, false, nil
	case err != nil:
		return market.Market{}, 0, false, infra("subscription", err)
	}
	m, err := mkt(region, typ)
	return m, demand, err == nil, err
}

type queryRower interface {
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

func headOf(ctx context.Context, q queryRower, sid int64) (*application.SnapshotHead, error) {
	var observed int64
	var etag *string
	var expires *int64
	var pageETags []string
	switch err := q.QueryRow(ctx, snapshotHeadRow, sid).Scan(&observed, &etag, &expires, &pageETags); {
	case errors.Is(err, pg.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	}
	h := &application.SnapshotHead{ObservedAt: clock.Millis(observed), PageETags: pageETags}
	if etag != nil {
		h.ETag = *etag
	}
	if expires != nil {
		h.Expires = clock.Millis(*expires)
	}
	return h, nil
}

// SnapshotHead implements application.OrderStore.
func (s *Store) SnapshotHead(ctx context.Context, sid application.SubscriptionID) (*application.SnapshotHead, error) {
	h, err := headOf(ctx, s.db, int64(sid))
	return h, infra("snapshot head", err)
}

// TouchSnapshot implements application.OrderStore.
func (s *Store) TouchSnapshot(ctx context.Context, sid application.SubscriptionID, fetchedAt, expires clock.Millis) error {
	_, err := s.db.Exec(ctx, touchSnapshot, int64(fetchedAt), millisOrNil(expires), int64(sid))
	return infra("touch snapshot", err)
}

// StoreSnapshot implements application.OrderStore.
func (s *Store) StoreSnapshot(ctx context.Context, sid application.SubscriptionID, snap application.NewSnapshot, rows []domain.LocationBest, ev *application.Event) (bool, error) {
	stored := false
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		stored = false
		if err := tx.QueryRow(ctx, lockSubscriptionForCollection, int64(sid)).Scan(new(int64)); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return nil // the subscription is gone: nothing to store
			}
			return err
		}
		head, err := headOf(ctx, tx, int64(sid))
		if err != nil {
			return err
		}
		if head != nil && head.ObservedAt > snap.ObservedAt {
			return nil
		}
		if _, err := tx.Exec(ctx, upsertSnapshot, int64(sid), int64(snap.ObservedAt), int64(snap.FetchedAt), nilIfEmpty(snap.ETag),
			millisOrNil(snap.Expires), int64(snap.OrderCount), levelsStored(snap.WithLevels), pageETagsOrNil(snap.PageETags)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, clearLocations, int64(sid)); err != nil {
			return err
		}
		// levels_stored says whether the ladders belong to this snapshot, so a reader never mistakes
		// missing levels for an empty book.
		if _, err := tx.Exec(ctx, clearLevels, int64(sid)); err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := tx.Exec(ctx, insertLocation, int64(sid), clampInt64(r.LocationID), priceOrNil(r.BestSell),
				clampInt64(r.SellVolume), priceOrNil(r.BestBuy), clampInt64(r.BuyVolume)); err != nil {
				return err
			}
		}
		if err := storeLadders(ctx, tx, int64(sid), snap.Ladders); err != nil {
			return err
		}
		if err := enqueue(ctx, tx, ev, snap.FetchedAt); err != nil {
			return err
		}
		stored = true
		return nil
	})
	return stored, infra("store snapshot", err)
}

// pageETagsOrNil stores no validators as NULL, so a snapshot written before they were kept and one
// written without them read alike: nothing to confirm against.
func pageETagsOrNil(etags []string) any {
	if len(etags) == 0 {
		return nil
	}
	return etags
}

func levelsStored(with bool) int64 {
	if with {
		return 1
	}
	return 0
}

// storeLadders writes the levels and the truncation flags of each ladder; the location rows exist.
func storeLadders(ctx context.Context, tx *pg.Tx, sid int64, ladders []domain.LocationLadder) error {
	for _, l := range ladders {
		loc := clampInt64(l.LocationID)
		if _, err := tx.Exec(ctx, setLocationFlags, flag(l.AsksTruncated), flag(l.BidsTruncated), sid, loc); err != nil {
			return err
		}
		for _, side := range []struct {
			name   string
			levels []domain.Level
		}{{"ask", l.Asks}, {"bid", l.Bids}} {
			for rank, lv := range side.levels {
				if _, err := tx.Exec(ctx, insertLevel, sid, loc, side.name, int64(rank), lv.Price.Hundredths(), clampInt64(lv.Volume)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func enqueue(ctx context.Context, tx *pg.Tx, ev *application.Event, now clock.Millis) error {
	if ev == nil {
		return nil
	}
	q, ok := jobs.QueueByName(ev.Queue)
	if !ok {
		return fault.New(fault.Configuration, "event names an unknown queue")
	}
	_, err := jobstore.Enqueue(ctx, tx, ev.Type, q, ev.Envelope, now, now)
	return err
}

// HistoryHead implements application.HistoryStore.
func (s *Store) HistoryHead(ctx context.Context, sid application.SubscriptionID) (string, clock.Millis, error) {
	var etag *string
	var expires *int64
	switch err := s.db.QueryRow(ctx, historyState, int64(sid)).Scan(&etag, &expires); {
	case errors.Is(err, pg.ErrNoRows):
		return "", 0, nil
	case err != nil:
		return "", 0, infra("history head", err)
	}
	var e string
	var x clock.Millis
	if etag != nil {
		e = *etag
	}
	if expires != nil {
		x = clock.Millis(*expires)
	}
	return e, x, nil
}

func loadDays(ctx context.Context, tx *pg.Tx, sid, first int64) ([]domain.HistoryDay, error) {
	rows, err := tx.Query(ctx, daysFrom, sid, first)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.HistoryDay
	for rows.Next() {
		var day, avg, vol, orders int64
		if err := rows.Scan(&day, &avg, &vol, &orders); err != nil {
			return nil, err
		}
		p, err := money.NewPrice(avg)
		if err != nil || vol < 0 || day < -1<<31 || day > 1<<31-1 {
			continue // a damaged day is not evidence: it is left out, never guessed
		}
		out = append(out, domain.HistoryDay{Day: domain.UnixDay(day), Average: p, Volume: uint64(vol),
			OrderCount: uint32(max(min(orders, 1<<32-1), 0))})
	}
	return out, rows.Err()
}

// RecordHistory implements application.HistoryStore.
func (s *Store) RecordHistory(ctx context.Context, sid application.SubscriptionID, u application.HistoryUpdate) error {
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.QueryRow(ctx, lockSubscriptionForCollection, int64(sid)).Scan(new(int64)); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return nil
			}
			return err
		}
		for _, d := range u.Days {
			if _, err := tx.Exec(ctx, upsertDay, int64(sid), int64(d.Day), d.Average.Hundredths(), clampInt64(d.Volume), int64(d.OrderCount)); err != nil {
				return err
			}
		}
		stored, err := loadDays(ctx, tx, int64(sid), int64(u.LoadFrom))
		if err != nil {
			return err
		}
		baselines, ev := u.Recompute(stored)
		if _, err := tx.Exec(ctx, clearBaselines, int64(sid)); err != nil {
			return err
		}
		for _, b := range baselines {
			if _, err := tx.Exec(ctx, insertBaseline, int64(sid), int64(b.WindowDays), b.Average.Hundredths(), int64(b.DaysUsed),
				clampInt64(b.TotalVolume), int64(u.FetchedAt)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, putHistoryState, int64(sid), nilIfEmpty(u.ETag), millisOrNil(u.Expires), int64(u.FetchedAt)); err != nil {
			return err
		}
		// The scheduler already moved the next run by one interval; ESI says when the data
		// changes, so align the next run with Expires when that is later than now.
		if u.Expires > u.FetchedAt {
			if err := jobstore.AdvanceSchedule(ctx, tx, u.ScheduleKey, u.Expires); err != nil {
				return err
			}
		}
		return enqueue(ctx, tx, ev, u.FetchedAt)
	})
	return infra("record history", err)
}

// ---- reads

func (s *Store) readTx(ctx context.Context, fn func(ctx context.Context, tx *pg.Tx) error) error {
	return s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true}, fn)
}

// Snapshot implements application.ReadStore: header and rows from one consistent read.
func (s *Store) Snapshot(ctx context.Context, m market.Market) (*application.StoredSnapshot, error) {
	var out *application.StoredSnapshot
	err := s.readTx(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		var sid int64
		switch err := tx.QueryRow(ctx, subscriptionID, int64(m.Region), int64(m.Type)).Scan(&sid); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var observed, fetched, confirmed int64
		switch err := tx.QueryRow(ctx, snapshotHeader, sid).Scan(&observed, &fetched, &confirmed); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		rows, err := tx.Query(ctx, snapshotLocations, sid)
		if err != nil {
			return err
		}
		defer rows.Close()
		snap := &application.StoredSnapshot{ObservedAt: clock.Millis(observed), FetchedAt: clock.Millis(fetched), ConfirmedAt: clock.Millis(confirmed)}
		for rows.Next() {
			var loc, sellVol, buyVol int64
			var sell, buy *int64
			if err := rows.Scan(&loc, &sell, &sellVol, &buy, &buyVol); err != nil {
				return err
			}
			row := domain.LocationBest{LocationID: uint64(max(loc, 0)), SellVolume: uint64(max(sellVol, 0)), BuyVolume: uint64(max(buyVol, 0))}
			for _, side := range []struct {
				raw *int64
				dst **money.Price
			}{{sell, &row.BestSell}, {buy, &row.BestBuy}} {
				if side.raw == nil {
					continue
				}
				p, err := money.NewPrice(*side.raw)
				if err != nil {
					return corrupt("price")
				}
				*side.dst = &p
			}
			snap.Locations = append(snap.Locations, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out = snap
		return nil
	})
	return out, infra("snapshot", err)
}

// Levels implements application.DepthStore: the head, the flags and the levels of one location from
// one consistent read.
func (s *Store) Levels(ctx context.Context, m market.Market, location uint64) (*application.StoredLevels, error) {
	var out *application.StoredLevels
	err := s.readTx(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		var sid int64
		switch err := tx.QueryRow(ctx, subscriptionID, int64(m.Region), int64(m.Type)).Scan(&sid); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var observed, confirmed, stored int64
		switch err := tx.QueryRow(ctx, levelsHead, sid).Scan(&observed, &confirmed, &stored); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		// A snapshot written before ladders were kept has none: it is not an empty book.
		if stored != 1 {
			return nil
		}
		lv := &application.StoredLevels{ObservedAt: clock.Millis(observed), ConfirmedAt: clock.Millis(confirmed)}
		var asksCut, bidsCut int64
		switch err := tx.QueryRow(ctx, locationFlags, sid, clampInt64(location)).Scan(&asksCut, &bidsCut); {
		case errors.Is(err, pg.ErrNoRows):
		case err != nil:
			return err
		default:
			lv.AsksTruncated, lv.BidsTruncated = asksCut == 1, bidsCut == 1
		}
		rows, err := tx.Query(ctx, readLevels, sid, clampInt64(location))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var side string
			var price, volume int64
			if err := rows.Scan(&side, &price, &volume); err != nil {
				return err
			}
			p, err := money.NewPrice(price)
			if err != nil {
				return corrupt("price")
			}
			level := domain.Level{Price: p, Volume: uint64(max(volume, 0))}
			if side == "ask" {
				lv.Asks = append(lv.Asks, level)
			} else {
				lv.Bids = append(lv.Bids, level)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out = lv
		return nil
	})
	return out, infra("levels", err)
}

// LevelsMany implements application.DepthStore: Levels for many keys in one consistent read of four
// statements, however many keys there are. A key without stored levels is absent from the result.
func (s *Store) LevelsMany(ctx context.Context, keys []application.LevelKey) (map[application.LevelKey]*application.StoredLevels, error) {
	out := map[application.LevelKey]*application.StoredLevels{}
	if len(keys) == 0 {
		return out, nil
	}
	err := s.readTx(ctx, func(ctx context.Context, tx *pg.Tx) error {
		clear(out)
		regions, types := distinctMarkets(keys)
		sids, err := subscriptionsByMarket(ctx, tx, regions, types)
		if err != nil {
			return err
		}
		if len(sids) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(sids))
		for _, sid := range sids {
			ids = append(ids, sid)
		}
		type head struct{ observed, confirmed clock.Millis }
		heads := map[int64]head{}
		rows, err := tx.Query(ctx, levelsHeads, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sid, observed, confirmed int64
			if err := rows.Scan(&sid, &observed, &confirmed); err != nil {
				rows.Close()
				return err
			}
			heads[sid] = head{clock.Millis(observed), clock.Millis(confirmed)}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		type slot struct {
			sid, loc int64
		}
		wanted := map[slot]application.LevelKey{}
		var sidCol, locCol []int64
		for _, k := range keys {
			sid, ok := sids[k.Market]
			if _, has := heads[sid]; !ok || !has {
				continue
			}
			sl := slot{sid, clampInt64(k.Location)}
			if _, dup := wanted[sl]; dup {
				continue
			}
			wanted[sl] = k
			sidCol, locCol = append(sidCol, sl.sid), append(locCol, sl.loc)
		}
		if len(wanted) == 0 {
			return nil
		}
		// A location with a stored snapshot but no ladder is an empty book, not a missing market.
		for sl, k := range wanted {
			h := heads[sl.sid]
			out[k] = &application.StoredLevels{ObservedAt: h.observed, ConfirmedAt: h.confirmed}
		}
		flags, err := tx.Query(ctx, locationFlagsMany, sidCol, locCol)
		if err != nil {
			return err
		}
		for flags.Next() {
			var sid, loc, asksCut, bidsCut int64
			if err := flags.Scan(&sid, &loc, &asksCut, &bidsCut); err != nil {
				flags.Close()
				return err
			}
			lv := out[wanted[slot{sid, loc}]]
			lv.AsksTruncated, lv.BidsTruncated = asksCut == 1, bidsCut == 1
		}
		flags.Close()
		if err := flags.Err(); err != nil {
			return err
		}
		levels, err := tx.Query(ctx, readLevelsMany, sidCol, locCol)
		if err != nil {
			return err
		}
		defer levels.Close()
		for levels.Next() {
			var sid, loc, price, volume int64
			var side string
			if err := levels.Scan(&sid, &loc, &side, &price, &volume); err != nil {
				return err
			}
			p, err := money.NewPrice(price)
			if err != nil {
				return corrupt("price")
			}
			level := domain.Level{Price: p, Volume: uint64(max(volume, 0))}
			lv := out[wanted[slot{sid, loc}]]
			if side == "ask" {
				lv.Asks = append(lv.Asks, level)
			} else {
				lv.Bids = append(lv.Bids, level)
			}
		}
		return levels.Err()
	})
	if err != nil {
		return nil, infra("levels", err)
	}
	return out, nil
}

// distinctMarkets splits the markets of keys into two parallel columns without repeats.
func distinctMarkets(keys []application.LevelKey) (regions, types []int64) {
	seen := map[market.Market]struct{}{}
	for _, k := range keys {
		if _, dup := seen[k.Market]; dup {
			continue
		}
		seen[k.Market] = struct{}{}
		regions, types = append(regions, int64(k.Market.Region)), append(types, int64(k.Market.Type))
	}
	return regions, types
}

// subscriptionsByMarket finds the subscription of every market that has one.
func subscriptionsByMarket(ctx context.Context, tx *pg.Tx, regions, types []int64) (map[market.Market]int64, error) {
	rows, err := tx.Query(ctx, subscriptionsOf, regions, types)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[market.Market]int64{}
	for rows.Next() {
		var sid, region, typ int64
		if err := rows.Scan(&sid, &region, &typ); err != nil {
			return nil, err
		}
		out[market.Market{Region: id.Region(region), Type: id.Type(typ)}] = sid
	}
	return out, rows.Err()
}

// HistoryMany implements application.ReadStore: History for many markets in one consistent read.
func (s *Store) HistoryMany(ctx context.Context, ms []market.Market, first domain.UnixDay, window uint32) (map[market.Market]application.StoredHistory, error) {
	out := map[market.Market]application.StoredHistory{}
	if len(ms) == 0 {
		return out, nil
	}
	keys := make([]application.LevelKey, 0, len(ms))
	for _, m := range ms {
		keys = append(keys, application.LevelKey{Market: m})
	}
	err := s.readTx(ctx, func(ctx context.Context, tx *pg.Tx) error {
		clear(out)
		regions, types := distinctMarkets(keys)
		sids, err := subscriptionsByMarket(ctx, tx, regions, types)
		if err != nil {
			return err
		}
		if len(sids) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(sids))
		marketOf := make(map[int64]market.Market, len(sids))
		for m, sid := range sids {
			ids = append(ids, sid)
			marketOf[sid] = m
			out[m] = application.StoredHistory{}
		}
		days, err := tx.Query(ctx, daysFromMany, ids, int64(first))
		if err != nil {
			return err
		}
		for days.Next() {
			var sid, day, avg, vol, orders int64
			if err := days.Scan(&sid, &day, &avg, &vol, &orders); err != nil {
				days.Close()
				return err
			}
			p, err := money.NewPrice(avg)
			if err != nil || vol < 0 || day < -1<<31 || day > 1<<31-1 {
				continue // a damaged day is not evidence: it is left out, never guessed
			}
			h := out[marketOf[sid]]
			h.Days = append(h.Days, domain.HistoryDay{Day: domain.UnixDay(day), Average: p, Volume: uint64(vol),
				OrderCount: uint32(max(min(orders, 1<<32-1), 0))})
			out[marketOf[sid]] = h
		}
		days.Close()
		if err := days.Err(); err != nil {
			return err
		}
		revs, err := tx.Query(ctx, baselineRevisions, ids, int64(window))
		if err != nil {
			return err
		}
		defer revs.Close()
		for revs.Next() {
			var sid, rev int64
			if err := revs.Scan(&sid, &rev); err != nil {
				return err
			}
			h := out[marketOf[sid]]
			h.Revision = clock.Millis(rev)
			out[marketOf[sid]] = h
		}
		return revs.Err()
	})
	if err != nil {
		return nil, infra("history", err)
	}
	return out, nil
}

// History implements application.ReadStore.
func (s *Store) History(ctx context.Context, m market.Market, first domain.UnixDay, window uint32) ([]domain.HistoryDay, clock.Millis, error) {
	var days []domain.HistoryDay
	var revision clock.Millis
	err := s.readTx(ctx, func(ctx context.Context, tx *pg.Tx) error {
		days, revision = nil, 0
		var sid int64
		switch err := tx.QueryRow(ctx, subscriptionID, int64(m.Region), int64(m.Type)).Scan(&sid); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var err error
		if days, err = loadDays(ctx, tx, sid, int64(first)); err != nil {
			return err
		}
		var rev int64
		switch err := tx.QueryRow(ctx, baselineRevision, sid, int64(window)).Scan(&rev); {
		case errors.Is(err, pg.ErrNoRows):
		case err != nil:
			return err
		default:
			revision = clock.Millis(rev)
		}
		return nil
	})
	return days, revision, infra("history", err)
}

// ---- names (messages)

// ItemName is the catalog name of an item type.
func (s *Store) ItemName(ctx context.Context, t id.Type) (string, bool, error) {
	return s.name(ctx, itemName, int64(t))
}

// RegionName is the catalog name of a region.
func (s *Store) RegionName(ctx context.Context, r id.Region) (string, bool, error) {
	return s.name(ctx, regionName, int64(r))
}

func (s *Store) name(ctx context.Context, st pg.Stmt, key int64) (string, bool, error) {
	var n string
	switch err := s.db.QueryRow(ctx, st, key).Scan(&n); {
	case errors.Is(err, pg.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, infra("name", err)
	}
	return n, true, nil
}

// Station is the name of an NPC station and the region it is in.
func (s *Store) Station(ctx context.Context, stationID uint64) (name string, region id.Region, found bool, err error) {
	var r int64
	switch e := s.db.QueryRow(ctx, stationRow, clampInt64(stationID)).Scan(&name, &r); {
	case errors.Is(e, pg.ErrNoRows):
		return "", 0, false, nil
	case e != nil:
		return "", 0, false, infra("station", e)
	}
	if r < 0 || r > 0xFFFFFFFF {
		return "", 0, false, corrupt("region")
	}
	return name, id.Region(r), true, nil
}
