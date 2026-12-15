//! Retention of platform records. Removals are bounded (`batch` rows per call), run in one
//! `BEGIN IMMEDIATE` transaction and never touch work that is not final.
//!
//! The recovery rule after a Redis loss (`outbox::recover_unfinished`) reads these tables, so the
//! two rules must agree: an outbox row and the execution rows of its idempotency key are removed
//! together, and only when the job is final. A `succeeded` row is never removed while its outbox
//! row remains. Migration 0010 moves every deleted success key into job_completion_guards
//! in the same transaction, including successes without an outbox row.

use kernel::UnixMillis;

use crate::{Database, StorageError};

/// SQL: the execution row `e` is a final state of its job.
const FINAL: &str = "(e.status IN ('succeeded', 'dead_lettered') \
     OR (e.status = 'failed' AND COALESCE(e.error_category, '') <> 'Abandoned'))";

/// Removes finished jobs older than `cutoff`: published outbox rows whose job is final, with all
/// execution rows of their key, then (with what is left of the budget) final execution rows that
/// have no outbox row, such as those of scheduled jobs. A row at exactly `cutoff` is kept.
/// Returns how many outbox rows and orphan execution rows were removed.
pub async fn prune_jobs(
    db: &Database,
    cutoff: UnixMillis,
    batch: u32,
) -> Result<u64, StorageError> {
    let mut tx = db.begin().await?;
    let select = format!(
        "SELECT o.id FROM outbox o WHERE o.status = 'published' AND o.published_at < ? \
         AND EXISTS (SELECT 1 FROM job_executions e WHERE e.idempotency_key = o.idempotency_key \
         AND {FINAL}) ORDER BY o.id LIMIT ?"
    );
    let ids: Vec<i64> = sqlx::query_scalar(sqlx::AssertSqlSafe(select))
        .bind(cutoff.as_i64())
        .bind(i64::from(batch))
        .fetch_all(&mut *tx)
        .await?;
    let mut removed = 0_u64;
    if !ids.is_empty() {
        let marks = vec!["?"; ids.len()].join(", ");
        let executions = format!(
            "DELETE FROM job_executions WHERE idempotency_key IN \
             (SELECT idempotency_key FROM outbox WHERE id IN ({marks}))"
        );
        let mut q = sqlx::query(sqlx::AssertSqlSafe(executions));
        for id in &ids {
            q = q.bind(id);
        }
        q.execute(&mut *tx).await?;
        let outbox = format!("DELETE FROM outbox WHERE id IN ({marks})");
        let mut q = sqlx::query(sqlx::AssertSqlSafe(outbox));
        for id in &ids {
            q = q.bind(id);
        }
        removed += q.execute(&mut *tx).await?.rows_affected();
    }
    let remaining = i64::from(batch) - i64::try_from(ids.len()).unwrap_or(i64::MAX);
    if remaining > 0 {
        let orphans = format!(
            "DELETE FROM job_executions WHERE rowid IN (SELECT e.rowid FROM job_executions e \
             WHERE (e.status = 'skipped_duplicate' OR {FINAL}) AND e.finished_at < ? \
             AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.idempotency_key = e.idempotency_key) \
             ORDER BY e.rowid LIMIT ?)"
        );
        removed += sqlx::query(sqlx::AssertSqlSafe(orphans))
            .bind(cutoff.as_i64())
            .bind(remaining)
            .execute(&mut *tx)
            .await?
            .rows_affected();
    }
    tx.commit().await?;
    Ok(removed)
}
