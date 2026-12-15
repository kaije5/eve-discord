use kernel::{BaselineView, Isk, UnixMillis};
use platform_storage::Connection;

use crate::domain::LocationBest;
use crate::MarketError;

/// The latest complete order snapshot of a market.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredSnapshot {
    pub observed_at: UnixMillis,
    pub fetched_at: UnixMillis,
    pub locations: Vec<LocationBest>,
}

/// `(location_id, best_sell, sell_volume, best_buy, buy_volume)` as stored.
type LocationRow = (i64, Option<i64>, i64, Option<i64>, i64);

fn isk(value: Option<i64>) -> Option<Isk> {
    value.map(Isk::from_hundredths)
}

fn volume(value: i64) -> u64 {
    u64::try_from(value).unwrap_or(0)
}

pub(crate) async fn snapshot(
    conn: &mut Connection,
    subscription_id: i64,
) -> Result<Option<StoredSnapshot>, MarketError> {
    let head: Option<(i64, i64)> = sqlx::query_as(
        "SELECT observed_at, fetched_at FROM market_data_snapshots WHERE subscription_id = ?",
    )
    .bind(subscription_id)
    .fetch_optional(&mut *conn)
    .await?;
    let Some((observed_at, fetched_at)) = head else {
        return Ok(None);
    };
    let rows: Vec<LocationRow> = sqlx::query_as(
        "SELECT location_id, best_sell, sell_volume, best_buy, buy_volume
         FROM market_data_snapshot_locations WHERE subscription_id = ? ORDER BY location_id",
    )
    .bind(subscription_id)
    .fetch_all(&mut *conn)
    .await?;
    let locations = rows
        .into_iter()
        .map(
            |(location, sell, sell_volume, buy, buy_volume)| LocationBest {
                location_id: u64::try_from(location).unwrap_or(0),
                best_sell: isk(sell),
                sell_volume: volume(sell_volume),
                best_buy: isk(buy),
                buy_volume: volume(buy_volume),
            },
        )
        .collect();
    Ok(Some(StoredSnapshot {
        observed_at: UnixMillis(observed_at),
        fetched_at: UnixMillis(fetched_at),
        locations,
    }))
}

pub(crate) async fn baseline(
    conn: &mut Connection,
    subscription_id: i64,
    window_days: u32,
) -> Result<Option<BaselineView>, MarketError> {
    let row: Option<(i64, i64, i64)> = sqlx::query_as(
        "SELECT average, days_used, total_volume FROM market_data_baselines
         WHERE subscription_id = ? AND window_days = ?",
    )
    .bind(subscription_id)
    .bind(i64::from(window_days))
    .fetch_optional(&mut *conn)
    .await?;
    Ok(row.map(|(average, days_used, total_volume)| BaselineView {
        average: Isk::from_hundredths(average),
        days_used: u32::try_from(days_used).unwrap_or(0),
        total_volume: volume(total_volume),
        window_days,
    }))
}
