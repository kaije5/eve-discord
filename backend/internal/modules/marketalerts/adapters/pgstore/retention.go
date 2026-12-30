package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	removeFinishedEvents = pg.Static("marketalerts.retention.remove_events",
		`DELETE FROM market_alerts_events WHERE event_id IN (
SELECT e.event_id FROM market_alerts_events e
JOIN market_alerts_alerts a ON a.alert_id = e.alert_id
LEFT JOIN market_alerts_notifications n ON n.event_id = e.event_id
WHERE e.created_at < $1
AND COALESCE(n.state, e.delivery) NOT IN ('pending', 'sending', 'blocking')
AND (a.status = 'deleted' OR e.event_id <>
(SELECT MAX(x.event_id) FROM market_alerts_events x WHERE x.alert_id = e.alert_id))
ORDER BY e.event_id LIMIT $2)`)
	removeDeletedAlerts = pg.Static("marketalerts.retention.remove_deleted_alerts",
		`DELETE FROM market_alerts_alerts WHERE alert_id IN (
SELECT a.alert_id FROM market_alerts_alerts a
WHERE a.status = 'deleted' AND a.updated_at < $1
AND NOT EXISTS (SELECT 1 FROM market_alerts_events e WHERE e.alert_id = a.alert_id)
ORDER BY a.alert_id LIMIT $2)`)
)

// Prune removes alert history created before cutoff (a row at exactly cutoff is kept), at most
// budget rows per kind in one short transaction; callers repeat until the report is empty.
//
// A crossing is removed only when its delivery is over: its notification is sent, failed,
// cancelled or suppressed, or it has no notification row and was decided at record time to be
// suppressed. Crossings that are pending, sending or blocking, and crossings still waiting for
// their notification row (delivery 'pending' without one), are never removed, however old. The
// newest crossing of an alert that still exists is kept so its status can be shown. A deleted
// alert is removed once its last crossing is gone.
func (s *Store) Prune(ctx context.Context, cutoff clock.Millis, budget int) (application.PruneReport, error) {
	var report application.PruneReport
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		var err error
		if report.Events, err = tx.Exec(ctx, removeFinishedEvents, int64(cutoff), int64(budget)); err != nil {
			return err
		}
		report.Alerts, err = tx.Exec(ctx, removeDeletedAlerts, int64(cutoff), int64(budget))
		return err
	})
	if err != nil {
		return application.PruneReport{}, err
	}
	return report, nil
}
