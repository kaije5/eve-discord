use kernel::{MarketId, RegionId, TypeId, UnixMillis};
use platform_storage::Connection;

use crate::MarketError;

pub(crate) async fn region_exists(
    conn: &mut Connection,
    region: RegionId,
) -> Result<bool, MarketError> {
    let found: Option<i64> =
        sqlx::query_scalar("SELECT 1 FROM market_data_regions WHERE region_id = ?")
            .bind(i64::from(region.get()))
            .fetch_optional(&mut *conn)
            .await?;
    Ok(found.is_some())
}

pub(crate) async fn type_marketable(
    conn: &mut Connection,
    type_id: TypeId,
) -> Result<bool, MarketError> {
    let found: Option<i64> =
        sqlx::query_scalar("SELECT 1 FROM market_data_types WHERE type_id = ? AND marketable = 1")
            .bind(i64::from(type_id.get()))
            .fetch_optional(&mut *conn)
            .await?;
    Ok(found.is_some())
}

/// Creates the subscription if needed and raises its demand by one. Returns its id.
pub(crate) async fn raise_demand(
    conn: &mut Connection,
    market: MarketId,
    now: UnixMillis,
) -> Result<i64, MarketError> {
    let (region, type_id) = (
        i64::from(market.region.get()),
        i64::from(market.type_id.get()),
    );
    sqlx::query(
        "INSERT OR IGNORE INTO market_data_subscriptions (region_id, type_id, demand, created_at)
         VALUES (?, ?, 0, ?)",
    )
    .bind(region)
    .bind(type_id)
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    let id: i64 = sqlx::query_scalar(
        "UPDATE market_data_subscriptions SET demand = demand + 1
         WHERE region_id = ? AND type_id = ? RETURNING id",
    )
    .bind(region)
    .bind(type_id)
    .fetch_one(&mut *conn)
    .await?;
    Ok(id)
}

/// Lowers demand by one, never below zero. `None` when the market has no subscription;
/// otherwise `(id, demand_after)`.
pub(crate) async fn lower_demand(
    conn: &mut Connection,
    market: MarketId,
) -> Result<Option<(i64, i64)>, MarketError> {
    let row: Option<(i64, i64)> = sqlx::query_as(
        "UPDATE market_data_subscriptions SET demand = MAX(demand - 1, 0)
         WHERE region_id = ? AND type_id = ? RETURNING id, demand",
    )
    .bind(i64::from(market.region.get()))
    .bind(i64::from(market.type_id.get()))
    .fetch_optional(&mut *conn)
    .await?;
    Ok(row)
}

/// Every subscription as `(id, market, demand)`.
pub(crate) async fn all(conn: &mut Connection) -> Result<Vec<(i64, MarketId, i64)>, MarketError> {
    let rows: Vec<(i64, i64, i64, i64)> = sqlx::query_as(
        "SELECT id, region_id, type_id, demand FROM market_data_subscriptions ORDER BY id",
    )
    .fetch_all(&mut *conn)
    .await?;
    rows.into_iter()
        .map(|(id, region, type_id, demand)| {
            let bad = || MarketError::Storage("subscription row out of range".into());
            Ok((
                id,
                MarketId {
                    region: RegionId::new(u32::try_from(region).map_err(|_| bad())?),
                    type_id: TypeId::new(u32::try_from(type_id).map_err(|_| bad())?),
                },
                demand,
            ))
        })
        .collect()
}

pub(crate) async fn find_id(
    conn: &mut Connection,
    market: MarketId,
) -> Result<Option<i64>, MarketError> {
    Ok(sqlx::query_scalar(
        "SELECT id FROM market_data_subscriptions WHERE region_id = ? AND type_id = ?",
    )
    .bind(i64::from(market.region.get()))
    .bind(i64::from(market.type_id.get()))
    .fetch_optional(&mut *conn)
    .await?)
}
