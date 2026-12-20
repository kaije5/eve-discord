//! Persisted schedules. The scheduler reads due rows, writes outbox rows and advances them in
//! one transaction, so schedule state survives Redis loss.
//!
//! Two schedulers may plan the same row. The commit step re-reads each schedule with
//! [`get_enabled`], which locks it (`FOR UPDATE`); the loser waits for the winner, sees the
//! advanced `next_run_at`, and skips the row, so a due time fires once.

use std::time::Duration;

use kernel::{Queue, UnixMillis};
use sqlx::Row;

use crate::{Connection, Database, StorageError};

/// What to schedule.
#[derive(Debug, Clone)]
pub struct ScheduleSpec {
    pub schedule_key: String,
    pub queue: Queue,
    pub job_type: String,
    pub schema_version: u16,
    pub payload: serde_json::Value,
    /// `None` runs once.
    pub interval: Option<Duration>,
    pub first_run_at: UnixMillis,
}

/// A stored schedule row.
#[derive(Debug, Clone, PartialEq)]
pub struct ScheduledJob {
    pub schedule_key: String,
    pub queue: Queue,
    pub job_type: String,
    pub schema_version: u16,
    pub payload: serde_json::Value,
    pub interval: Option<Duration>,
    pub next_run_at: UnixMillis,
}

fn query_err(message: impl Into<String>) -> StorageError {
    StorageError::Query(message.into())
}

fn interval_ms(spec: &ScheduleSpec) -> Option<i64> {
    spec.interval
        .map(|d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX))
}

/// Inserts or replaces a schedule (payload, interval and next run). Keeps the `enabled` flag of
/// an existing row.
pub async fn upsert(
    db: &Database,
    spec: &ScheduleSpec,
    now: UnixMillis,
) -> Result<(), StorageError> {
    let mut conn = db.pool().acquire().await?;
    upsert_in(&mut conn, spec, now).await
}

/// [`upsert`] inside the caller's transaction.
pub async fn upsert_in(
    conn: &mut Connection,
    spec: &ScheduleSpec,
    now: UnixMillis,
) -> Result<(), StorageError> {
    sqlx::query(
        "INSERT INTO scheduled_jobs \
         (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at) \
         VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8) \
         ON CONFLICT(schedule_key) DO UPDATE SET queue = excluded.queue, job_type = excluded.job_type, \
         schema_version = excluded.schema_version, payload = excluded.payload, \
         interval_ms = excluded.interval_ms, next_run_at = excluded.next_run_at, updated_at = excluded.updated_at",
    )
    .bind(&spec.schedule_key)
    .bind(spec.queue.stream_suffix())
    .bind(&spec.job_type)
    .bind(i64::from(spec.schema_version))
    .bind(spec.payload.to_string())
    .bind(interval_ms(spec))
    .bind(spec.first_run_at.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    Ok(())
}

/// Inserts a schedule only when its key is free, inside the caller's transaction. Returns
/// whether a row was written; an existing row (and its next run time) is left alone.
pub async fn insert_if_absent_in(
    conn: &mut Connection,
    spec: &ScheduleSpec,
    now: UnixMillis,
) -> Result<bool, StorageError> {
    let result = sqlx::query(
        "INSERT INTO scheduled_jobs \
         (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at) \
         VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8) ON CONFLICT(schedule_key) DO NOTHING",
    )
    .bind(&spec.schedule_key)
    .bind(spec.queue.stream_suffix())
    .bind(&spec.job_type)
    .bind(i64::from(spec.schema_version))
    .bind(spec.payload.to_string())
    .bind(interval_ms(spec))
    .bind(spec.first_run_at.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    Ok(result.rows_affected() > 0)
}

/// Keys that start with `prefix` (matched literally), in byte order. Runs in the caller's
/// transaction.
pub async fn keys_with_prefix_in(
    conn: &mut Connection,
    prefix: &str,
) -> Result<Vec<String>, StorageError> {
    // `left` compares the stored text with the prefix, so `%` and `_` in a prefix are literal.
    // `COLLATE "C"` keeps SQLite's bytewise order whatever the database collation is.
    let keys: Vec<String> = sqlx::query_scalar(
        "SELECT schedule_key FROM scheduled_jobs WHERE left(schedule_key, length($1)) = $1 \
         ORDER BY schedule_key COLLATE \"C\"",
    )
    .bind(prefix)
    .fetch_all(&mut *conn)
    .await?;
    Ok(keys)
}

pub async fn set_enabled(
    db: &Database,
    key: &str,
    enabled: bool,
    now: UnixMillis,
) -> Result<(), StorageError> {
    sqlx::query("UPDATE scheduled_jobs SET enabled = $1, updated_at = $2 WHERE schedule_key = $3")
        .bind(i64::from(enabled))
        .bind(now.as_i64())
        .bind(key)
        .execute(db.pool())
        .await?;
    Ok(())
}

pub async fn remove(db: &Database, key: &str) -> Result<(), StorageError> {
    sqlx::query("DELETE FROM scheduled_jobs WHERE schedule_key = $1")
        .bind(key)
        .execute(db.pool())
        .await?;
    Ok(())
}

/// Enabled rows with `next_run_at <= now`, oldest first. Runs in the caller's transaction.
pub async fn due(
    conn: &mut Connection,
    now: UnixMillis,
    limit: u32,
) -> Result<Vec<ScheduledJob>, StorageError> {
    due_in(conn, now, limit, &Queue::ALL).await
}

/// Like [`due`], restricted to schedules for `queues`, so held-back queues cannot fill the limit.
/// The read takes no row locks: [`get_enabled`] guards the commit.
pub async fn due_in(
    conn: &mut Connection,
    now: UnixMillis,
    limit: u32,
    queues: &[Queue],
) -> Result<Vec<ScheduledJob>, StorageError> {
    if queues.is_empty() {
        return Ok(Vec::new());
    }
    let names: Vec<&str> = queues.iter().map(|q| q.stream_suffix()).collect();
    let rows = sqlx::query(
        "SELECT schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at \
         FROM scheduled_jobs WHERE enabled = 1 AND next_run_at <= $1 AND queue = ANY($2) \
         ORDER BY next_run_at, schedule_key COLLATE \"C\" LIMIT $3",
    )
    .bind(now.as_i64())
    .bind(names)
    .bind(i64::from(limit))
    .fetch_all(&mut *conn)
    .await?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let key: String = row.try_get("schedule_key")?;
        match decode_row(&row) {
            Ok(job) => out.push(job),
            Err(error) => {
                // A schedule that can never decode must not block the others every tick.
                tracing::error!(schedule_key = %key, %error, "undecodable schedule disabled");
                sqlx::query("UPDATE scheduled_jobs SET enabled = 0 WHERE schedule_key = $1")
                    .bind(&key)
                    .execute(&mut *conn)
                    .await?;
            }
        }
    }
    Ok(out)
}

fn decode_row(row: &sqlx::postgres::PgRow) -> Result<ScheduledJob, StorageError> {
    let queue_name: String = row.try_get("queue")?;
    let queue = Queue::from_suffix(&queue_name)
        .ok_or_else(|| query_err("unknown queue in schedule row"))?;
    let payload_json: String = row.try_get("payload")?;
    let payload = serde_json::from_str(&payload_json)
        .map_err(|e| query_err(format!("bad schedule payload: {e}")))?;
    let schema: i64 = row.try_get("schema_version")?;
    let interval_ms: Option<i64> = row.try_get("interval_ms")?;
    Ok(ScheduledJob {
        schedule_key: row.try_get("schedule_key")?,
        queue,
        job_type: row.try_get("job_type")?,
        schema_version: u16::try_from(schema)
            .map_err(|_| query_err("schema version out of range"))?,
        payload,
        interval: interval_ms
            .and_then(|ms| u64::try_from(ms).ok())
            .map(Duration::from_millis),
        next_run_at: UnixMillis(row.try_get("next_run_at")?),
    })
}

/// The enabled schedule stored under `key` right now, read inside the caller's transaction. The
/// row stays locked until that transaction ends, so a concurrent scheduler waits and then sees
/// the change.
pub async fn get_enabled(
    conn: &mut Connection,
    key: &str,
) -> Result<Option<ScheduledJob>, StorageError> {
    let row = sqlx::query(
        "SELECT schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at \
         FROM scheduled_jobs WHERE schedule_key = $1 AND enabled = 1 FOR UPDATE",
    )
    .bind(key)
    .fetch_optional(&mut *conn)
    .await?;
    row.map(|row| decode_row(&row)).transpose()
}

/// Changes the interval of an existing schedule and leaves its next run time alone.
pub async fn set_interval_in(
    conn: &mut Connection,
    key: &str,
    interval: Option<Duration>,
) -> Result<(), StorageError> {
    let interval_ms = interval.map(|d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX));
    sqlx::query("UPDATE scheduled_jobs SET interval_ms = $1 WHERE schedule_key = $2")
        .bind(interval_ms)
        .bind(key)
        .execute(&mut *conn)
        .await?;
    Ok(())
}

/// Sets the next run time. Runs in the caller's transaction.
pub async fn advance(
    conn: &mut Connection,
    key: &str,
    next_run_at: UnixMillis,
) -> Result<(), StorageError> {
    sqlx::query("UPDATE scheduled_jobs SET next_run_at = $1 WHERE schedule_key = $2")
        .bind(next_run_at.as_i64())
        .bind(key)
        .execute(&mut *conn)
        .await?;
    Ok(())
}

/// Removes a schedule inside the caller's transaction (one-shot rows after firing).
pub async fn remove_in_tx(conn: &mut Connection, key: &str) -> Result<(), StorageError> {
    sqlx::query("DELETE FROM scheduled_jobs WHERE schedule_key = $1")
        .bind(key)
        .execute(&mut *conn)
        .await?;
    Ok(())
}

pub async fn count_enabled(db: &Database) -> Result<u64, StorageError> {
    let n: i64 = sqlx::query("SELECT count(*) FROM scheduled_jobs WHERE enabled = 1")
        .fetch_one(db.pool())
        .await?
        .try_get(0)?;
    Ok(u64::try_from(n).unwrap_or(0))
}
