//! When did the oldest unfinished platform work fall due? Read-only, for monitoring (ADR 0026).

use kernel::UnixMillis;

use crate::{Database, StorageError};

/// The earliest due time among pending outbox rows and enabled schedules whose time is not after
/// `cutoff`, or `None` when nothing is due. Future schedules and delayed retries (an outbox row
/// with `available_at` in the future) are not due. Failed outbox rows were set aside by a person
/// or the poison-row rule and are not work in flight. A row a dispatcher has claimed carries a
/// lease in `available_at`, so it counts as due again only if the claimant dies.
pub async fn oldest_due(
    db: &Database,
    cutoff: UnixMillis,
) -> Result<Option<UnixMillis>, StorageError> {
    // Both lookups use the (status, available_at) and (enabled, next_run_at) indexes.
    let oldest: Option<i64> = sqlx::query_scalar(
        "SELECT MIN(due) FROM (
             SELECT MIN(available_at) AS due FROM outbox
                 WHERE status = 'pending' AND available_at <= $1
             UNION ALL
             SELECT MIN(next_run_at) FROM scheduled_jobs
                 WHERE enabled = 1 AND next_run_at <= $1
         ) AS d",
    )
    .bind(cutoff.as_i64())
    .fetch_one(db.pool())
    .await?;
    Ok(oldest.map(UnixMillis))
}
