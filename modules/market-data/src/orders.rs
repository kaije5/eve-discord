//! `FetchMarketOrders`: fetch every page of one market, reduce it to per-location best prices and
//! store it with its outbox event in one transaction. A market is never half-updated.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{Clock, Job, JobContext, JobEnvelope, MarketId, MarketSnapshotUpdated, UnixMillis};
use platform_eve::{EsiClient, EsiError, OrdersResult};
use platform_storage::{outbox, Database};

use crate::domain::{aggregate, ladders, OrderInput};
use crate::jobs::FetchMarketOrders;
use crate::postgres::collect;
use crate::MarketError;

/// What a source returns for one market.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum OrdersOutcome {
    Complete {
        orders: Vec<OrderInput>,
        observed_at: UnixMillis,
        etag: Option<String>,
        expires: Option<UnixMillis>,
        skipped_invalid: u32,
    },
    NotModified {
        expires: Option<UnixMillis>,
    },
}

/// Where orders come from: ESI in production, a fake in tests.
pub trait OrdersSource: Send + Sync {
    fn orders(
        &self,
        market: MarketId,
        if_none_match: Option<String>,
    ) -> BoxFuture<'_, Result<OrdersOutcome, EsiError>>;
}

/// The ESI adapter.
pub struct EsiOrdersSource(pub Arc<EsiClient>);

impl OrdersSource for EsiOrdersSource {
    fn orders(
        &self,
        market: MarketId,
        if_none_match: Option<String>,
    ) -> BoxFuture<'_, Result<OrdersOutcome, EsiError>> {
        Box::pin(async move {
            let result = self
                .0
                .market_orders(market.region, market.type_id, if_none_match.as_deref())
                .await?;
            Ok(match result {
                OrdersResult::NotModified { expires } => OrdersOutcome::NotModified { expires },
                OrdersResult::Complete(fetch) => OrdersOutcome::Complete {
                    orders: fetch
                        .orders
                        .iter()
                        .map(|o| OrderInput {
                            location_id: o.location_id,
                            is_buy: o.is_buy_order,
                            price: o.price,
                            volume_remain: o.volume_remain,
                            min_volume: o.min_volume,
                        })
                        .collect(),
                    observed_at: fetch.observed_at,
                    etag: fetch.etag,
                    expires: fetch.expires,
                    skipped_invalid: fetch.skipped_invalid,
                },
            })
        })
    }
}

/// What one run did.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CollectOutcome {
    /// No demand, a stale schedule, or the cache window has not passed: no request was sent.
    Skipped,
    NotModified,
    /// An older observation than the stored one; nothing changed.
    Older,
    Stored,
}

pub struct OrdersCollector {
    db: Database,
    clock: Arc<dyn Clock>,
    source: Arc<dyn OrdersSource>,
    publish_events: bool,
}

fn esi_error(error: EsiError) -> MarketError {
    MarketError::Upstream {
        category: error.category(),
        message: error.to_string(),
        retry_after: error.retry_after(),
    }
}

impl OrdersCollector {
    /// `publish_events` writes a `MarketSnapshotUpdated` outbox row with each stored snapshot;
    /// keep it off until a module consumes `jobs:alerts:evaluate`, or the stream only grows.
    #[must_use]
    pub fn new(
        db: Database,
        clock: Arc<dyn Clock>,
        source: Arc<dyn OrdersSource>,
        publish_events: bool,
    ) -> Self {
        Self {
            db,
            clock,
            source,
            publish_events,
        }
    }

    pub async fn collect(
        &self,
        job: &FetchMarketOrders,
        ctx: &JobContext,
    ) -> Result<CollectOutcome, MarketError> {
        let market = job.market();
        let head = {
            let mut conn = self.db.pool().acquire().await?;
            let Some((stored, demand)) =
                collect::subscription(&mut conn, job.subscription_id).await?
            else {
                return Ok(CollectOutcome::Skipped);
            };
            if stored != market || demand == 0 {
                return Ok(CollectOutcome::Skipped);
            }
            collect::snapshot_head(&mut conn, job.subscription_id).await?
        };
        let now = self.clock.now();
        if head
            .as_ref()
            .and_then(|h| h.expires_at)
            .is_some_and(|expires| now.as_i64() < expires)
        {
            return Ok(CollectOutcome::Skipped);
        }
        let etag = head.as_ref().and_then(|h| h.etag.clone());
        let outcome = self.source.orders(market, etag).await.map_err(esi_error)?;
        let now = self.clock.now();
        match outcome {
            OrdersOutcome::NotModified { expires } => {
                let mut tx = self.db.begin().await?;
                collect::touch_snapshot(&mut tx, job.subscription_id, now, expires).await?;
                tx.commit()
                    .await
                    .map_err(platform_storage::StorageError::from)?;
                Ok(CollectOutcome::NotModified)
            }
            OrdersOutcome::Complete {
                orders,
                observed_at,
                etag,
                expires,
                skipped_invalid,
            } => {
                if skipped_invalid > 0 {
                    tracing::warn!(
                        region = market.region.get(),
                        type_id = market.type_id.get(),
                        skipped_invalid,
                        "dropped orders with unusable prices"
                    );
                }
                let rows = aggregate(&orders);
                let ladders = ladders(&orders);
                let mut tx = self.db.begin().await?;
                collect::lock_subscription(&mut tx, job.subscription_id).await?;
                let stored = collect::snapshot_head(&mut tx, job.subscription_id).await?;
                if stored.is_some_and(|s| s.observed_at > observed_at.as_i64()) {
                    return Ok(CollectOutcome::Older);
                }
                collect::store_snapshot(
                    &mut tx,
                    job.subscription_id,
                    &collect::NewSnapshot {
                        observed_at,
                        fetched_at: now,
                        etag,
                        expires_at: expires,
                        order_count: orders.len(),
                    },
                    &rows,
                    &ladders,
                )
                .await?;
                if self.publish_events {
                    let event = MarketSnapshotUpdated {
                        region_id: market.region.get(),
                        type_id: market.type_id.get(),
                        observed_at,
                    };
                    let key = format!("snapshot:{}:{}", job.subscription_id, observed_at.as_i64());
                    let envelope = JobEnvelope::new(&event, key, ctx.correlation_id, now, now)
                        .map_err(|e| MarketError::Storage(e.to_string()))?;
                    outbox::enqueue(
                        &mut tx,
                        <MarketSnapshotUpdated as Job>::JOB_TYPE,
                        <MarketSnapshotUpdated as Job>::QUEUE,
                        &envelope,
                        now,
                    )
                    .await?;
                }
                tx.commit()
                    .await
                    .map_err(platform_storage::StorageError::from)?;
                Ok(CollectOutcome::Stored)
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::catalog::CatalogImporter;
    use crate::testkit::{catalog, clock, test_db, FakeSource, TestDb};
    use crate::{MarketSettings, SubscriptionService};
    use kernel::{ErrorCategory, Isk, ManualClock, RegionId, TypeId};
    use std::collections::VecDeque;
    use std::sync::Mutex;
    use std::time::Duration;
    use tokio_util::sync::CancellationToken;
    use uuid::Uuid;

    #[derive(Default)]
    struct Script {
        replies: Mutex<VecDeque<Result<OrdersOutcome, EsiError>>>,
        calls: Mutex<Vec<Option<String>>>,
    }

    impl OrdersSource for Script {
        fn orders(
            &self,
            _market: MarketId,
            if_none_match: Option<String>,
        ) -> BoxFuture<'_, Result<OrdersOutcome, EsiError>> {
            Box::pin(async move {
                self.calls.lock().unwrap().push(if_none_match);
                self.replies
                    .lock()
                    .unwrap()
                    .pop_front()
                    .unwrap_or(Err(EsiError::Transport))
            })
        }
    }

    fn market() -> MarketId {
        MarketId {
            region: RegionId::new(10_000_002),
            type_id: TypeId::new(34),
        }
    }

    fn input(location: u64, buy: bool, price: i64) -> OrderInput {
        OrderInput {
            location_id: location,
            is_buy: buy,
            price: Isk::from_hundredths(price),
            volume_remain: 10,
            min_volume: 1,
        }
    }

    fn complete(observed_at: i64, expires: Option<i64>, etag: &str) -> OrdersOutcome {
        OrdersOutcome::Complete {
            orders: vec![input(60_003_760, false, 400), input(60_003_760, true, 350)],
            observed_at: UnixMillis(observed_at),
            etag: Some(etag.into()),
            expires: expires.map(UnixMillis),
            skipped_invalid: 0,
        }
    }

    fn ctx(clock: Arc<ManualClock>) -> JobContext {
        JobContext {
            job_id: Uuid::new_v4(),
            correlation_id: Uuid::new_v4(),
            attempt: 0,
            idempotency_key: "k".into(),
            clock,
            cancel: CancellationToken::new(),
        }
    }

    struct Rig {
        t: TestDb,
        clock: Arc<ManualClock>,
        script: Arc<Script>,
        collector: OrdersCollector,
        job: FetchMarketOrders,
    }

    async fn rig(publish_events: bool) -> Rig {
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
        let id = service.hold("test", market()).await.unwrap();
        let script = Arc::new(Script::default());
        let collector =
            OrdersCollector::new(t.db.clone(), clock.clone(), script.clone(), publish_events);
        Rig {
            t,
            clock,
            script,
            collector,
            job: FetchMarketOrders::new(id.0, market()),
        }
    }

    impl Rig {
        fn reply(&self, reply: Result<OrdersOutcome, EsiError>) {
            self.script.replies.lock().unwrap().push_back(reply);
        }

        async fn run(&self) -> Result<CollectOutcome, MarketError> {
            self.collector
                .collect(&self.job, &ctx(self.clock.clone()))
                .await
        }

        async fn count(&self, sql: &'static str) -> i64 {
            sqlx::query_scalar(sql)
                .fetch_one(self.t.db.pool())
                .await
                .unwrap()
        }

        fn calls(&self) -> usize {
            self.script.calls.lock().unwrap().len()
        }
    }

    const SNAPSHOT_ROWS: &str = "SELECT COUNT(*) FROM market_data_snapshot_locations";
    const OUTBOX_ROWS: &str = "SELECT COUNT(*) FROM outbox";

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn stores_snapshot_and_outbox_event_atomically() {
        let r = rig(true).await;
        r.reply(Ok(complete(5_000, Some(2_000_000), "\"e1\"")));
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Stored);
        assert_eq!(r.count(SNAPSHOT_ROWS).await, 1);
        assert_eq!(r.count(OUTBOX_ROWS).await, 1);
        let (queue, key): (String, String) =
            sqlx::query_as("SELECT queue, idempotency_key FROM outbox")
                .fetch_one(r.t.db.pool())
                .await
                .unwrap();
        assert_eq!(queue, "jobs:alerts:evaluate");
        assert_eq!(key, format!("snapshot:{}:5000", r.job.subscription_id));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn events_off_writes_no_outbox_row() {
        let r = rig(false).await;
        r.reply(Ok(complete(5_000, None, "\"e1\"")));
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Stored);
        assert_eq!(r.count(OUTBOX_ROWS).await, 0);
        assert_eq!(r.count(SNAPSHOT_ROWS).await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn older_observation_never_replaces_newer() {
        let r = rig(true).await;
        r.reply(Ok(complete(9_000, None, "\"new\"")));
        r.run().await.unwrap();
        r.reply(Ok(OrdersOutcome::Complete {
            orders: vec![input(60_003_760, false, 1)],
            observed_at: UnixMillis(5_000),
            etag: Some("\"old\"".into()),
            expires: None,
            skipped_invalid: 0,
        }));
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Older);
        let (observed, sell): (i64, i64) = sqlx::query_as(
            "SELECT s.observed_at, l.best_sell FROM market_data_snapshots s
             JOIN market_data_snapshot_locations l ON l.subscription_id = s.subscription_id",
        )
        .fetch_one(r.t.db.pool())
        .await
        .unwrap();
        assert_eq!((observed, sell), (9_000, 400));
        assert_eq!(r.count(OUTBOX_ROWS).await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn failed_fetch_keeps_old_snapshot_and_is_transient() {
        let r = rig(true).await;
        r.reply(Ok(complete(5_000, None, "\"e1\"")));
        r.run().await.unwrap();
        r.reply(Err(EsiError::Server(503)));
        let err = r.run().await.unwrap_err();
        assert_eq!(err.category(), ErrorCategory::TransientInfra);
        let observed: i64 = r
            .count("SELECT observed_at FROM market_data_snapshots")
            .await;
        assert_eq!(observed, 5_000);
        assert_eq!(r.count(SNAPSHOT_ROWS).await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn not_modified_only_touches_timestamps_and_emits_no_event() {
        let r = rig(true).await;
        r.reply(Ok(complete(5_000, Some(1_100_000), "\"e1\"")));
        r.run().await.unwrap();
        r.clock.advance(Duration::from_secs(200));
        r.reply(Ok(OrdersOutcome::NotModified {
            expires: Some(UnixMillis(1_500_000)),
        }));
        assert_eq!(r.run().await.unwrap(), CollectOutcome::NotModified);
        // The stored ETag was sent with the request.
        assert_eq!(r.script.calls.lock().unwrap()[1].as_deref(), Some("\"e1\""));
        assert_eq!(
            r.count("SELECT observed_at FROM market_data_snapshots")
                .await,
            5_000
        );
        assert_eq!(
            r.count("SELECT expires_at FROM market_data_snapshots")
                .await,
            1_500_000
        );
        assert_eq!(
            r.count("SELECT fetched_at FROM market_data_snapshots")
                .await,
            1_200_000
        );
        assert_eq!(r.count(OUTBOX_ROWS).await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn released_subscription_is_skipped_without_request() {
        let r = rig(true).await;
        sqlx::query("UPDATE market_data_subscriptions SET demand = 0")
            .execute(r.t.db.pool())
            .await
            .unwrap();
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Skipped);
        assert_eq!(r.calls(), 0);
        let gone = FetchMarketOrders::new(999, market());
        let outcome = r
            .collector
            .collect(&gone, &ctx(r.clock.clone()))
            .await
            .unwrap();
        assert_eq!(outcome, CollectOutcome::Skipped);
        assert_eq!(r.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn early_fire_before_expires_is_skipped() {
        let r = rig(true).await;
        r.reply(Ok(complete(5_000, Some(1_300_000), "\"e1\"")));
        r.run().await.unwrap();
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Skipped);
        assert_eq!(r.calls(), 1);
        r.clock.advance(Duration::from_secs(301));
        r.reply(Ok(complete(6_000, Some(1_900_000), "\"e2\"")));
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Stored);
        assert_eq!(r.calls(), 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn empty_market_stores_unavailable_observation() {
        let r = rig(true).await;
        r.reply(Ok(complete(5_000, None, "\"e1\"")));
        r.run().await.unwrap();
        r.reply(Ok(OrdersOutcome::Complete {
            orders: vec![],
            observed_at: UnixMillis(6_000),
            etag: None,
            expires: None,
            skipped_invalid: 0,
        }));
        assert_eq!(r.run().await.unwrap(), CollectOutcome::Stored);
        assert_eq!(r.count(SNAPSHOT_ROWS).await, 0);
        assert_eq!(
            r.count("SELECT observed_at FROM market_data_snapshots")
                .await,
            6_000
        );
        assert_eq!(
            r.count("SELECT order_count FROM market_data_snapshots")
                .await,
            0
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rate_limited_returns_retry_after() {
        let r = rig(true).await;
        r.reply(Err(EsiError::Throttled {
            retry_after: Duration::from_secs(42),
        }));
        let err = r.run().await.unwrap_err();
        assert_eq!(err.category(), ErrorCategory::RateLimited);
        let job_error = err.into_job_error();
        assert_eq!(job_error.retry_after, Some(Duration::from_secs(42)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn duplicate_delivery_same_observation_emits_one_outbox_row() {
        let r = rig(true).await;
        r.reply(Ok(complete(5_000, None, "\"e1\"")));
        r.reply(Ok(complete(5_000, None, "\"e1\"")));
        r.run().await.unwrap();
        r.run().await.unwrap();
        assert_eq!(r.count(OUTBOX_ROWS).await, 1);
        assert_eq!(r.count(SNAPSHOT_ROWS).await, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn outbox_failure_rolls_back_snapshot() {
        let r = rig(true).await;
        sqlx::raw_sql(
            "CREATE FUNCTION refuse_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
             BEGIN RAISE EXCEPTION 'refused'; END $$;
             CREATE TRIGGER refuse_outbox BEFORE INSERT ON outbox
             FOR EACH ROW EXECUTE FUNCTION refuse_outbox();",
        )
        .execute(r.t.db.pool())
        .await
        .unwrap();
        r.reply(Ok(complete(5_000, None, "\"e1\"")));
        assert!(r.run().await.is_err());
        assert_eq!(
            r.count("SELECT COUNT(*) FROM market_data_snapshots").await,
            0
        );
        assert_eq!(r.count(SNAPSHOT_ROWS).await, 0);
    }
}
