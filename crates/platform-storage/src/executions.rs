//! Job execution records. A partial unique index allows at most one `succeeded` row per
//! idempotency key, which is the durable duplicate guard.

use kernel::{JobEnvelope, UnixMillis};
use sqlx::Row;
use uuid::Uuid;

use crate::{Database, StorageError};

const MAX_MESSAGE_LEN: usize = 500;

/// How an attempt ended.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ExecutionOutcome {
    Succeeded,
    /// `retry_at` is when the next attempt is due.
    Retry {
        category: String,
        message: String,
        retry_at: UnixMillis,
    },
    Failed {
        category: String,
        message: String,
    },
    DeadLettered {
        category: String,
        message: String,
    },
    SkippedDuplicate,
}

impl ExecutionOutcome {
    fn parts(&self) -> (&'static str, Option<&str>, Option<&str>) {
        match self {
            Self::Succeeded => ("succeeded", None, None),
            Self::SkippedDuplicate => ("skipped_duplicate", None, None),
            Self::Retry {
                category, message, ..
            } => ("retry", Some(category), Some(message)),
            Self::Failed { category, message } => ("failed", Some(category), Some(message)),
            Self::DeadLettered { category, message } => {
                ("dead_lettered", Some(category), Some(message))
            }
        }
    }
}

/// Error category written on rows closed by [`abandon_running_before`].
const ABANDONED: &str = "Abandoned";

/// Records the start of an attempt. The same `(job_id, attempt)` while it is `running` or after
/// it `succeeded` is a no-op. Any other closed row (retry, failed, abandoned, dead-lettered) is
/// reopened: the same envelope and attempt run again after a Redis loss or a worker crash.
pub async fn start(
    db: &Database,
    envelope: &JobEnvelope,
    now: UnixMillis,
) -> Result<(), StorageError> {
    sqlx::query(
        "INSERT INTO job_executions \
         (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at) \
         VALUES ($1, $2, $3, $4, $5, 'running', $6) \
         ON CONFLICT (job_id, attempt) DO UPDATE SET status = 'running', started_at = excluded.started_at, \
         finished_at = NULL, error_category = NULL, error_message = NULL, retry_at = NULL \
         WHERE job_executions.status <> 'succeeded' AND job_executions.status <> 'running'",
    )
    .bind(envelope.job_id.to_string())
    .bind(i64::from(envelope.attempt))
    .bind(&envelope.job_type)
    .bind(&envelope.idempotency_key)
    .bind(envelope.correlation_id.to_string())
    .bind(now.as_i64())
    .execute(db.pool())
    .await?;
    Ok(())
}

/// Finishes an attempt. A second `Succeeded` for one idempotency key returns `Conflict`.
/// Only a `running` row changes: a row that already holds a final status (above all
/// `succeeded`, the idempotency guard) is never overwritten by a later redelivery.
pub async fn finish(
    db: &Database,
    job_id: Uuid,
    attempt: u32,
    outcome: ExecutionOutcome,
    now: UnixMillis,
) -> Result<(), StorageError> {
    let (status, category, message) = outcome.parts();
    let message: Option<String> = message.map(|m| m.chars().take(MAX_MESSAGE_LEN).collect());
    let retry_at = match &outcome {
        ExecutionOutcome::Retry { retry_at, .. } => Some(retry_at.as_i64()),
        _ => None,
    };
    sqlx::query(
        "UPDATE job_executions SET status = $1, finished_at = $2, error_category = $3, error_message = $4, \
         retry_at = $5 WHERE job_id = $6 AND attempt = $7 AND status = 'running'",
    )
    .bind(status)
    .bind(now.as_i64())
    .bind(category)
    .bind(message)
    .bind(retry_at)
    .bind(job_id.to_string())
    .bind(i64::from(attempt))
    .execute(db.pool())
    .await?;
    Ok(())
}

/// Closes `running` rows started before `cutoff`: their worker died without finishing. Call it
/// at startup, when no job of this process can be running yet. Returns the rows closed.
pub async fn abandon_running_before(
    db: &Database,
    cutoff: UnixMillis,
    now: UnixMillis,
) -> Result<u64, StorageError> {
    let result = sqlx::query(
        "UPDATE job_executions SET status = 'failed', finished_at = $1, error_category = $2, \
         error_message = 'worker stopped before the attempt finished' \
         WHERE status = 'running' AND started_at < $3",
    )
    .bind(now.as_i64())
    .bind(ABANDONED)
    .bind(cutoff.as_i64())
    .execute(db.pool())
    .await?;
    Ok(result.rows_affected())
}

pub async fn has_succeeded(db: &Database, idempotency_key: &str) -> Result<bool, StorageError> {
    let found: bool = sqlx::query(
        "SELECT EXISTS(SELECT 1 FROM job_executions WHERE idempotency_key = $1 AND status = 'succeeded') \
         OR EXISTS(SELECT 1 FROM job_completion_guards WHERE idempotency_key = $1)",
    )
    .bind(idempotency_key)
    .fetch_one(db.pool())
    .await?
    .try_get(0)?;
    Ok(found)
}

/// Removes up to `batch` finished rows older than `cutoff`. Running rows are kept. Rows that
/// record a success are kept too: they are needed for idempotency.
pub async fn delete_finished_before(
    db: &Database,
    cutoff: UnixMillis,
    batch: u32,
) -> Result<u64, StorageError> {
    let result = sqlx::query(
        "DELETE FROM job_executions WHERE (job_id, attempt) IN (SELECT job_id, attempt \
         FROM job_executions WHERE finished_at IS NOT NULL AND finished_at < $1 \
         AND status != 'succeeded' ORDER BY finished_at LIMIT $2 FOR UPDATE SKIP LOCKED)",
    )
    .bind(cutoff.as_i64())
    .bind(i64::from(batch))
    .execute(db.pool())
    .await?;
    Ok(result.rows_affected())
}
