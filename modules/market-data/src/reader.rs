//! Read side of market data: what `kernel::MarketView` answers from PostgreSQL.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    BaselineView, Clock, Freshness, MarketId, MarketView, PortError, PriceObservation, PriceSide,
    Scope,
};
use platform_storage::Database;

use crate::domain::{baseline, freshness, price_in_scope, UnixDay};
use crate::postgres::{history, read, subscriptions};
use crate::{MarketError, StoredSnapshot};

pub struct MarketReader {
    pub(crate) db: Database,
    pub(crate) clock: Arc<dyn Clock>,
    pub(crate) freshness_limit: Duration,
}

/// How old the order data of the markets in demand is, for metrics.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct DataAge {
    /// Markets some alert wants (`demand > 0`).
    pub markets: u64,
    /// Of those, markets that have no snapshot yet.
    pub without_snapshot: u64,
    /// Age of the stalest snapshot among them.
    pub oldest: Option<Duration>,
}

impl MarketReader {
    /// One aggregate query: no per-market series, so the metric stays cheap and low-cardinality.
    pub async fn data_age(&self) -> Result<DataAge, MarketError> {
        let now = self.clock.now().as_i64();
        let (markets, with_snapshot, min_observed): (i64, i64, Option<i64>) = sqlx::query_as(
            "SELECT COUNT(*), COUNT(sn.subscription_id), MIN(sn.observed_at)
             FROM market_data_subscriptions s
             LEFT JOIN market_data_snapshots sn ON sn.subscription_id = s.id
             WHERE s.demand > 0",
        )
        .fetch_one(self.db.pool())
        .await
        .map_err(platform_storage::StorageError::from)?;
        let to_u64 = |n: i64| u64::try_from(n).unwrap_or(0);
        Ok(DataAge {
            markets: to_u64(markets),
            without_snapshot: to_u64(markets - with_snapshot),
            oldest: min_observed.map(|at| Duration::from_millis(to_u64((now - at).max(0)))),
        })
    }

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
        // One read transaction, so the header and the prices belong to the same snapshot even
        // when a collection job commits in between.
        let mut tx = read::begin_read(&self.db).await?;
        match subscriptions::find_id(&mut tx, market).await? {
            Some(id) => read::snapshot(&mut tx, id).await,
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
        // Computed from the stored days for today's UTC date, so a day that left the window
        // never lingers in a stored average, whether or not history was fetched again.
        let today = UnixDay::containing(self.clock.now());
        let first = i64::from(today.0) - i64::from(window_days);
        // One read transaction, so the days and the revision belong to the same collection commit
        // even when a history job commits in between. Otherwise the old average could be paired
        // with the new revision, and monitoring would report the newest baseline as evaluated.
        let mut conn = read::begin_read(&self.db).await?;
        let Some(id) = subscriptions::find_id(&mut conn, market).await? else {
            return Ok(None);
        };
        let days = history::days_from(&mut conn, id, first).await?;
        let Some(mut view) = baseline(&days, today, window_days) else {
            return Ok(None);
        };
        // The revision the monitor compares against; the value itself stays derived from history.
        let revision: Option<i64> = sqlx::query_scalar(
            "SELECT computed_at FROM market_data_baselines
             WHERE subscription_id = $1 AND window_days = $2",
        )
        .bind(id)
        .bind(i64::from(window_days))
        .fetch_optional(&mut *conn)
        .await?;
        view.computed_at = kernel::UnixMillis(revision.unwrap_or(0));
        Ok(Some(view))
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
        let id = service.hold("test", market()).await.unwrap().0;
        let reader = MarketReader::new(t.db.clone(), clock.clone(), Duration::from_secs(900));
        (t, clock, reader, id)
    }

    async fn store_snapshot(t: &TestDb, id: i64, observed_at: i64) {
        sqlx::query(
            "INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, order_count)
             VALUES ($1, $2, $3, 2)",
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
                 VALUES ($1, $2, $3, 10, $4, 10)",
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn data_age_covers_only_markets_in_demand() {
        let (t, clock, reader, id) = setup().await;
        let age = reader.data_age().await.unwrap();
        assert_eq!(
            (age.markets, age.without_snapshot, age.oldest),
            (1, 1, None)
        );
        store_snapshot(&t, id, clock.now().as_i64() - 60_000).await;
        let age = reader.data_age().await.unwrap();
        assert_eq!((age.markets, age.without_snapshot), (1, 0));
        assert_eq!(age.oldest, Some(Duration::from_secs(60)));
        sqlx::query("UPDATE market_data_subscriptions SET demand = 0")
            .execute(t.db.pool())
            .await
            .unwrap();
        let age = reader.data_age().await.unwrap();
        assert_eq!(
            (age.markets, age.without_snapshot, age.oldest),
            (0, 0, None)
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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

    async fn store_history(t: &TestDb, id: i64, rows: &[(i64, i64, i64)]) {
        for (day, average, volume) in rows {
            sqlx::query(
                "INSERT INTO market_data_history (subscription_id, day, average, volume, order_count)
                 VALUES ($1, $2, $3, $4, 1)",
            )
            .bind(id)
            .bind(day)
            .bind(average)
            .bind(volume)
            .execute(t.db.pool())
            .await
            .unwrap();
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn baseline_is_computed_for_the_current_utc_day() {
        let (t, clock, reader, id) = setup().await;
        assert_eq!(reader.baseline(market(), 7).await.unwrap(), None);
        // The test clock starts on UTC day 0.
        clock.advance(Duration::from_secs(20 * 86_400));
        store_history(&t, id, &[(18, 10_000, 10), (19, 20_000, 10)]).await;
        let b = reader.baseline(market(), 7).await.unwrap().unwrap();
        assert_eq!(b.average, Isk::from_hundredths(15_000));
        assert_eq!((b.days_used, b.total_volume, b.window_days), (2, 20, 7));
        // Days leave the window as the UTC day moves, without any new fetch.
        clock.advance(Duration::from_secs(7 * 86_400));
        assert_eq!(reader.baseline(market(), 7).await.unwrap(), None);
        let wide = reader.baseline(market(), 30).await.unwrap().unwrap();
        assert_eq!(wide.days_used, 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn snapshot_header_and_prices_come_from_one_read() {
        let (t, _clock, reader, id) = setup().await;
        store_snapshot(&t, id, 1).await;
        let writer = {
            let db = t.db.clone();
            tokio::spawn(async move {
                for n in 2..200_i64 {
                    let mut tx = db.begin().await.unwrap();
                    sqlx::query("UPDATE market_data_snapshots SET observed_at = $1")
                        .bind(n)
                        .execute(&mut *tx)
                        .await
                        .unwrap();
                    sqlx::query("UPDATE market_data_snapshot_locations SET best_sell = $1")
                        .bind(n)
                        .execute(&mut *tx)
                        .await
                        .unwrap();
                    tx.commit().await.unwrap();
                    tokio::task::yield_now().await;
                }
            })
        };
        for _ in 0..400 {
            let snapshot = reader.latest_snapshot(market()).await.unwrap().unwrap();
            let observed = snapshot.observed_at.as_i64();
            // Every stored price of snapshot N is N, except the first, which has fixed prices.
            if observed > 1 {
                assert!(
                    snapshot
                        .locations
                        .iter()
                        .all(|l| l.best_sell == Some(Isk::from_hundredths(observed))),
                    "observed_at {observed} paired with other prices"
                );
            }
            tokio::task::yield_now().await;
        }
        writer.await.unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn baseline_value_and_revision_come_from_one_read() {
        let (t, clock, reader, id) = setup().await;
        clock.advance(Duration::from_secs(20 * 86_400));
        store_history(&t, id, &[(19, 1, 10)]).await;
        sqlx::query(
            "INSERT INTO market_data_baselines
             (subscription_id, window_days, average, days_used, total_volume, computed_at)
             VALUES ($1, 7, 1, 1, 10, 1)",
        )
        .bind(id)
        .execute(t.db.pool())
        .await
        .unwrap();
        // A collection commit moves the stored average and the revision together: the average
        // always equals the revision. A reader must never see one without the other.
        let writer = {
            let db = t.db.clone();
            tokio::spawn(async move {
                for n in 2..400_i64 {
                    let mut tx = db.begin().await.unwrap();
                    sqlx::query("UPDATE market_data_history SET average = $1")
                        .bind(n)
                        .execute(&mut *tx)
                        .await
                        .unwrap();
                    sqlx::query("UPDATE market_data_baselines SET computed_at = $1")
                        .bind(n)
                        .execute(&mut *tx)
                        .await
                        .unwrap();
                    tx.commit().await.unwrap();
                    tokio::task::yield_now().await;
                }
            })
        };
        for _ in 0..800 {
            let view = reader.baseline(market(), 7).await.unwrap().unwrap();
            assert_eq!(
                view.average.hundredths(),
                view.computed_at.as_i64(),
                "average paired with another revision"
            );
            tokio::task::yield_now().await;
        }
        writer.await.unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn prices_beyond_f64_precision_round_trip_exactly() {
        let (t, clock, reader, id) = setup().await;
        // 2^53 + 1 hundredths cannot be held by an f64 or by a NUMERIC cast through one.
        let exact = 9_007_199_254_740_993_i64;
        let observed = clock.now().as_i64();
        store_snapshot(&t, id, observed).await;
        sqlx::query("UPDATE market_data_snapshot_locations SET best_sell = $1, best_buy = $1")
            .bind(exact)
            .execute(t.db.pool())
            .await
            .unwrap();
        let obs = reader
            .price(market(), Scope::Region, PriceSide::Sell)
            .await
            .unwrap();
        assert_eq!(obs.price, Some(Isk::from_hundredths(exact)));
    }
}
