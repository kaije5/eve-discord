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

/// Creates the subscription if needed and returns its id.
pub(crate) async fn ensure(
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
        "SELECT id FROM market_data_subscriptions WHERE region_id = ? AND type_id = ?",
    )
    .bind(region)
    .bind(type_id)
    .fetch_one(&mut *conn)
    .await?;
    Ok(id)
}

/// Points `holder` at `subscription`. Returns the subscription it held before, if any.
pub(crate) async fn put_holder(
    conn: &mut Connection,
    holder: &str,
    subscription: i64,
    now: UnixMillis,
) -> Result<Option<i64>, MarketError> {
    let before: Option<i64> = sqlx::query_scalar(
        "SELECT subscription_id FROM market_data_demand_holders WHERE holder = ?",
    )
    .bind(holder)
    .fetch_optional(&mut *conn)
    .await?;
    sqlx::query(
        "INSERT INTO market_data_demand_holders (holder, subscription_id, created_at)
         VALUES (?, ?, ?)
         ON CONFLICT (holder) DO UPDATE SET subscription_id = excluded.subscription_id",
    )
    .bind(holder)
    .bind(subscription)
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    Ok(before)
}

/// Removes `holder`. Returns the subscription it held, if any.
pub(crate) async fn delete_holder(
    conn: &mut Connection,
    holder: &str,
) -> Result<Option<i64>, MarketError> {
    Ok(sqlx::query_scalar(
        "DELETE FROM market_data_demand_holders WHERE holder = ? RETURNING subscription_id",
    )
    .bind(holder)
    .fetch_optional(&mut *conn)
    .await?)
}

/// Holder keys that start with `prefix` (compared literally, no wildcards).
pub(crate) async fn holders_with_prefix(
    conn: &mut Connection,
    prefix: &str,
) -> Result<Vec<String>, MarketError> {
    Ok(sqlx::query_scalar(
        "SELECT holder FROM market_data_demand_holders WHERE substr(holder, 1, length(?1)) = ?1
         ORDER BY holder",
    )
    .bind(prefix)
    .fetch_all(&mut *conn)
    .await?)
}

/// Sets the stored demand of `subscription` to its holder count and returns it.
pub(crate) async fn recount(conn: &mut Connection, subscription: i64) -> Result<i64, MarketError> {
    Ok(sqlx::query_scalar(
        "UPDATE market_data_subscriptions SET demand =
             (SELECT COUNT(*) FROM market_data_demand_holders WHERE subscription_id = ?1)
         WHERE id = ?1 RETURNING demand",
    )
    .bind(subscription)
    .fetch_one(&mut *conn)
    .await?)
}

/// The market of a subscription id.
pub(crate) async fn market_of(
    conn: &mut Connection,
    subscription: i64,
) -> Result<MarketId, MarketError> {
    let (region, type_id): (i64, i64) =
        sqlx::query_as("SELECT region_id, type_id FROM market_data_subscriptions WHERE id = ?")
            .bind(subscription)
            .fetch_one(&mut *conn)
            .await?;
    to_market(region, type_id)
}

fn to_market(region: i64, type_id: i64) -> Result<MarketId, MarketError> {
    let bad = || MarketError::Storage("subscription row out of range".into());
    Ok(MarketId {
        region: RegionId::new(u32::try_from(region).map_err(|_| bad())?),
        type_id: TypeId::new(u32::try_from(type_id).map_err(|_| bad())?),
    })
}

/// Every subscription as `(id, market, demand)`.
pub(crate) async fn all(conn: &mut Connection) -> Result<Vec<(i64, MarketId, i64)>, MarketError> {
    let rows: Vec<(i64, i64, i64, i64)> = sqlx::query_as(
        "SELECT id, region_id, type_id, demand FROM market_data_subscriptions ORDER BY id",
    )
    .fetch_all(&mut *conn)
    .await?;
    rows.into_iter()
        .map(|(id, region, type_id, demand)| Ok((id, to_market(region, type_id)?, demand)))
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
