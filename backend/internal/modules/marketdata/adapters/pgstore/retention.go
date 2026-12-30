package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const msPerDay = 86_400_000

var (
	expiredSnapshots = pg.Static("marketdata.retention.expired_snapshots",
		`SELECT s.id FROM market_data_subscriptions s
JOIN market_data_snapshots sn ON sn.subscription_id = s.id
WHERE s.demand = 0 AND sn.fetched_at < $1 ORDER BY s.id LIMIT $2
FOR UPDATE OF s SKIP LOCKED`)
	removeSnapshotLocations = pg.Static("marketdata.retention.remove_snapshot_locations",
		`DELETE FROM market_data_snapshot_locations WHERE subscription_id = $1`)
	removeSnapshot = pg.Static("marketdata.retention.remove_snapshot",
		`DELETE FROM market_data_snapshots WHERE subscription_id = $1`)
	removeHistory = pg.Static("marketdata.retention.remove_history",
		`DELETE FROM market_data_history WHERE (subscription_id, day) IN
(SELECT subscription_id, day FROM market_data_history WHERE day < $1
ORDER BY subscription_id, day LIMIT $2)`)
)

// Prune removes up to budget expired snapshots and budget expired history rows in one short
// transaction, so a large backlog is worked off over several calls and never blocks collection or
// evaluation for long. Call it until the report is empty or the caller's own budget ends.
//
//   - A snapshot is expired when its market has no demand and was fetched before
//     now - SnapshotDays. The subscription row is locked (skipping locked rows), the same lock a
//     holder takes first, so a market that gains a holder meanwhile is skipped, never pruned. A
//     market whose snapshot was removed is simply fetched again by the next collection.
//   - A history row is expired when its day is before today - max(HistoryDays, BaselineFloorDays).
//     Stored baselines and history validators are left alone: they describe windows the retained
//     days still cover.
func (s *Store) Prune(ctx context.Context, now clock.Millis, p application.RetentionPolicy, budget int) (application.PruneReport, error) {
	snapshotCutoff := int64(now) - int64(p.SnapshotDays)*msPerDay
	keep := int64(max(p.HistoryDays, p.BaselineFloorDays))
	firstKeptDay := int64(domain.DayContaining(now)) - keep
	var report application.PruneReport
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		report = application.PruneReport{} // the body runs again after a retryable abort
		rows, err := tx.Query(ctx, expiredSnapshots, snapshotCutoff, int64(budget))
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.Exec(ctx, removeSnapshotLocations, id); err != nil {
				return err
			}
			n, err := tx.Exec(ctx, removeSnapshot, id)
			if err != nil {
				return err
			}
			report.Snapshots += n
		}
		report.HistoryRows, err = tx.Exec(ctx, removeHistory, firstKeptDay, int64(budget))
		return err
	})
	if err != nil {
		return application.PruneReport{}, err
	}
	return report, nil
}
