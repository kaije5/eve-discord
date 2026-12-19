//! Retention of alert history: finished crossings with their notification records, and deleted
//! alerts once nothing refers to them.
//!
//! Each call removes at most `budget` rows per kind in one short transaction; callers repeat
//! until the report is empty or their own budget ends.

use kernel::UnixMillis;
use platform_storage::{Database, StorageError};

use crate::AlertError;

/// Rows removed by one [`prune`] call.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct PruneReport {
    /// Crossings removed (their notification rows go with them).
    pub events: u64,
    /// Soft-deleted alerts removed.
    pub alerts: u64,
}

impl PruneReport {
    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.events == 0 && self.alerts == 0
    }
}

/// Removes history created before `cutoff` (a row at exactly `cutoff` is kept).
///
/// A crossing is removed only when its delivery is over: its notification is `sent`, `failed`,
/// `cancelled` or suppressed, or it has no notification row and was decided at record time to be
/// suppressed. Crossings that are `pending`, `sending` or `blocking`, and crossings still waiting
/// for their notification row (`delivery = 'pending'` without one), are never removed, however
/// old. The newest crossing of an alert that still exists is kept so its status can be shown.
/// A deleted alert is removed once its last crossing is gone.
pub async fn prune(
    db: &Database,
    cutoff: UnixMillis,
    budget: u32,
) -> Result<PruneReport, AlertError> {
    let mut tx = db.begin().await?;
    let events = sqlx::query(
        "DELETE FROM market_alerts_events WHERE event_id IN ( \
           SELECT e.event_id FROM market_alerts_events e \
           JOIN market_alerts_alerts a ON a.alert_id = e.alert_id \
           LEFT JOIN market_alerts_notifications n ON n.event_id = e.event_id \
           WHERE e.created_at < $1 \
             AND COALESCE(n.state, e.delivery) NOT IN ('pending', 'sending', 'blocking') \
             AND (a.status = 'deleted' OR e.event_id <> \
                  (SELECT MAX(x.event_id) FROM market_alerts_events x WHERE x.alert_id = e.alert_id)) \
           ORDER BY e.event_id LIMIT $2)",
    )
    .bind(cutoff.as_i64())
    .bind(i64::from(budget))
    .execute(&mut *tx)
    .await
    .map_err(StorageError::from)?
    .rows_affected();
    let alerts = sqlx::query(
        "DELETE FROM market_alerts_alerts WHERE alert_id IN ( \
           SELECT a.alert_id FROM market_alerts_alerts a \
           WHERE a.status = 'deleted' AND a.updated_at < $1 \
             AND NOT EXISTS (SELECT 1 FROM market_alerts_events e WHERE e.alert_id = a.alert_id) \
           ORDER BY a.alert_id LIMIT $2)",
    )
    .bind(cutoff.as_i64())
    .bind(i64::from(budget))
    .execute(&mut *tx)
    .await
    .map_err(StorageError::from)?
    .rows_affected();
    tx.commit().await.map_err(StorageError::from)?;
    Ok(PruneReport { events, alerts })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::test_db;

    const CUTOFF: i64 = 1_000;

    async fn alert(db: &Database, id: i64, status: &str, updated_at: i64) {
        sqlx::query(
            "INSERT INTO market_alerts_alerts (alert_id, demand_key, owner_id, region_id, type_id, \
             scope, side, kind, direction, price_threshold, repeat, cooldown_ms, status, created_at, \
             updated_at) VALUES ($1, $2, 1, 10000002, 34, 'region', 'sell', 'price', 'above', 100, 1, \
             0, $3, 0, $4)",
        )
        .bind(id)
        .bind(format!("k{id}"))
        .bind(status)
        .bind(updated_at)
        .execute(db.pool())
        .await
        .unwrap();
    }

    /// One crossing; `state` is the notification state, or `None` for no notification row.
    async fn event(
        db: &Database,
        id: i64,
        alert: i64,
        created_at: i64,
        delivery: &str,
        state: Option<&str>,
    ) {
        sqlx::query(
            "INSERT INTO market_alerts_events (event_id, event_key, alert_id, owner_id, outcome, \
             price, observed_at, delivery, created_at) VALUES ($1, $2, $3, 1, 'triggered', 1, 0, $4, $5)",
        )
        .bind(id)
        .bind(format!("e{id}"))
        .bind(alert)
        .bind(delivery)
        .bind(created_at)
        .execute(db.pool())
        .await
        .unwrap();
        if let Some(state) = state {
            sqlx::query(
                "INSERT INTO market_alerts_notifications (event_id, state, updated_at) VALUES ($1, $2, 0)",
            )
            .bind(id)
            .bind(state)
            .execute(db.pool())
            .await
            .unwrap();
        }
    }

    async fn ids(db: &Database, table: &str, column: &str) -> Vec<i64> {
        sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
            "SELECT {column} FROM {table} ORDER BY {column}"
        )))
        .fetch_all(db.pool())
        .await
        .unwrap()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn removes_finished_history_and_protects_unfinished_delivery() {
        let t = test_db().await;
        alert(&t.db, 1, "active", 0).await;
        // Old, finished, but not the newest of the alert: removed with its notification.
        event(&t.db, 1, 1, CUTOFF - 1, "pending", Some("sent")).await;
        event(&t.db, 2, 1, CUTOFF - 1, "suppressed_cooldown", None).await;
        event(&t.db, 3, 1, CUTOFF - 1, "pending", Some("failed")).await;
        // Old but unfinished: kept however old.
        event(&t.db, 4, 1, CUTOFF - 1, "pending", Some("pending")).await;
        event(&t.db, 5, 1, CUTOFF - 1, "pending", Some("sending")).await;
        event(&t.db, 6, 1, CUTOFF - 1, "pending", Some("blocking")).await;
        event(&t.db, 7, 1, CUTOFF - 1, "pending", None).await; // legacy crossing awaiting backfill
                                                               // At the cutoff and newer: kept.
        event(&t.db, 8, 1, CUTOFF, "pending", Some("sent")).await;
        event(&t.db, 9, 1, CUTOFF + 1, "pending", Some("sent")).await;

        let report = prune(&t.db, UnixMillis(CUTOFF), 100).await.unwrap();
        assert_eq!(
            report,
            PruneReport {
                events: 3,
                alerts: 0
            }
        );
        assert_eq!(
            ids(&t.db, "market_alerts_events", "event_id").await,
            vec![4, 5, 6, 7, 8, 9]
        );
        assert_eq!(
            ids(&t.db, "market_alerts_notifications", "event_id").await,
            vec![4, 5, 6, 8, 9]
        );
        assert!(prune(&t.db, UnixMillis(CUTOFF), 100)
            .await
            .unwrap()
            .is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn keeps_the_newest_crossing_of_a_live_alert_even_when_old() {
        let t = test_db().await;
        alert(&t.db, 1, "active", 0).await;
        event(&t.db, 1, 1, CUTOFF - 5, "pending", Some("sent")).await;
        event(&t.db, 2, 1, CUTOFF - 1, "pending", Some("sent")).await;
        prune(&t.db, UnixMillis(CUTOFF), 100).await.unwrap();
        assert_eq!(
            ids(&t.db, "market_alerts_events", "event_id").await,
            vec![2]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn deleted_alerts_go_after_their_history_and_only_when_old_enough() {
        let t = test_db().await;
        alert(&t.db, 1, "deleted", CUTOFF - 1).await; // history gone, old: removed
        alert(&t.db, 2, "deleted", CUTOFF).await; // at the cutoff: kept
        alert(&t.db, 3, "deleted", CUTOFF - 1).await; // still has unfinished delivery: kept
        alert(&t.db, 4, "paused", CUTOFF - 1).await; // not deleted: kept
        event(&t.db, 1, 1, CUTOFF - 1, "pending", Some("sent")).await;
        event(&t.db, 2, 3, CUTOFF - 1, "pending", Some("pending")).await;
        let report = prune(&t.db, UnixMillis(CUTOFF), 100).await.unwrap();
        // The alert's last crossing and the alert itself go in one run only when the order of
        // the two deletes allows; a second run finishes the job.
        let second = prune(&t.db, UnixMillis(CUTOFF), 100).await.unwrap();
        assert_eq!(report.events + second.events, 1);
        assert_eq!(report.alerts + second.alerts, 1);
        assert_eq!(
            ids(&t.db, "market_alerts_alerts", "alert_id").await,
            vec![2, 3, 4]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn work_is_bounded_and_protected_rows_do_not_starve_the_rest() {
        let t = test_db().await;
        alert(&t.db, 1, "deleted", 0).await;
        for id in 1..=3 {
            event(&t.db, id, 1, CUTOFF - 1, "pending", Some("pending")).await;
        }
        for id in 4..=8 {
            event(&t.db, id, 1, CUTOFF - 1, "pending", Some("sent")).await;
        }
        let mut runs = Vec::new();
        loop {
            let r = prune(&t.db, UnixMillis(CUTOFF), 2).await.unwrap();
            if r.is_empty() {
                break;
            }
            runs.push(r.events);
        }
        assert_eq!(runs, vec![2, 2, 1]);
        assert_eq!(
            ids(&t.db, "market_alerts_events", "event_id").await,
            vec![1, 2, 3]
        );
    }
}
