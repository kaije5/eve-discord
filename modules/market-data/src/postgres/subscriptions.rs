use kernel::{MarketId, RegionId, TypeId, UnixMillis};
use platform_storage::Connection;

use crate::MarketError;

pub(crate) async fn region_exists(
    conn: &mut Connection,
    region: RegionId,
) -> Result<bool, MarketError> {
    Ok(
        sqlx::query_scalar(
            "SELECT EXISTS (SELECT 1 FROM market_data_regions WHERE region_id = $1)",
        )
        .bind(i64::from(region.get()))
        .fetch_one(&mut *conn)
        .await?,
    )
}

pub(crate) async fn type_marketable(
    conn: &mut Connection,
    type_id: TypeId,
) -> Result<bool, MarketError> {
    Ok(sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM market_data_types WHERE type_id = $1 AND marketable = 1)",
    )
    .bind(i64::from(type_id.get()))
    .fetch_one(&mut *conn)
    .await?)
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
        "INSERT INTO market_data_subscriptions (region_id, type_id, demand, created_at)
         VALUES ($1, $2, 0, $3) ON CONFLICT (region_id, type_id) DO NOTHING",
    )
    .bind(region)
    .bind(type_id)
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    let id: i64 = sqlx::query_scalar(
        "SELECT id FROM market_data_subscriptions WHERE region_id = $1 AND type_id = $2",
    )
    .bind(region)
    .bind(type_id)
    .fetch_one(&mut *conn)
    .await?;
    Ok(id)
}

/// Locks the subscription rows in ascending id order. Every writer of `demand` or of the
/// schedules of a subscription takes this lock before it counts holders, so two concurrent
/// holds or releases cannot both store a stale count. One statement per row keeps the order.
pub(crate) async fn lock(conn: &mut Connection, ids: &[i64]) -> Result<(), MarketError> {
    let mut ids = ids.to_vec();
    ids.sort_unstable();
    ids.dedup();
    for id in ids {
        sqlx::query("SELECT id FROM market_data_subscriptions WHERE id = $1 FOR UPDATE")
            .bind(id)
            .fetch_optional(&mut *conn)
            .await?;
    }
    Ok(())
}

/// Serialises every writer of one holder key, including when its row does not exist yet (a row
/// lock cannot lock a missing row). Take it before reading the holder's current subscription.
pub(crate) async fn lock_holder(conn: &mut Connection, holder: &str) -> Result<(), MarketError> {
    sqlx::query("SELECT pg_advisory_xact_lock(hashtextextended('market-data:holder:' || $1, 0))")
        .bind(holder)
        .execute(&mut *conn)
        .await?;
    Ok(())
}

/// Orders subscription creation against `reconcile`: a hold takes this lock shared, a reconcile
/// takes it exclusive, so a reconcile never runs while a new subscription can still appear and
/// commit between its reads.
pub(crate) async fn lock_creation(
    conn: &mut Connection,
    exclusive: bool,
) -> Result<(), MarketError> {
    let sql = if exclusive {
        "SELECT pg_advisory_xact_lock(hashtextextended('market-data:subscriptions', 0))"
    } else {
        "SELECT pg_advisory_xact_lock_shared(hashtextextended('market-data:subscriptions', 0))"
    };
    sqlx::query(sql).execute(&mut *conn).await?;
    Ok(())
}

/// The subscription `holder` holds now, locking the holder row so a concurrent move of the same
/// holder waits.
pub(crate) async fn holder_subscription(
    conn: &mut Connection,
    holder: &str,
) -> Result<Option<i64>, MarketError> {
    Ok(sqlx::query_scalar(
        "SELECT subscription_id FROM market_data_demand_holders WHERE holder = $1 FOR UPDATE",
    )
    .bind(holder)
    .fetch_optional(&mut *conn)
    .await?)
}

/// Points `holder` at `subscription`. The caller holds the row locks.
pub(crate) async fn put_holder(
    conn: &mut Connection,
    holder: &str,
    subscription: i64,
    now: UnixMillis,
) -> Result<(), MarketError> {
    sqlx::query(
        "INSERT INTO market_data_demand_holders (holder, subscription_id, created_at)
         VALUES ($1, $2, $3)
         ON CONFLICT (holder) DO UPDATE SET subscription_id = excluded.subscription_id",
    )
    .bind(holder)
    .bind(subscription)
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    Ok(())
}

/// Removes `holder`. Returns the subscription it held, if any.
pub(crate) async fn delete_holder(
    conn: &mut Connection,
    holder: &str,
) -> Result<Option<i64>, MarketError> {
    Ok(sqlx::query_scalar(
        "DELETE FROM market_data_demand_holders WHERE holder = $1 RETURNING subscription_id",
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
        "SELECT holder FROM market_data_demand_holders WHERE starts_with(holder, $1)
         ORDER BY holder COLLATE \"C\"",
    )
    .bind(prefix)
    .fetch_all(&mut *conn)
    .await?)
}

/// Sets the stored demand of `subscription` to its holder count and returns it.
pub(crate) async fn recount(conn: &mut Connection, subscription: i64) -> Result<i64, MarketError> {
    Ok(sqlx::query_scalar(
        "UPDATE market_data_subscriptions SET demand =
             (SELECT COUNT(*) FROM market_data_demand_holders WHERE subscription_id = $1)
         WHERE id = $1 RETURNING demand",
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
        sqlx::query_as("SELECT region_id, type_id FROM market_data_subscriptions WHERE id = $1")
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

/// Every subscription as `(id, market, demand)`, locked until the transaction ends so that a
/// concurrent hold cannot change demand or schedules while they are reconciled.
pub(crate) async fn all(conn: &mut Connection) -> Result<Vec<(i64, MarketId, i64)>, MarketError> {
    let rows: Vec<(i64, i64, i64, i64)> = sqlx::query_as(
        "SELECT id, region_id, type_id, demand FROM market_data_subscriptions ORDER BY id FOR UPDATE",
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
        "SELECT id FROM market_data_subscriptions WHERE region_id = $1 AND type_id = $2",
    )
    .bind(i64::from(market.region.get()))
    .bind(i64::from(market.type_id.get()))
    .fetch_optional(&mut *conn)
    .await?)
}
