//! Retention of market data: snapshots nobody wants any more and old daily history.
//!
//! Every call removes at most `budget` rows per kind, in one short transaction, so a large
//! backlog is worked off over several runs and never blocks the collectors or the evaluator for
//! long. Callers repeat until the report is empty or their own budget ends.

use kernel::UnixMillis;
use platform_storage::Database;

use crate::domain::UnixDay;
use crate::MarketError;

const MS_PER_DAY: i64 = 86_400_000;

/// What to keep.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct RetentionPolicy {
    /// Snapshots of markets nobody holds are kept this many days after they were fetched.
    pub snapshot_days: u32,
    /// Daily history is kept this many days (UTC days)...
    pub history_days: u32,
    /// ...but never fewer than the longest baseline window, whatever the setting, so a
    /// configured average can always be computed.
    pub baseline_floor_days: u32,
}

/// Rows removed by one [`prune`] call.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct PruneReport {
    /// Snapshots removed (their location rows go with them).
    pub snapshots: u64,
    pub history_rows: u64,
}

impl PruneReport {
    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.snapshots == 0 && self.history_rows == 0
    }
}

/// Removes up to `budget` expired snapshots and `budget` expired history rows.
///
/// - A snapshot is expired when its market has no demand and was fetched before
///   `now - snapshot_days`. A market that still has demand is never touched, and a market whose
///   snapshot was removed is simply fetched again by the next collection (no validator is kept
///   for a snapshot that no longer exists).
/// - A history row is expired when its day is before `today - max(history_days, floor)`. The
///   stored baselines and history validators are left alone: they describe windows that the
///   retained days still cover.
pub async fn prune(
    db: &Database,
    now: UnixMillis,
    policy: &RetentionPolicy,
    budget: u32,
) -> Result<PruneReport, MarketError> {
    let snapshot_cutoff = now
        .as_i64()
        .saturating_sub(i64::from(policy.snapshot_days).saturating_mul(MS_PER_DAY));
    let keep_days = policy.history_days.max(policy.baseline_floor_days);
    let first_kept_day = UnixDay::containing(now)
        .0
        .saturating_sub(i32::try_from(keep_days).unwrap_or(i32::MAX));
    crate::error::retrying(db, || async {
        let mut tx = db.begin().await.map_err(MarketError::from)?;
        let ids: Vec<i64> = sqlx::query_scalar(
            "SELECT s.id FROM market_data_subscriptions s \
         JOIN market_data_snapshots sn ON sn.subscription_id = s.id \
         WHERE s.demand = 0 AND sn.fetched_at < $1 ORDER BY s.id LIMIT $2 \
         FOR UPDATE OF s SKIP LOCKED",
        )
        .bind(snapshot_cutoff)
        .bind(i64::from(budget))
        .fetch_all(&mut *tx)
        .await
        .map_err(platform_storage::StorageError::from)?;
        let mut report = PruneReport::default();
        for id in &ids {
            sqlx::query("DELETE FROM market_data_snapshot_locations WHERE subscription_id = $1")
                .bind(id)
                .execute(&mut *tx)
                .await
                .map_err(platform_storage::StorageError::from)?;
            report.snapshots +=
                sqlx::query("DELETE FROM market_data_snapshots WHERE subscription_id = $1")
                    .bind(id)
                    .execute(&mut *tx)
                    .await
                    .map_err(platform_storage::StorageError::from)?
                    .rows_affected();
        }
        report.history_rows = sqlx::query(
            "DELETE FROM market_data_history WHERE (subscription_id, day) IN \
         (SELECT subscription_id, day FROM market_data_history WHERE day < $1 \
          ORDER BY subscription_id, day LIMIT $2)",
        )
        .bind(i64::from(first_kept_day))
        .bind(i64::from(budget))
        .execute(&mut *tx)
        .await
        .map_err(platform_storage::StorageError::from)?
        .rows_affected();
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(report)
    })
    .await
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::test_db;

    const NOW: i64 = 400 * MS_PER_DAY;
    const POLICY: RetentionPolicy = RetentionPolicy {
        snapshot_days: 30,
        history_days: 365,
        baseline_floor_days: 90,
    };

    async fn subscription(db: &Database, id: i64, demand: i64, fetched_days_ago: Option<i64>) {
        sqlx::query(
            "INSERT INTO market_data_subscriptions (id, region_id, type_id, demand, created_at) \
             VALUES ($1, 10000002, $2, $3, 0)",
        )
        .bind(id)
        .bind(id)
        .bind(demand)
        .execute(db.pool())
        .await
        .unwrap();
        if let Some(days) = fetched_days_ago {
            let at = NOW - days * MS_PER_DAY;
            sqlx::query(
                "INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, \
                 etag, order_count) VALUES ($1, $2, $3, 'e', 1)",
            )
            .bind(id)
            .bind(at)
            .bind(at)
            .execute(db.pool())
            .await
            .unwrap();
            sqlx::query(
                "INSERT INTO market_data_snapshot_locations (subscription_id, location_id, \
                 sell_volume, buy_volume) VALUES ($1, 1, 1, 1)",
            )
            .bind(id)
            .execute(db.pool())
            .await
            .unwrap();
        }
    }

    async fn count(db: &Database, table: &str) -> i64 {
        sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT count(*) FROM {table}")))
            .fetch_one(db.pool())
            .await
            .unwrap()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn removes_only_unused_snapshots_older_than_the_cutoff_with_their_locations() {
        let t = test_db().await;
        subscription(&t.db, 1, 0, Some(31)).await; // unused, expired
        subscription(&t.db, 2, 0, Some(30)).await; // unused, exactly at the cutoff: kept
        subscription(&t.db, 3, 2, Some(300)).await; // still wanted: kept however old
        subscription(&t.db, 4, 0, None).await; // never fetched
        let report = prune(&t.db, UnixMillis(NOW), &POLICY, 100).await.unwrap();
        assert_eq!(report.snapshots, 1);
        assert_eq!(count(&t.db, "market_data_snapshots").await, 2);
        assert_eq!(count(&t.db, "market_data_snapshot_locations").await, 2);
        assert!(prune(&t.db, UnixMillis(NOW), &POLICY, 100)
            .await
            .unwrap()
            .is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn history_cutoff_is_in_utc_days_and_never_below_the_baseline_window() {
        let t = test_db().await;
        subscription(&t.db, 1, 1, None).await;
        let today = i64::from(UnixDay::containing(UnixMillis(NOW)).0);
        // first kept day = today - 365: day today-366 goes, today-365 stays.
        for day in [today - 366, today - 365, today - 1] {
            sqlx::query(
                "INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) \
                 VALUES (1, $1, 1, 1, 1)",
            )
            .bind(day)
            .execute(t.db.pool())
            .await
            .unwrap();
        }
        let report = prune(&t.db, UnixMillis(NOW), &POLICY, 100).await.unwrap();
        assert_eq!(report.history_rows, 1);
        assert_eq!(count(&t.db, "market_data_history").await, 2);

        // A short setting cannot cut into the 90-day baseline window.
        let short = RetentionPolicy {
            history_days: 7,
            ..POLICY
        };
        let report = prune(&t.db, UnixMillis(NOW), &short, 100).await.unwrap();
        assert_eq!(report.history_rows, 1, "today-365 goes, today-1 stays");
        assert_eq!(count(&t.db, "market_data_history").await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn baselines_and_history_validators_survive_pruning() {
        let t = test_db().await;
        subscription(&t.db, 1, 1, None).await;
        sqlx::query(
            "INSERT INTO market_data_baselines (subscription_id, window_days, average, days_used, \
             total_volume, computed_at) VALUES (1, 30, 5, 30, 9, 0)",
        )
        .execute(t.db.pool())
        .await
        .unwrap();
        sqlx::query(
            "INSERT INTO market_data_history_state (subscription_id, etag, fetched_at) \
             VALUES (1, 'h', 0)",
        )
        .execute(t.db.pool())
        .await
        .unwrap();
        prune(&t.db, UnixMillis(NOW), &POLICY, 100).await.unwrap();
        assert_eq!(count(&t.db, "market_data_baselines").await, 1);
        assert_eq!(count(&t.db, "market_data_history_state").await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn work_is_bounded_by_the_budget_and_unprotected_rows_are_not_starved() {
        let t = test_db().await;
        // Wanted markets come first by id and must not hide the expired ones behind them.
        for id in 1..=3 {
            subscription(&t.db, id, 1, Some(100)).await;
        }
        for id in 4..=8 {
            subscription(&t.db, id, 0, Some(100)).await;
        }
        let mut runs = Vec::new();
        loop {
            let r = prune(&t.db, UnixMillis(NOW), &POLICY, 2).await.unwrap();
            if r.is_empty() {
                break;
            }
            runs.push(r.snapshots);
        }
        assert_eq!(runs, vec![2, 2, 1]);
        assert_eq!(count(&t.db, "market_data_snapshots").await, 3);
    }
}
