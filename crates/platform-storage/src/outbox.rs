//! Transactional outbox: producers write a row in their own transaction; the dispatcher publishes it.
//!
//! A claim leases its rows: the same statement that selects them (`FOR UPDATE SKIP LOCKED`) moves
//! `available_at` forward by [`CLAIM_LEASE`], so a second claimant never sees them. The claimant
//! then publishes and calls [`mark_published`] or [`mark_attempt_failed`]; if it dies, the
//! lease runs out and the row is claimed again. Publication is therefore at least once, and
//! consumers deduplicate on the idempotency key. [`release_claimed`], [`mark_published_claimed`]
//! and [`mark_attempt_failed_claimed`] change a row only while the claim's lease is still the
//! row's lease, so a slow claimant cannot overwrite a row that was claimed again.

use std::time::Duration;

use kernel::{JobEnvelope, Queue, UnixMillis};
use sqlx::Row;

use crate::{Connection, Database, StorageError};

const MAX_ERROR_LEN: usize = 500;

/// How long a claimed row stays invisible to other claimants.
pub const CLAIM_LEASE: Duration = Duration::from_secs(60);

/// A pending outbox row.
#[derive(Debug, Clone)]
pub struct OutboxRow {
    pub id: i64,
    pub event_type: String,
    pub queue: Queue,
    pub envelope: JobEnvelope,
    pub idempotency_key: String,
    pub attempts: u32,
    /// End of this claim's lease. The `*_claimed` updates apply only while the row still carries
    /// it, so a claimant whose lease ran out cannot touch a row another claimant now holds.
    pub lease_until: UnixMillis,
}

fn query_err(message: impl Into<String>) -> StorageError {
    StorageError::Query(message.into())
}

/// Adds an outbox row inside the caller's transaction. A second row with the same queue and
/// idempotency key writes nothing and returns the existing id.
pub async fn enqueue(
    conn: &mut Connection,
    event_type: &str,
    queue: Queue,
    envelope: &JobEnvelope,
    now: UnixMillis,
) -> Result<i64, StorageError> {
    enqueue_at(conn, event_type, queue, envelope, now, now).await
}

/// As `enqueue`, with a separate earliest publication time for durable retries.
pub async fn enqueue_at(
    conn: &mut Connection,
    event_type: &str,
    queue: Queue,
    envelope: &JobEnvelope,
    now: UnixMillis,
    available_at: UnixMillis,
) -> Result<i64, StorageError> {
    let json = serde_json::to_string(envelope).map_err(|e| query_err(e.to_string()))?;
    sqlx::query(
        "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at) \
         VALUES ($1, $2, $3, $4, $5, 'pending', $6, $7) ON CONFLICT (queue, idempotency_key) DO NOTHING",
    )
    .bind(envelope.job_id.to_string())
    .bind(event_type)
    .bind(queue.stream_suffix())
    .bind(json)
    .bind(&envelope.idempotency_key)
    .bind(available_at.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    let id: i64 = sqlx::query("SELECT id FROM outbox WHERE queue = $1 AND idempotency_key = $2")
        .bind(queue.stream_suffix())
        .bind(&envelope.idempotency_key)
        .fetch_one(&mut *conn)
        .await?
        .try_get(0)?;
    Ok(id)
}

/// Claims pending rows with `available_at <= now`, oldest first, for every queue.
pub async fn claim_batch(
    db: &Database,
    now: UnixMillis,
    limit: u32,
) -> Result<Vec<OutboxRow>, StorageError> {
    claim_batch_in(db, now, limit, &Queue::ALL).await
}

/// Like [`claim_batch`], restricted to rows for `queues`. A caller that holds back full queues
/// leaves them out, so their rows cannot fill the batch and hide the rows behind them.
///
/// The returned rows are leased until `now + CLAIM_LEASE`. Concurrent callers receive disjoint
/// rows.
pub async fn claim_batch_in(
    db: &Database,
    now: UnixMillis,
    limit: u32,
    queues: &[Queue],
) -> Result<Vec<OutboxRow>, StorageError> {
    if queues.is_empty() {
        return Ok(Vec::new());
    }
    let names: Vec<&str> = queues.iter().map(|q| q.stream_suffix()).collect();
    let lease_until = now.plus(CLAIM_LEASE);
    let mut rows = sqlx::query(
        "UPDATE outbox SET available_at = $4 WHERE id IN ( \
             SELECT id FROM outbox WHERE status = 'pending' AND available_at <= $1 \
             AND queue = ANY($2) ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED) \
         RETURNING id, event_type, queue, envelope, idempotency_key, attempts, available_at",
    )
    .bind(now.as_i64())
    .bind(names)
    .bind(i64::from(limit))
    .bind(lease_until.as_i64())
    .fetch_all(db.pool())
    .await?;
    // RETURNING has no defined order.
    rows.sort_by_key(|row| row.try_get::<i64, _>("id").unwrap_or(i64::MAX));
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let id: i64 = row.try_get("id")?;
        match decode_row(&row) {
            Ok(decoded) => out.push(decoded),
            Err(error) => {
                // A row that can never decode must not block the rows behind it.
                tracing::error!(outbox_id = id, %error, "undecodable outbox row marked failed");
                // Guarded: the lease may already have run out and the row been claimed again.
                mark_attempt_failed_claimed(db, id, lease_until, now, &error.to_string(), 1)
                    .await?;
            }
        }
    }
    Ok(out)
}

/// Gives a claimed row back at once, without counting an attempt. For a claimant that chose not
/// to publish it (a full queue), so the lease does not delay it.
pub async fn release(db: &Database, id: i64, now: UnixMillis) -> Result<(), StorageError> {
    sqlx::query("UPDATE outbox SET available_at = $1 WHERE id = $2 AND status = 'pending'")
        .bind(now.as_i64())
        .bind(id)
        .execute(db.pool())
        .await?;
    Ok(())
}

/// [`release`] for a claim: does nothing once the lease ended and the row was claimed again.
pub async fn release_claimed(
    db: &Database,
    row: &OutboxRow,
    now: UnixMillis,
) -> Result<(), StorageError> {
    sqlx::query(
        "UPDATE outbox SET available_at = $1 WHERE id = $2 AND status = 'pending' AND available_at = $3",
    )
    .bind(now.as_i64())
    .bind(row.id)
    .bind(row.lease_until.as_i64())
    .execute(db.pool())
    .await?;
    Ok(())
}

fn decode_row(row: &sqlx::postgres::PgRow) -> Result<OutboxRow, StorageError> {
    let queue_name: String = row.try_get("queue")?;
    let queue =
        Queue::from_suffix(&queue_name).ok_or_else(|| query_err("unknown queue in outbox row"))?;
    let envelope_json: String = row.try_get("envelope")?;
    let envelope = serde_json::from_str(&envelope_json)
        .map_err(|e| query_err(format!("bad envelope: {e}")))?;
    let attempts: i64 = row.try_get("attempts")?;
    Ok(OutboxRow {
        id: row.try_get("id")?,
        event_type: row.try_get("event_type")?,
        queue,
        envelope,
        idempotency_key: row.try_get("idempotency_key")?,
        attempts: u32::try_from(attempts).unwrap_or(u32::MAX),
        lease_until: UnixMillis(row.try_get("available_at")?),
    })
}

/// Marks a row published and drops its claim lease, so a later recovery (`recover_unfinished`)
/// finds it due at once instead of after the lease.
pub async fn mark_published(db: &Database, id: i64, now: UnixMillis) -> Result<(), StorageError> {
    sqlx::query(
        "UPDATE outbox SET status = 'published', published_at = $1, last_error = NULL, \
         available_at = LEAST(available_at, $1) WHERE id = $2",
    )
    .bind(now.as_i64())
    .bind(id)
    .execute(db.pool())
    .await?;
    Ok(())
}

/// [`mark_published`] for a claim: does nothing once the lease ended and the row was claimed
/// again or already finished by the new claimant.
pub async fn mark_published_claimed(
    db: &Database,
    row: &OutboxRow,
    now: UnixMillis,
) -> Result<(), StorageError> {
    sqlx::query(
        "UPDATE outbox SET status = 'published', published_at = $1, last_error = NULL, \
         available_at = LEAST(available_at, $1) \
         WHERE id = $2 AND status = 'pending' AND available_at = $3",
    )
    .bind(now.as_i64())
    .bind(row.id)
    .bind(row.lease_until.as_i64())
    .execute(db.pool())
    .await?;
    Ok(())
}

/// Records a failed publish: bumps `attempts`, delays the row to `retry_at`, and marks it
/// `failed` once `attempts >= max_attempts`.
pub async fn mark_attempt_failed(
    db: &Database,
    id: i64,
    retry_at: UnixMillis,
    error: &str,
    max_attempts: u32,
) -> Result<(), StorageError> {
    mark_failed_where(db, id, None, retry_at, error, max_attempts).await
}

/// [`mark_attempt_failed`] for a claim: does nothing once the lease ended and the row was
/// claimed again. `lease_until` is the claim's [`OutboxRow::lease_until`].
pub async fn mark_attempt_failed_claimed(
    db: &Database,
    id: i64,
    lease_until: UnixMillis,
    retry_at: UnixMillis,
    error: &str,
    max_attempts: u32,
) -> Result<(), StorageError> {
    mark_failed_where(db, id, Some(lease_until), retry_at, error, max_attempts).await
}

async fn mark_failed_where(
    db: &Database,
    id: i64,
    lease_until: Option<UnixMillis>,
    retry_at: UnixMillis,
    error: &str,
    max_attempts: u32,
) -> Result<(), StorageError> {
    let message: String = error.chars().take(MAX_ERROR_LEN).collect();
    sqlx::query(
        "UPDATE outbox SET attempts = attempts + 1, available_at = $1, last_error = $2, \
         status = CASE WHEN attempts + 1 >= $3 THEN 'failed' ELSE 'pending' END \
         WHERE id = $4 AND ($5::bigint IS NULL OR (status = 'pending' AND available_at = $5))",
    )
    .bind(retry_at.as_i64())
    .bind(message)
    .bind(i64::from(max_attempts))
    .bind(id)
    .bind(lease_until.map(UnixMillis::as_i64))
    .execute(db.pool())
    .await?;
    Ok(())
}

/// Puts published rows back to `pending` when their job has not reached a final state, at most
/// `batch` per call, whatever their age. Call it until it returns 0. Used after Redis data loss;
/// consumers tolerate the resulting duplicates.
///
/// A job is final when an execution row for its idempotency key is `succeeded`, `dead_lettered`
/// or `failed` for a reason other than `Abandoned` (a worker that died). Everything else (never
/// started, running, waiting for a retry, abandoned) is unfinished. A job waiting for a retry
/// resumes at the next attempt number and its stored due time, so attempt limits and backoff
/// survive the loss. Rows reset by an interrupted run are no longer `published`, so a repeated
/// run continues with the rest.
pub async fn recover_unfinished(db: &Database, batch: u32) -> Result<u64, StorageError> {
    let result = sqlx::query(
        "UPDATE outbox SET status = 'pending', published_at = NULL, \
           available_at = COALESCE((SELECT e.retry_at FROM job_executions e \
             WHERE e.idempotency_key = outbox.idempotency_key AND e.status = 'retry' \
             ORDER BY e.attempt DESC LIMIT 1), available_at), \
           envelope = jsonb_set(envelope::jsonb, '{attempt}', to_jsonb(COALESCE((SELECT e.attempt + 1 \
             FROM job_executions e WHERE e.idempotency_key = outbox.idempotency_key \
             AND e.status = 'retry' ORDER BY e.attempt DESC LIMIT 1), \
             (envelope::jsonb ->> 'attempt')::bigint)))::text \
         WHERE id IN (SELECT o.id FROM outbox o WHERE o.status = 'published' \
           AND NOT EXISTS (SELECT 1 FROM job_executions e \
             WHERE e.idempotency_key = o.idempotency_key AND (e.status IN ('succeeded', 'dead_lettered') \
               OR (e.status = 'failed' AND COALESCE(e.error_category, '') <> 'Abandoned'))) \
           ORDER BY o.id LIMIT $1 FOR UPDATE SKIP LOCKED)",
    )
    .bind(i64::from(batch))
    .execute(db.pool())
    .await?;
    Ok(result.rows_affected())
}

pub async fn pending_count(db: &Database) -> Result<u64, StorageError> {
    let n: i64 = sqlx::query("SELECT count(*) FROM outbox WHERE status = 'pending'")
        .fetch_one(db.pool())
        .await?
        .try_get(0)?;
    Ok(u64::try_from(n).unwrap_or(0))
}

/// Removes up to `batch` published rows older than `cutoff`.
pub async fn delete_published_before(
    db: &Database,
    cutoff: UnixMillis,
    batch: u32,
) -> Result<u64, StorageError> {
    let result = sqlx::query(
        "DELETE FROM outbox WHERE id IN (SELECT id FROM outbox WHERE status = 'published' \
         AND published_at < $1 ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED)",
    )
    .bind(cutoff.as_i64())
    .bind(i64::from(batch))
    .execute(db.pool())
    .await?;
    Ok(result.rows_affected())
}
