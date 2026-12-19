//! Writes and reads for the history collection job. Callers pass the connection of their own
//! transaction.

use kernel::{BaselineView, UnixMillis};
use platform_storage::Connection;

use crate::domain::{HistoryDayInput, UnixDay};
use crate::MarketError;

/// One stored day with its order count.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HistoryRow {
    pub day: UnixDay,
    pub average: kernel::Isk,
    pub volume: u64,
    pub order_count: u32,
}

/// The cache window of the stored history of a subscription.
pub(crate) async fn expires_at(conn: &mut Connection, id: i64) -> Result<Option<i64>, MarketError> {
    let row: Option<(Option<i64>,)> = sqlx::query_as(
        "SELECT expires_at FROM market_data_history_state WHERE subscription_id = $1",
    )
    .bind(id)
    .fetch_optional(&mut *conn)
    .await?;
    Ok(row.and_then(|r| r.0))
}

pub(crate) async fn etag(conn: &mut Connection, id: i64) -> Result<Option<String>, MarketError> {
    let row: Option<(Option<String>,)> =
        sqlx::query_as("SELECT etag FROM market_data_history_state WHERE subscription_id = $1")
            .bind(id)
            .fetch_optional(&mut *conn)
            .await?;
    Ok(row.and_then(|r| r.0))
}

/// Records a fetch. On a `304` pass `etag = None` to keep the stored one.
pub(crate) async fn put_state(
    conn: &mut Connection,
    id: i64,
    etag: Option<&str>,
    expires_at: Option<UnixMillis>,
    fetched_at: UnixMillis,
) -> Result<(), MarketError> {
    sqlx::query(
        "INSERT INTO market_data_history_state (subscription_id, etag, expires_at, fetched_at)
         VALUES ($1, $2, $3, $4)
         ON CONFLICT (subscription_id) DO UPDATE SET etag = COALESCE(excluded.etag, market_data_history_state.etag),
             expires_at = COALESCE(excluded.expires_at, market_data_history_state.expires_at),
             fetched_at = excluded.fetched_at",
    )
    .bind(id)
    .bind(etag)
    .bind(expires_at.map(UnixMillis::as_i64))
    .bind(fetched_at.as_i64())
    .execute(&mut *conn)
    .await?;
    Ok(())
}

pub(crate) async fn upsert_days(
    conn: &mut Connection,
    id: i64,
    days: &[HistoryRow],
) -> Result<(), MarketError> {
    for d in days {
        sqlx::query(
            "INSERT INTO market_data_history (subscription_id, day, average, volume, order_count)
             VALUES ($1, $2, $3, $4, $5)
             ON CONFLICT (subscription_id, day) DO UPDATE SET average = excluded.average,
                 volume = excluded.volume, order_count = excluded.order_count",
        )
        .bind(id)
        .bind(i64::from(d.day.0))
        .bind(d.average.hundredths())
        .bind(i64::try_from(d.volume).unwrap_or(i64::MAX))
        .bind(i64::from(d.order_count))
        .execute(&mut *conn)
        .await?;
    }
    Ok(())
}

/// Stored days from `first_day` on.
pub(crate) async fn days_from(
    conn: &mut Connection,
    id: i64,
    first_day: i64,
) -> Result<Vec<HistoryDayInput>, MarketError> {
    let rows: Vec<(i64, i64, i64)> = sqlx::query_as(
        "SELECT day, average, volume FROM market_data_history
         WHERE subscription_id = $1 AND day >= $2 ORDER BY day",
    )
    .bind(id)
    .bind(first_day)
    .fetch_all(&mut *conn)
    .await?;
    Ok(rows
        .into_iter()
        .filter_map(|(day, average, volume)| {
            Some(HistoryDayInput {
                day: UnixDay(i32::try_from(day).ok()?),
                average: kernel::Isk::from_hundredths(average),
                volume: u64::try_from(volume).ok()?,
            })
        })
        .collect())
}

/// Replaces all baselines of a subscription with `baselines`.
pub(crate) async fn replace_baselines(
    conn: &mut Connection,
    id: i64,
    baselines: &[BaselineView],
    computed_at: UnixMillis,
) -> Result<(), MarketError> {
    sqlx::query("DELETE FROM market_data_baselines WHERE subscription_id = $1")
        .bind(id)
        .execute(&mut *conn)
        .await?;
    for b in baselines {
        sqlx::query(
            "INSERT INTO market_data_baselines
             (subscription_id, window_days, average, days_used, total_volume, computed_at)
             VALUES ($1, $2, $3, $4, $5, $6)",
        )
        .bind(id)
        .bind(i64::from(b.window_days))
        .bind(b.average.hundredths())
        .bind(i64::from(b.days_used))
        .bind(i64::try_from(b.total_volume).unwrap_or(i64::MAX))
        .bind(computed_at.as_i64())
        .execute(&mut *conn)
        .await?;
    }
    Ok(())
}
