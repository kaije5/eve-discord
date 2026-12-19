//! Writes for the order collection job. Callers pass the connection of their own transaction.

use kernel::{MarketId, RegionId, TypeId, UnixMillis};
use platform_storage::Connection;

use crate::domain::{LocationBest, LocationLadder};
use crate::MarketError;

/// The stored header of a market's latest snapshot.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct SnapshotHead {
    pub observed_at: i64,
    pub etag: Option<String>,
    pub expires_at: Option<i64>,
}

/// A snapshot to store.
pub(crate) struct NewSnapshot {
    pub observed_at: UnixMillis,
    pub fetched_at: UnixMillis,
    pub etag: Option<String>,
    pub expires_at: Option<UnixMillis>,
    pub order_count: usize,
}

/// The market and demand of subscription `id`, or `None` when it does not exist.
pub(crate) async fn subscription(
    conn: &mut Connection,
    id: i64,
) -> Result<Option<(MarketId, i64)>, MarketError> {
    let row: Option<(i64, i64, i64)> = sqlx::query_as(
        "SELECT region_id, type_id, demand FROM market_data_subscriptions WHERE id = $1",
    )
    .bind(id)
    .fetch_optional(&mut *conn)
    .await?;
    row.map(|(region, type_id, demand)| {
        let bad = || MarketError::Storage("subscription row out of range".into());
        Ok((
            MarketId {
                region: RegionId::new(u32::try_from(region).map_err(|_| bad())?),
                type_id: TypeId::new(u32::try_from(type_id).map_err(|_| bad())?),
            },
            demand,
        ))
    })
    .transpose()
}

/// Locks the subscription row so that two collections of one market, or a collection and a
/// release, run one after the other. Take it first, before reading what the write depends on.
pub(crate) async fn lock_subscription(conn: &mut Connection, id: i64) -> Result<(), MarketError> {
    sqlx::query("SELECT id FROM market_data_subscriptions WHERE id = $1 FOR NO KEY UPDATE")
        .bind(id)
        .fetch_optional(&mut *conn)
        .await?;
    Ok(())
}

pub(crate) async fn snapshot_head(
    conn: &mut Connection,
    id: i64,
) -> Result<Option<SnapshotHead>, MarketError> {
    let row: Option<(i64, Option<String>, Option<i64>)> = sqlx::query_as(
        "SELECT observed_at, etag, expires_at FROM market_data_snapshots WHERE subscription_id = $1",
    )
    .bind(id)
    .fetch_optional(&mut *conn)
    .await?;
    Ok(row.map(|(observed_at, etag, expires_at)| SnapshotHead {
        observed_at,
        etag,
        expires_at,
    }))
}

/// A `304`: only the fetch time and cache window move.
pub(crate) async fn touch_snapshot(
    conn: &mut Connection,
    id: i64,
    fetched_at: UnixMillis,
    expires_at: Option<UnixMillis>,
) -> Result<(), MarketError> {
    sqlx::query(
        "UPDATE market_data_snapshots SET fetched_at = $1, expires_at = COALESCE($2, expires_at)
         WHERE subscription_id = $3",
    )
    .bind(fetched_at.as_i64())
    .bind(expires_at.map(UnixMillis::as_i64))
    .bind(id)
    .execute(&mut *conn)
    .await?;
    Ok(())
}

/// Replaces the snapshot header and its location rows.
pub(crate) async fn store_snapshot(
    conn: &mut Connection,
    id: i64,
    snapshot: &NewSnapshot,
    rows: &[LocationBest],
    ladders: &[LocationLadder],
) -> Result<(), MarketError> {
    sqlx::query(
        "INSERT INTO market_data_snapshots
         (subscription_id, observed_at, fetched_at, etag, expires_at, order_count, levels_stored)
         VALUES ($1, $2, $3, $4, $5, $6, 1)
         ON CONFLICT (subscription_id) DO UPDATE SET observed_at = excluded.observed_at,
             fetched_at = excluded.fetched_at, etag = excluded.etag,
             expires_at = excluded.expires_at, order_count = excluded.order_count,
             levels_stored = 1",
    )
    .bind(id)
    .bind(snapshot.observed_at.as_i64())
    .bind(snapshot.fetched_at.as_i64())
    .bind(&snapshot.etag)
    .bind(snapshot.expires_at.map(UnixMillis::as_i64))
    .bind(i64::try_from(snapshot.order_count).unwrap_or(i64::MAX))
    .execute(&mut *conn)
    .await?;
    sqlx::query("DELETE FROM market_data_snapshot_locations WHERE subscription_id = $1")
        .bind(id)
        .execute(&mut *conn)
        .await?;
    sqlx::query("DELETE FROM market_data_snapshot_levels WHERE subscription_id = $1")
        .bind(id)
        .execute(&mut *conn)
        .await?;
    for row in rows {
        sqlx::query(
            "INSERT INTO market_data_snapshot_locations
             (subscription_id, location_id, best_sell, sell_volume, best_buy, buy_volume)
             VALUES ($1, $2, $3, $4, $5, $6)",
        )
        .bind(id)
        .bind(i64::try_from(row.location_id).unwrap_or(i64::MAX))
        .bind(row.best_sell.map(kernel::Isk::hundredths))
        .bind(i64::try_from(row.sell_volume).unwrap_or(i64::MAX))
        .bind(row.best_buy.map(kernel::Isk::hundredths))
        .bind(i64::try_from(row.buy_volume).unwrap_or(i64::MAX))
        .execute(&mut *conn)
        .await?;
    }
    for ladder in ladders {
        let location = i64::try_from(ladder.location_id).unwrap_or(i64::MAX);
        sqlx::query(
            "UPDATE market_data_snapshot_locations SET asks_truncated = $1, bids_truncated = $2
             WHERE subscription_id = $3 AND location_id = $4",
        )
        .bind(i64::from(ladder.asks_truncated))
        .bind(i64::from(ladder.bids_truncated))
        .bind(id)
        .bind(location)
        .execute(&mut *conn)
        .await?;
        for (side, levels) in [("ask", &ladder.asks), ("bid", &ladder.bids)] {
            for (rank, level) in levels.iter().enumerate() {
                sqlx::query(
                    "INSERT INTO market_data_snapshot_levels
                     (subscription_id, location_id, side, rank, price, volume)
                     VALUES ($1, $2, $3, $4, $5, $6)",
                )
                .bind(id)
                .bind(location)
                .bind(side)
                .bind(i64::try_from(rank).unwrap_or(i64::MAX))
                .bind(level.price.hundredths())
                .bind(i64::try_from(level.volume).unwrap_or(i64::MAX))
                .execute(&mut *conn)
                .await?;
            }
        }
    }
    Ok(())
}
