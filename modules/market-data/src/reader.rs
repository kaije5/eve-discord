//! Read side of market data: what `kernel::MarketView` answers from SQLite.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    BaselineView, Clock, Freshness, MarketId, MarketView, PortError, PriceObservation, PriceSide,
    Scope,
};
use platform_storage::Database;

use crate::domain::{freshness, price_in_scope};
use crate::sqlite::{read, subscriptions};
use crate::{MarketError, StoredSnapshot};

pub struct MarketReader {
    db: Database,
    clock: Arc<dyn Clock>,
    freshness_limit: Duration,
}

impl MarketReader {
    #[must_use]
    pub fn new(db: Database, clock: Arc<dyn Clock>, freshness_limit: Duration) -> Self {
        Self {
            db,
            clock,
            freshness_limit,
        }
    }

    /// The latest snapshot of `market`, or `None` when none was stored yet.
    pub async fn latest_snapshot(
        &self,
        market: MarketId,
    ) -> Result<Option<StoredSnapshot>, MarketError> {
        let mut conn = self.db.pool().acquire().await?;
        match subscriptions::find_id(&mut conn, market).await? {
            Some(id) => read::snapshot(&mut conn, id).await,
            None => Ok(None),
        }
    }

    async fn observation(
        &self,
        market: MarketId,
        scope: Scope,
        side: PriceSide,
    ) -> Result<PriceObservation, MarketError> {
        let Some(snapshot) = self.latest_snapshot(market).await? else {
            return Ok(PriceObservation {
                price: None,
                observed_at: None,
                freshness: Freshness::Unavailable,
            });
        };
        Ok(PriceObservation {
            price: price_in_scope(&snapshot.locations, scope, side),
            observed_at: Some(snapshot.observed_at),
            freshness: freshness(
                Some(snapshot.observed_at),
                self.clock.now(),
                self.freshness_limit,
            ),
        })
    }

    async fn baseline_for(
        &self,
        market: MarketId,
        window_days: u32,
    ) -> Result<Option<BaselineView>, MarketError> {
        let mut conn = self.db.pool().acquire().await?;
        match subscriptions::find_id(&mut conn, market).await? {
            Some(id) => read::baseline(&mut conn, id, window_days).await,
            None => Ok(None),
        }
    }
}

impl MarketView for MarketReader {
    fn price(
        &self,
        market: MarketId,
        scope: Scope,
        side: PriceSide,
    ) -> BoxFuture<'_, Result<PriceObservation, PortError>> {
        Box::pin(async move { Ok(self.observation(market, scope, side).await?) })
    }

    fn baseline(
        &self,
        market: MarketId,
        window_days: u32,
    ) -> BoxFuture<'_, Result<Option<BaselineView>, PortError>> {
        Box::pin(async move { Ok(self.baseline_for(market, window_days).await?) })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::catalog::CatalogImporter;
    use crate::testkit::{catalog, clock, test_db, FakeSource, TestDb};
    use crate::{MarketSettings, SubscriptionService};
    use kernel::{Isk, ManualClock, RegionId, TypeId, UnixMillis};

    fn market() -> MarketId {
        MarketId {
            region: RegionId::new(10_000_002),
            type_id: TypeId::new(34),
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
        let id = service.acquire(market()).await.unwrap().0;
        let reader = MarketReader::new(t.db.clone(), clock.clone(), Duration::from_secs(900));
        (t, clock, reader, id)
    }

    async fn store_snapshot(t: &TestDb, id: i64, observed_at: i64) {
        sqlx::query(
            "INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, order_count)
             VALUES (?, ?, ?, 2)",
        )
        .bind(id)
        .bind(observed_at)
        .bind(observed_at)
        .execute(t.db.pool())
        .await
        .unwrap();
        for (location, sell, buy) in [
            (60_003_760_i64, 400_i64, 350_i64),
            (1_030_000_000_000, 380, 360),
        ] {
            sqlx::query(
                "INSERT INTO market_data_snapshot_locations
                 (subscription_id, location_id, best_sell, sell_volume, best_buy, buy_volume)
                 VALUES (?, ?, ?, 10, ?, 10)",
            )
            .bind(id)
            .bind(location)
            .bind(sell)
            .bind(buy)
            .execute(t.db.pool())
            .await
            .unwrap();
        }
    }

    #[tokio::test]
    async fn unknown_market_and_missing_snapshot_are_unavailable() {
        let (_t, _c, reader, _id) = setup().await;
        let obs = reader
            .price(market(), Scope::Region, PriceSide::Sell)
            .await
            .unwrap();
        assert_eq!(obs.price, None);
        assert_eq!(obs.freshness, Freshness::Unavailable);
        let other = MarketId {
            region: RegionId::new(1),
            type_id: TypeId::new(2),
        };
        let obs = reader
            .price(other, Scope::Region, PriceSide::Sell)
            .await
            .unwrap();
        assert_eq!(obs.freshness, Freshness::Unavailable);
    }

    #[tokio::test]
    async fn price_follows_scope_and_freshness() {
        let (t, clock, reader, id) = setup().await;
        let observed = clock.now().as_i64();
        store_snapshot(&t, id, observed).await;
        let region = reader
            .price(market(), Scope::Region, PriceSide::Sell)
            .await
            .unwrap();
        assert_eq!(region.price, Some(Isk::from_hundredths(380)));
        assert_eq!(region.freshness, Freshness::Fresh);
        let npc = reader
            .price(market(), Scope::NpcStations, PriceSide::Sell)
            .await
            .unwrap();
        assert_eq!(npc.price, Some(Isk::from_hundredths(400)));
        let buy = reader
            .price(market(), Scope::Region, PriceSide::Buy)
            .await
            .unwrap();
        assert_eq!(buy.price, Some(Isk::from_hundredths(360)));
        clock.advance(Duration::from_secs(901));
        let stale = reader
            .price(market(), Scope::Region, PriceSide::Sell)
            .await
            .unwrap();
        assert!(matches!(stale.freshness, Freshness::Stale { .. }));
        assert_eq!(stale.observed_at, Some(UnixMillis(observed)));
    }

    #[tokio::test]
    async fn baseline_reads_stored_row() {
        let (t, _c, reader, id) = setup().await;
        assert_eq!(reader.baseline(market(), 7).await.unwrap(), None);
        sqlx::query(
            "INSERT INTO market_data_baselines
             (subscription_id, window_days, average, days_used, total_volume, computed_at)
             VALUES (?, 7, 17500, 2, 4, 0)",
        )
        .bind(id)
        .execute(t.db.pool())
        .await
        .unwrap();
        let b = reader.baseline(market(), 7).await.unwrap().unwrap();
        assert_eq!(b.average, Isk::from_hundredths(17_500));
        assert_eq!((b.days_used, b.total_volume, b.window_days), (2, 4, 7));
        assert_eq!(reader.baseline(market(), 14).await.unwrap(), None);
    }
}
