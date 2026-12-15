//! Shared market subscriptions and the schedules they drive (ADR 0008, ADR 0017). Demand is a
//! count of interested callers; collection runs while it is above zero. Everything is in SQLite,
//! so Redis loss changes nothing and `reconcile` rebuilds schedules at startup.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{Clock, MarketDemand, MarketId, PortError, Queue, UnixMillis};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::Database;

use crate::jobs::{FetchMarketHistory, FetchMarketOrders};
use crate::sqlite::subscriptions as store;
use crate::MarketError;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct SubscriptionId(pub i64);

#[derive(Debug, Clone, Copy)]
pub struct MarketSettings {
    pub orders_interval: Duration,
    pub history_interval: Duration,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct ReconcileReport {
    pub created: usize,
    pub removed: usize,
}

const ORDERS_PREFIX: &str = "market-orders:";
const HISTORY_PREFIX: &str = "market-history:";

fn orders_key(market: MarketId) -> String {
    format!(
        "{ORDERS_PREFIX}{}:{}",
        market.region.get(),
        market.type_id.get()
    )
}

pub(crate) fn history_key(market: MarketId) -> String {
    format!(
        "{HISTORY_PREFIX}{}:{}",
        market.region.get(),
        market.type_id.get()
    )
}

pub struct SubscriptionService {
    db: Database,
    clock: Arc<dyn Clock>,
    settings: MarketSettings,
}

impl SubscriptionService {
    #[must_use]
    pub fn new(db: Database, clock: Arc<dyn Clock>, settings: MarketSettings) -> Self {
        Self {
            db,
            clock,
            settings,
        }
    }

    fn specs(
        &self,
        id: i64,
        market: MarketId,
        now: UnixMillis,
    ) -> Result<[ScheduleSpec; 2], MarketError> {
        let payload = |value: serde_json::Result<serde_json::Value>| {
            value.map_err(|e| MarketError::Storage(e.to_string()))
        };
        let orders = FetchMarketOrders::new(id, market);
        let history = FetchMarketHistory::new(id, market);
        Ok([
            ScheduleSpec {
                schedule_key: orders_key(market),
                queue: Queue::MarketOrders,
                job_type: kernel_job_type::<FetchMarketOrders>(),
                schema_version: <FetchMarketOrders as kernel::Job>::SCHEMA_VERSION,
                payload: payload(serde_json::to_value(&orders))?,
                interval: Some(self.settings.orders_interval),
                first_run_at: now,
            },
            ScheduleSpec {
                schedule_key: history_key(market),
                queue: Queue::MarketHistory,
                job_type: kernel_job_type::<FetchMarketHistory>(),
                schema_version: <FetchMarketHistory as kernel::Job>::SCHEMA_VERSION,
                payload: payload(serde_json::to_value(&history))?,
                interval: Some(self.settings.history_interval),
                first_run_at: now,
            },
        ])
    }

    /// Registers one more caller for `market`: creates the subscription and its two schedules on
    /// first use. Rejects regions and items that are not in the catalog.
    pub async fn acquire(&self, market: MarketId) -> Result<SubscriptionId, MarketError> {
        let now = self.clock.now();
        let mut tx = self.db.begin().await?;
        if !store::region_exists(&mut tx, market.region).await? {
            return Err(MarketError::Validation("unknown region".into()));
        }
        if !store::type_marketable(&mut tx, market.type_id).await? {
            return Err(MarketError::Validation(
                "item cannot be traded on the market".into(),
            ));
        }
        let id = store::raise_demand(&mut tx, market, now).await?;
        for spec in self.specs(id, market, now)? {
            schedule::insert_if_absent_in(&mut tx, &spec, now).await?;
        }
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(SubscriptionId(id))
    }

    /// Releases one caller. At zero demand both schedules are removed; stored snapshots stay
    /// until retention. Releasing an unknown market, or below zero, changes nothing.
    pub async fn release(&self, market: MarketId) -> Result<(), MarketError> {
        let mut tx = self.db.begin().await?;
        if let Some((_, demand)) = store::lower_demand(&mut tx, market).await? {
            if demand == 0 {
                schedule::remove_in_tx(&mut tx, &orders_key(market)).await?;
                schedule::remove_in_tx(&mut tx, &history_key(market)).await?;
            }
        }
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(())
    }

    /// Makes the schedules match the subscriptions: missing ones are created (existing ones keep
    /// their next run time but take the configured interval), schedules without demand are removed.
    pub async fn reconcile(&self) -> Result<ReconcileReport, MarketError> {
        let now = self.clock.now();
        let mut tx = self.db.begin().await?;
        let mut report = ReconcileReport::default();
        let mut wanted: Vec<String> = Vec::new();
        for (id, market, demand) in store::all(&mut tx).await? {
            if demand > 0 {
                for spec in self.specs(id, market, now)? {
                    wanted.push(spec.schedule_key.clone());
                    if schedule::insert_if_absent_in(&mut tx, &spec, now).await? {
                        report.created += 1;
                    } else {
                        // A changed refresh setting applies to existing markets too.
                        schedule::set_interval_in(&mut tx, &spec.schedule_key, spec.interval)
                            .await?;
                    }
                }
            }
        }
        for prefix in [ORDERS_PREFIX, HISTORY_PREFIX] {
            for key in schedule::keys_with_prefix_in(&mut tx, prefix).await? {
                if !wanted.contains(&key) {
                    schedule::remove_in_tx(&mut tx, &key).await?;
                    report.removed += 1;
                }
            }
        }
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(report)
    }
}

fn kernel_job_type<J: kernel::Job>() -> String {
    J::JOB_TYPE.to_owned()
}

/// The `kernel` demand port backed by [`SubscriptionService`].
pub struct DemandPort(pub Arc<SubscriptionService>);

impl MarketDemand for DemandPort {
    fn acquire(&self, market: MarketId) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async move { Ok(self.0.acquire(market).await.map(|_| ())?) })
    }

    fn release(&self, market: MarketId) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async move { Ok(self.0.release(market).await?) })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::catalog::CatalogImporter;
    use crate::testkit::{catalog, clock, test_db, FakeSource, TestDb};
    use kernel::{ManualClock, RegionId, TypeId};

    fn market(type_id: u32) -> MarketId {
        MarketId {
            region: RegionId::new(10_000_002),
            type_id: TypeId::new(type_id),
        }
    }

    async fn setup() -> (TestDb, Arc<ManualClock>, SubscriptionService) {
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
        (t, clock, service)
    }

    async fn schedule_keys(t: &TestDb) -> Vec<String> {
        sqlx::query_scalar("SELECT schedule_key FROM scheduled_jobs ORDER BY schedule_key")
            .fetch_all(t.db.pool())
            .await
            .unwrap()
    }

    async fn demand(t: &TestDb) -> i64 {
        sqlx::query_scalar("SELECT demand FROM market_data_subscriptions")
            .fetch_one(t.db.pool())
            .await
            .unwrap()
    }

    #[tokio::test]
    async fn acquire_twice_keeps_one_subscription_and_one_schedule_pair() {
        let (t, _c, s) = setup().await;
        let a = s.acquire(market(34)).await.unwrap();
        let b = s.acquire(market(34)).await.unwrap();
        assert_eq!(a, b);
        assert_eq!(demand(&t).await, 2);
        assert_eq!(
            schedule_keys(&t).await,
            vec![
                "market-history:10000002:34".to_owned(),
                "market-orders:10000002:34".to_owned()
            ]
        );
    }

    #[tokio::test]
    async fn schedule_payload_names_the_market() {
        let (t, _c, s) = setup().await;
        let id = s.acquire(market(34)).await.unwrap();
        let payload: String = sqlx::query_scalar(
            "SELECT payload FROM scheduled_jobs WHERE schedule_key = 'market-orders:10000002:34'",
        )
        .fetch_one(t.db.pool())
        .await
        .unwrap();
        let job: FetchMarketOrders = serde_json::from_str(&payload).unwrap();
        assert_eq!(job, FetchMarketOrders::new(id.0, market(34)));
    }

    #[tokio::test]
    async fn thousand_acquires_then_releases_remove_schedules_only_at_zero() {
        let (t, _c, s) = setup().await;
        for _ in 0..1000 {
            s.acquire(market(34)).await.unwrap();
        }
        assert_eq!(schedule_keys(&t).await.len(), 2);
        for _ in 0..999 {
            s.release(market(34)).await.unwrap();
        }
        assert_eq!(demand(&t).await, 1);
        assert_eq!(schedule_keys(&t).await.len(), 2);
        s.release(market(34)).await.unwrap();
        assert_eq!(demand(&t).await, 0);
        assert!(schedule_keys(&t).await.is_empty());
    }

    #[tokio::test]
    async fn release_below_zero_is_clamped_and_unknown_is_a_noop() {
        let (t, _c, s) = setup().await;
        s.release(market(34)).await.unwrap();
        s.acquire(market(34)).await.unwrap();
        s.release(market(34)).await.unwrap();
        s.release(market(34)).await.unwrap();
        assert_eq!(demand(&t).await, 0);
        s.acquire(market(34)).await.unwrap();
        assert_eq!(demand(&t).await, 1);
    }

    #[tokio::test]
    async fn unknown_region_unknown_type_and_non_marketable_are_validation_errors() {
        let (t, _c, s) = setup().await;
        let nowhere = MarketId {
            region: RegionId::new(1),
            type_id: TypeId::new(34),
        };
        for bad in [nowhere, market(999_999), market(25)] {
            assert!(matches!(
                s.acquire(bad).await,
                Err(MarketError::Validation(_))
            ));
        }
        assert!(schedule_keys(&t).await.is_empty());
        let subs: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM market_data_subscriptions")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(subs, 0);
    }

    #[tokio::test]
    async fn reconcile_recreates_missing_schedules_and_keeps_existing_timers() {
        let (t, clock, s) = setup().await;
        s.acquire(market(34)).await.unwrap();
        sqlx::query(
            "UPDATE scheduled_jobs SET next_run_at = 42 WHERE schedule_key LIKE 'market-history:%'",
        )
        .execute(t.db.pool())
        .await
        .unwrap();
        platform_storage::schedule::remove(&t.db, "market-orders:10000002:34")
            .await
            .unwrap();
        clock.advance(Duration::from_secs(10));
        let report = s.reconcile().await.unwrap();
        assert_eq!(
            report,
            ReconcileReport {
                created: 1,
                removed: 0
            }
        );
        assert_eq!(schedule_keys(&t).await.len(), 2);
        let next: i64 = sqlx::query_scalar(
            "SELECT next_run_at FROM scheduled_jobs WHERE schedule_key LIKE 'market-history:%'",
        )
        .fetch_one(t.db.pool())
        .await
        .unwrap();
        assert_eq!(next, 42);
    }

    #[tokio::test]
    async fn reconcile_removes_schedules_without_demand() {
        let (t, _c, s) = setup().await;
        s.acquire(market(34)).await.unwrap();
        sqlx::query("UPDATE market_data_subscriptions SET demand = 0")
            .execute(t.db.pool())
            .await
            .unwrap();
        let report = s.reconcile().await.unwrap();
        assert_eq!(
            report,
            ReconcileReport {
                created: 0,
                removed: 2
            }
        );
        assert!(schedule_keys(&t).await.is_empty());
        // Idempotent.
        assert_eq!(s.reconcile().await.unwrap(), ReconcileReport::default());
    }

    #[tokio::test]
    async fn acquire_is_atomic() {
        let (t, _c, s) = setup().await;
        sqlx::query(
            "CREATE TRIGGER refuse_schedule BEFORE INSERT ON scheduled_jobs
             BEGIN SELECT RAISE(ABORT, 'refused'); END",
        )
        .execute(t.db.pool())
        .await
        .unwrap();
        assert!(s.acquire(market(34)).await.is_err());
        let subs: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM market_data_subscriptions")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(
            subs, 0,
            "the demand increment rolled back with the schedule insert"
        );
    }

    #[tokio::test]
    async fn demand_port_counts_like_the_service() {
        let (t, _c, s) = setup().await;
        let port = DemandPort(Arc::new(s));
        port.acquire(market(34)).await.unwrap();
        port.acquire(market(34)).await.unwrap();
        port.release(market(34)).await.unwrap();
        assert_eq!(demand(&t).await, 1);
    }

    #[tokio::test]
    async fn reconcile_applies_a_changed_interval_without_moving_the_next_run() {
        let (t, clock, _s) = setup().await;
        let first = SubscriptionService::new(
            t.db.clone(),
            clock.clone(),
            MarketSettings {
                orders_interval: Duration::from_secs(300),
                history_interval: Duration::from_secs(86_400),
            },
        );
        first.acquire(market(34)).await.unwrap();
        sqlx::query("UPDATE scheduled_jobs SET next_run_at = 4242")
            .execute(t.db.pool())
            .await
            .unwrap();
        let changed = SubscriptionService::new(
            t.db.clone(),
            clock,
            MarketSettings {
                orders_interval: Duration::from_secs(600),
                history_interval: Duration::from_secs(86_400),
            },
        );
        changed.reconcile().await.unwrap();
        let (interval, next): (i64, i64) = sqlx::query_as(
            "SELECT interval_ms, next_run_at FROM scheduled_jobs
             WHERE schedule_key = 'market-orders:10000002:34'",
        )
        .fetch_one(t.db.pool())
        .await
        .unwrap();
        assert_eq!((interval, next), (600_000, 4242));
    }
}
