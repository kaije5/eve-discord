//! Retention of platform records. Removals are bounded (`batch` rows per call), run in one
//! transaction and never touch work that is not final.
//!
//! The recovery rule after a Redis loss (`outbox::recover_unfinished`) reads these tables, so the
//! two rules must agree: an outbox row and the execution rows of its idempotency key are removed
//! together, and only when the job is final. A `succeeded` row is never removed while its outbox
//! row remains. The `preserve_job_success` trigger moves every deleted success key into
//! `job_completion_guards` in the same transaction, including successes without an outbox row.
//!
//! Rows are selected `FOR UPDATE SKIP LOCKED`, so two pruners (or a pruner and a recovery run)
//! never wait for each other or delete the same row twice. Outbox rows are locked before their
//! execution rows, the same order every other writer here uses.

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
        "SELECT o.id FROM outbox o WHERE o.status = 'published' AND o.published_at < $1 \
         AND EXISTS (SELECT 1 FROM job_executions e WHERE e.idempotency_key = o.idempotency_key \
         AND {FINAL}) ORDER BY o.id LIMIT $2 FOR UPDATE OF o SKIP LOCKED"
    );
    let ids: Vec<i64> = sqlx::query_scalar(sqlx::AssertSqlSafe(select))
        .bind(cutoff.as_i64())
        .bind(i64::from(batch))
        .fetch_all(&mut *tx)
        .await?;
    let mut removed = 0_u64;
    if !ids.is_empty() {
        sqlx::query(
            "DELETE FROM job_executions WHERE idempotency_key IN \
             (SELECT idempotency_key FROM outbox WHERE id = ANY($1))",
        )
        .bind(&ids)
        .execute(&mut *tx)
        .await?;
        removed += sqlx::query("DELETE FROM outbox WHERE id = ANY($1)")
            .bind(&ids)
            .execute(&mut *tx)
            .await?
            .rows_affected();
    }
    let remaining = i64::from(batch) - i64::try_from(ids.len()).unwrap_or(i64::MAX);
    if remaining > 0 {
        let orphans = format!(
            "DELETE FROM job_executions WHERE (job_id, attempt) IN (SELECT e.job_id, e.attempt \
             FROM job_executions e WHERE (e.status = 'skipped_duplicate' OR {FINAL}) \
             AND e.finished_at < $1 \
             AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.idempotency_key = e.idempotency_key) \
             ORDER BY e.finished_at, e.job_id, e.attempt LIMIT $2 FOR UPDATE OF e SKIP LOCKED)"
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
