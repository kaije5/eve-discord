//! `kernel::MarketDepth`: the stored price ladders of a station's market (ADR 0031).

use futures_util::future::BoxFuture;
use kernel::{
    DepthLevel, DepthQuote, DepthState, MarketDepth, MarketId, PortError, TypeId, UnixMillis,
};
use platform_storage::Connection;

use crate::domain::freshness;
use crate::postgres::{search, subscriptions};
use crate::{MarketError, MarketReader};

fn to_u64(value: i64) -> u64 {
    u64::try_from(value).unwrap_or(0)
}

/// `(side, price, volume)` of one stored level.
type LevelRow = (String, i64, i64);

/// The snapshot time, the levels and the truncation flags of one location.
type StoredLevels = (UnixMillis, Vec<LevelRow>, bool, bool);

async fn stored_levels(
    conn: &mut Connection,
    subscription_id: i64,
    location_id: i64,
) -> Result<Option<StoredLevels>, MarketError> {
    let head: Option<(i64, i64)> = sqlx::query_as(
        "SELECT observed_at, levels_stored FROM market_data_snapshots WHERE subscription_id = $1",
    )
    .bind(subscription_id)
    .fetch_optional(&mut *conn)
    .await?;
    // A snapshot written before depth existed has no levels: it is not an empty book.
    let Some((observed_at, 1)) = head else {
        return Ok(None);
    };
    let flags: Option<(i64, i64)> = sqlx::query_as(
        "SELECT asks_truncated, bids_truncated FROM market_data_snapshot_locations
         WHERE subscription_id = $1 AND location_id = $2",
    )
    .bind(subscription_id)
    .bind(location_id)
    .fetch_optional(&mut *conn)
    .await?;
    let rows: Vec<LevelRow> = sqlx::query_as(
        "SELECT side, price, volume FROM market_data_snapshot_levels
         WHERE subscription_id = $1 AND location_id = $2 ORDER BY side COLLATE \"C\", rank",
    )
    .bind(subscription_id)
    .bind(location_id)
    .fetch_all(&mut *conn)
    .await?;
    let (asks_truncated, bids_truncated) = flags.map_or((false, false), |(a, b)| (a == 1, b == 1));
    Ok(Some((
        UnixMillis(observed_at),
        rows,
        asks_truncated,
        bids_truncated,
    )))
}

impl MarketReader {
    async fn depth_of(&self, location_id: u64, type_id: TypeId) -> Result<DepthQuote, MarketError> {
        let Some(station) = search::station(&self.db, location_id).await? else {
            return Ok(DepthQuote::without_prices(DepthState::UnknownLocation));
        };
        let Ok(location) = i64::try_from(location_id) else {
            return Ok(DepthQuote::without_prices(DepthState::UnknownLocation));
        };
        let market = MarketId {
            region: station.region_id,
            type_id,
        };
        // One read transaction: the head, the flags and the levels belong to one snapshot.
        let mut tx = crate::postgres::read::begin_read(&self.db).await?;
        let Some(id) = subscriptions::find_id(&mut tx, market).await? else {
            return Ok(DepthQuote::without_prices(DepthState::NotCollected));
        };
        let Some((observed_at, rows, asks_truncated, bids_truncated)) =
            stored_levels(&mut tx, id, location).await?
        else {
            return Ok(DepthQuote::without_prices(DepthState::NotCollected));
        };
        let mut asks = Vec::new();
        let mut bids = Vec::new();
        for (side, price, volume) in rows {
            let level = DepthLevel {
                price: kernel::Isk::from_hundredths(price),
                volume: to_u64(volume),
            };
            if side == "ask" {
                asks.push(level);
            } else {
                bids.push(level);
            }
        }
        Ok(DepthQuote {
            state: DepthState::Quoted,
            observed_at: Some(observed_at),
            freshness: freshness(Some(observed_at), self.clock.now(), self.freshness_limit),
            asks,
            bids,
            asks_truncated,
            bids_truncated,
        })
    }
}

impl MarketDepth for MarketReader {
    fn depth(
        &self,
        location_id: u64,
        type_id: TypeId,
    ) -> BoxFuture<'_, Result<DepthQuote, PortError>> {
        Box::pin(async move { Ok(self.depth_of(location_id, type_id).await?) })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;
    use std::time::Duration;

    use kernel::{
        Clock, DepthLevel, DepthState, Freshness, Isk, ManualClock, MarketDepth, MarketId,
        RegionId, TypeId, UnixMillis,
    };

    use crate::catalog::CatalogImporter;
    use crate::domain::{ladders, OrderInput};
    use crate::postgres::collect;
    use crate::testkit::{catalog, clock, test_db, FakeSource, TestDb};
    use crate::{MarketReader, MarketSettings, SubscriptionService};

    const JITA: u64 = 60_003_760;
    const STRUCTURE: u64 = 1_030_000_000_000;
    const TRIT: u32 = 34;

    fn market() -> MarketId {
        MarketId {
            region: RegionId::new(10_000_002),
            type_id: TypeId::new(TRIT),
        }
    }

    fn order(location: u64, buy: bool, price: i64, remain: u32, min: u32) -> OrderInput {
        OrderInput {
            location_id: location,
            is_buy: buy,
            price: Isk::from_hundredths(price),
            volume_remain: remain,
            min_volume: min,
        }
    }

    async fn setup() -> (TestDb, Arc<ManualClock>, MarketReader, i64) {
        let t = test_db().await;
        let clock = clock();
        CatalogImporter::new(t.db.clone(), FakeSource::new(catalog("R1")), clock.clone())
            .import()
            .await
            .unwrap();
        let service = SubscriptionService::new(
            t.db.clone(),
            clock.clone(),
            MarketSettings {
                orders_interval: Duration::from_secs(300),
                history_interval: Duration::from_secs(86_400),
            },
        );
        let id = service.hold("test", market()).await.unwrap().0;
        let reader = MarketReader::new(t.db.clone(), clock.clone(), Duration::from_secs(900));
        (t, clock, reader, id)
    }

    async fn store(t: &TestDb, id: i64, observed_at: i64, orders: &[OrderInput]) {
        let mut tx = t.db.begin().await.unwrap();
        collect::store_snapshot(
            &mut tx,
            id,
            &collect::NewSnapshot {
                observed_at: UnixMillis(observed_at),
                fetched_at: UnixMillis(observed_at),
                etag: None,
                expires_at: None,
                order_count: orders.len(),
            },
            &crate::domain::aggregate(orders),
            &ladders(orders),
        )
        .await
        .unwrap();
        tx.commit().await.unwrap();
    }

    fn level(price: i64, volume: u64) -> DepthLevel {
        DepthLevel {
            price: Isk::from_hundredths(price),
            volume,
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_stored_ladder_is_returned_with_its_age() {
        let (t, clock, reader, id) = setup().await;
        store(
            &t,
            id,
            clock.now().as_i64() - 60_000,
            &[
                order(JITA, false, 400, 10, 1),
                order(JITA, false, 450, 5, 1),
                order(JITA, true, 350, 8, 1),
                order(JITA, true, 360, 100, 5),
            ],
        )
        .await;
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert_eq!(quote.state, DepthState::Quoted);
        assert_eq!(quote.asks, vec![level(400, 10), level(450, 5)]);
        // The bid that needs a minimum of five is not offered to a one-unit seller.
        assert_eq!(quote.bids, vec![level(350, 8)]);
        assert!(!quote.asks_truncated && !quote.bids_truncated);
        assert_eq!(quote.freshness, Freshness::Fresh);
        assert_eq!(
            quote.observed_at,
            Some(UnixMillis(clock.now().as_i64() - 60_000))
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_old_snapshot_is_stale_not_hidden() {
        let (t, clock, reader, id) = setup().await;
        store(
            &t,
            id,
            clock.now().as_i64() - 2 * 3_600_000,
            &[order(JITA, false, 400, 10, 1)],
        )
        .await;
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert!(matches!(quote.freshness, Freshness::Stale { .. }));
        assert_eq!(quote.asks, vec![level(400, 10)]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_location_without_orders_is_quoted_empty_not_zero() {
        let (t, clock, reader, id) = setup().await;
        store(
            &t,
            id,
            clock.now().as_i64(),
            &[order(60_008_494, false, 400, 10, 1)],
        )
        .await;
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert_eq!(quote.state, DepthState::Quoted);
        assert!(quote.asks.is_empty() && quote.bids.is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn structures_and_unknown_ids_have_no_market() {
        let (_t, _c, reader, _id) = setup().await;
        for location in [STRUCTURE, 1, u64::MAX] {
            let quote = reader.depth(location, TypeId::new(TRIT)).await.unwrap();
            assert_eq!(quote.state, DepthState::UnknownLocation, "{location}");
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_snapshot_means_not_collected() {
        let (_t, _c, reader, _id) = setup().await;
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert_eq!(quote.state, DepthState::NotCollected);
        // A type nobody holds has no market row at all.
        let quote = reader.depth(JITA, TypeId::new(35)).await.unwrap();
        assert_eq!(quote.state, DepthState::NotCollected);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_snapshot_from_before_depth_existed_is_not_a_quote() {
        let (t, clock, reader, id) = setup().await;
        sqlx::query(
            "INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, order_count)
             VALUES ($1, $2, $3, 1)",
        )
        .bind(id)
        .bind(clock.now().as_i64())
        .bind(clock.now().as_i64())
        .execute(t.db.pool())
        .await
        .unwrap();
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert_eq!(quote.state, DepthState::NotCollected);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_new_snapshot_replaces_the_ladder_and_removing_it_removes_the_levels() {
        let (t, clock, reader, id) = setup().await;
        store(&t, id, 10, &[order(JITA, false, 400, 10, 1)]).await;
        store(&t, id, 20, &[order(JITA, false, 390, 3, 1)]).await;
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert_eq!(quote.asks, vec![level(390, 3)]);
        sqlx::query("DELETE FROM market_data_snapshots WHERE subscription_id = $1")
            .bind(id)
            .execute(t.db.pool())
            .await
            .unwrap();
        let left: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM market_data_snapshot_levels")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(left, 0);
        let _ = clock;
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn truncation_is_reported() {
        let (t, clock, reader, id) = setup().await;
        let orders: Vec<_> = (1..=12)
            .map(|i| order(JITA, false, 1000 + i, 1, 1))
            .collect();
        store(&t, id, clock.now().as_i64(), &orders).await;
        let quote = reader.depth(JITA, TypeId::new(TRIT)).await.unwrap();
        assert_eq!(quote.asks.len(), 10);
        assert!(quote.asks_truncated && !quote.bids_truncated);
    }
}
