//! End to end for market evaluation and private delivery: mocked ESI, real SQLite and Redis, the real scheduler, dispatcher and
//! supervisor, with the market data and market alerts modules wired as in the binary. Creating
//! alerts starts shared collection; the market events reach the evaluator through the outbox and
//! `jobs:alerts:evaluate`; each crossing is recorded once despite duplicate deliveries; pausing
//! stops collection; another user cannot touch the alerts. Needs `REDIS_URL`.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    CommandAdmission, DiscordUserId, Isk, JobContext, ManualClock, MarketId, Module,
    NotificationPermission, NotificationPolicy, PortError, PriceSide, RegionId, Scope, TypeId,
    UnixMillis,
};
use market_alerts::{
    AlertError, AlertPorts, AlertService, AlertSettings, AlertSpec, DemandSync, Direction,
    Evaluator, MarketAlertsModule, Threshold,
};
use market_data::catalog::{
    CatalogData, CatalogImporter, CatalogRegion, CatalogSearch, CatalogSource, CatalogStation,
    CatalogType, ReleaseInfo,
};
use market_data::{
    DemandPort, EsiHistorySource, EsiOrdersSource, HistoryCollector, MarketDataModule,
    MarketReader, MarketSettings, OrdersCollector, SubscriptionService,
};
use platform_eve::{EsiClient, EsiConfig};
use platform_jobs::{
    Dispatcher, FixedJitter, JobsConfig, Keys, RedisPool, Registry, Scheduler, Streams, Supervisor,
};
use platform_storage::{Database, StorageConfig};
use rust_decimal::Decimal;
use secrecy::SecretString;
use tokio_util::sync::CancellationToken;
use url::Url;
use uuid::Uuid;
use wiremock::matchers::{method, path, query_param};
use wiremock::{Mock, MockServer, ResponseTemplate};

/// Tue 2026-12-15 14:00:00 UTC.
const NOW: i64 = 1_797_343_200_000;
const FORGE: u32 = 10_000_002;
const TRITANIUM: u32 = 34;

// Best sell 3.88 ISK, best buy 3.50 ISK, both in Jita.
const ORDERS: &str = r#"[
 {"duration":90,"is_buy_order":false,"issued":"2026-12-14T17:56:02Z","location_id":60003760,
  "min_volume":1,"order_id":1,"price":3.88,"range":"region","system_id":30000142,
  "type_id":34,"volume_remain":1000,"volume_total":2000},
 {"duration":90,"is_buy_order":true,"issued":"2026-12-14T17:56:02Z","location_id":60003760,
  "min_volume":1,"order_id":2,"price":3.50,"range":"station","system_id":30000142,
  "type_id":34,"volume_remain":500,"volume_total":500}
]"#;

// 7-day regional average 4.75 ISK; the sell price is 18.3 % below it.
const HISTORY: &str = r#"[
 {"average":4.00,"date":"2026-12-13","highest":4.1,"lowest":3.9,"order_count":10,"volume":100},
 {"average":5.00,"date":"2026-12-14","highest":5.1,"lowest":4.9,"order_count":10,"volume":300}
]"#;

struct FixedCatalog;

impl CatalogSource for FixedCatalog {
    fn latest_release(&self) -> BoxFuture<'_, Result<ReleaseInfo, PortError>> {
        Box::pin(async { Ok(release()) })
    }

    fn fetch(&self, _release: &ReleaseInfo) -> BoxFuture<'_, Result<CatalogData, PortError>> {
        Box::pin(async {
            Ok(CatalogData {
                release: release(),
                types: vec![CatalogType {
                    type_id: TypeId::new(TRITANIUM),
                    name: "Tritanium".into(),
                    market_group_id: Some(1857),
                    published: true,
                    volume_micro_m3: None,
                }],
                regions: vec![CatalogRegion {
                    region_id: RegionId::new(FORGE),
                    name: "The Forge".into(),
                }],
                stations: vec![CatalogStation {
                    station_id: 60_003_760,
                    name: "Jita IV - Moon 4".into(),
                    region_id: RegionId::new(FORGE),
                }],
            })
        })
    }
}

fn release() -> ReleaseInfo {
    ReleaseInfo {
        id: "e2e".into(),
        fingerprint: "e2e".into(),
    }
}

/// Every user has consented; the command limit never refuses.
struct Allowed;

#[derive(Default)]
struct Inbox(std::sync::Mutex<Vec<kernel::DirectMessage>>);
impl kernel::NotificationSink for Inbox {
    fn send_direct(
        &self,
        user: DiscordUserId,
        m: &kernel::DirectMessage,
    ) -> BoxFuture<'_, Result<(), kernel::DeliveryFailure>> {
        assert_eq!(user, DiscordUserId::new(1));
        self.0.lock().unwrap().push(m.clone());
        Box::pin(async { Ok(()) })
    }
}

impl NotificationPolicy for Allowed {
    fn block(
        &self,
        _: DiscordUserId,
        _: kernel::DeliveryBlock,
        _: UnixMillis,
    ) -> BoxFuture<'_, Result<(), PortError>> {
        panic!("unexpected permanent rejection")
    }
    fn permission(
        &self,
        _user: DiscordUserId,
    ) -> BoxFuture<'_, Result<NotificationPermission, PortError>> {
        Box::pin(async { Ok(NotificationPermission::Allowed) })
    }
}

impl CommandAdmission for Allowed {
    fn admit(&self, _user: DiscordUserId) -> bool {
        true
    }
}

fn market() -> MarketId {
    MarketId {
        region: RegionId::new(FORGE),
        type_id: TypeId::new(TRITANIUM),
    }
}

fn jobs_config() -> JobsConfig {
    JobsConfig {
        redis_url: SecretString::from(
            std::env::var("REDIS_URL")
                .expect("REDIS_URL must be set; see docs/development/testing.md"),
        ),
        key_namespace: format!("test-{}", Uuid::new_v4()),
        stream_max_len: 10_000,
        lease_ttl: Duration::from_secs(30),
        reclaim_idle: Duration::from_millis(300),
        global_concurrency: 4,
        default_timeout: Duration::from_secs(5),
        default_max_attempts: 3,
        retry_base: Duration::from_secs(5),
        retry_max: Duration::from_secs(600),
        outbox_batch: 100,
        outbox_poll_interval: Duration::from_millis(50),
        scheduler_interval: Duration::from_millis(50),
        backpressure_limit: 5_000,
        job_retention: Duration::from_secs(14 * 86_400),
    }
}

async fn wait_until<F, Fut>(what: &str, mut check: F)
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = bool>,
{
    tokio::time::timeout(Duration::from_secs(15), async {
        while !check().await {
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap_or_else(|_| panic!("timed out waiting for: {what}"));
}

async fn scalar(db: &Database, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql).fetch_one(db.pool()).await.unwrap()
}

fn ctx(clock: Arc<ManualClock>) -> JobContext {
    JobContext {
        job_id: Uuid::new_v4(),
        correlation_id: Uuid::new_v4(),
        attempt: 1,
        idempotency_key: "manual".into(),
        clock,
        cancel: CancellationToken::new(),
    }
}

#[tokio::test]
async fn alerts_drive_collection_and_record_each_crossing_once() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/orders")))
        .and(query_param("page", "1"))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("x-pages", "1")
                .insert_header("last-modified", "Tue, 15 Dec 2026 13:59:00 GMT")
                .insert_header("etag", "\"o1\"")
                .insert_header("expires", "Tue, 15 Dec 2026 14:04:00 GMT")
                .set_body_string(ORDERS),
        )
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/history")))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("etag", "\"h1\"")
                .insert_header("expires", "Wed, 16 Dec 2026 11:05:00 GMT")
                .set_body_string(HISTORY),
        )
        .mount(&server)
        .await;

    let dir = tempfile::tempdir().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("e2e.db"),
        max_connections: 1,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let cfg = jobs_config();
    let keys = Keys::new(&cfg.key_namespace).unwrap();
    let redis = RedisPool::connect(&cfg).await.unwrap();
    Streams::ensure_groups(&redis, &keys).await.unwrap();
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));

    let importer = Arc::new(CatalogImporter::new(
        db.clone(),
        Arc::new(FixedCatalog),
        clock.clone(),
    ));
    importer.import().await.unwrap();
    let esi = Arc::new(
        EsiClient::new(
            EsiConfig {
                base_url: Url::parse(&server.uri()).unwrap(),
                user_agent: "e2e".into(),
                compatibility_date: "2026-12-01".into(),
                timeout: Duration::from_secs(5),
                token_reserve: 0,
                max_body_bytes: 1 << 20,
            },
            clock.clone(),
        )
        .unwrap(),
    );
    let market_module = MarketDataModule::new(importer)
        .with_orders(Arc::new(OrdersCollector::new(
            db.clone(),
            clock.clone(),
            Arc::new(EsiOrdersSource(esi.clone())),
            true,
        )))
        .with_history(Arc::new(HistoryCollector::new(
            db.clone(),
            clock.clone(),
            Arc::new(EsiHistorySource(esi)),
            vec![7, 30],
            true,
        )));
    let subscriptions = Arc::new(SubscriptionService::new(
        db.clone(),
        clock.clone(),
        MarketSettings {
            orders_interval: Duration::from_secs(300),
            history_interval: Duration::from_secs(86_400),
        },
    ));
    let reader = Arc::new(MarketReader::new(
        db.clone(),
        clock.clone(),
        Duration::from_secs(15 * 60),
    ));
    let demand = Arc::new(DemandSync::new(
        db.clone(),
        Arc::new(DemandPort(subscriptions.clone())),
    ));
    let evaluator = Arc::new(Evaluator::new(
        db.clone(),
        reader.clone(),
        Arc::new(Allowed),
        demand.clone(),
        clock.clone(),
    ));
    let alerts = AlertService::new(
        db.clone(),
        AlertPorts {
            demand: demand.clone(),
            catalog: Arc::new(CatalogSearch::new(db.clone())),
            view: reader,
            admission: Arc::new(Allowed),
            policy: Arc::new(Allowed),
        },
        clock.clone(),
        AlertSettings {
            cooldown: Duration::from_secs(1800),
            max_alerts_per_user: 25,
            periods_days: vec![7, 30],
            default_region: RegionId::new(FORGE),
        },
    );

    let mut registry = Registry::new();
    market_module.register_jobs(&mut registry);
    let inbox = Arc::new(Inbox::default());
    MarketAlertsModule::new(
        evaluator.clone(),
        Arc::new(market_alerts::NotificationWorker::new(
            db.clone(),
            Arc::new(CatalogSearch::new(db.clone())),
            Arc::new(Allowed),
            inbox.clone(),
        )),
    )
    .register_jobs(&mut registry);
    let jitter = Arc::new(FixedJitter(1.0));
    let supervisor = Supervisor::new(
        db.clone(),
        redis.clone(),
        keys.clone(),
        cfg.clone(),
        registry.finish().unwrap(),
        clock.clone(),
        jitter.clone(),
    );
    let shutdown = CancellationToken::new();
    let run = tokio::spawn({
        let shutdown = shutdown.clone();
        async move { supervisor.run(shutdown, Duration::from_secs(2)).await }
    });
    let scheduler = Scheduler::new(
        db.clone(),
        redis.clone(),
        keys.clone(),
        cfg.clone(),
        clock.clone(),
        jitter.clone(),
    );
    let dispatcher = Dispatcher::new(db.clone(), redis, keys, cfg, clock.clone(), jitter);

    let owner = DiscordUserId::new(1);
    // Sell at or above 3.50 ISK in Jita: holds immediately (3.88).
    let price_alert = alerts
        .create(
            owner,
            AlertSpec {
                market: market(),
                scope: Scope::Location(60_003_760),
                side: PriceSide::Sell,
                threshold: Threshold::absolute(Isk::from_hundredths(350), Direction::Above)
                    .unwrap(),
                repeat: true,
            },
        )
        .await
        .unwrap();
    // Sell at least 15 % below the 7-day average: holds once the baseline exists.
    let average_alert = alerts
        .create(
            owner,
            AlertSpec {
                market: market(),
                scope: Scope::Region,
                side: PriceSide::Sell,
                threshold: Threshold::percentage(Decimal::from(15), Direction::Below, 7).unwrap(),
                repeat: true,
            },
        )
        .await
        .unwrap();
    // Two alerts on one market: one shared subscription with two holders, one schedule pair.
    assert_eq!(
        scalar(&db, "SELECT COUNT(*) FROM market_data_subscriptions").await,
        1
    );
    assert_eq!(
        scalar(&db, "SELECT demand FROM market_data_subscriptions").await,
        2
    );
    assert_eq!(scalar(&db, "SELECT COUNT(*) FROM scheduled_jobs").await, 2);

    wait_until("both alerts triggered", || async {
        scheduler.tick().await.unwrap();
        dispatcher.tick().await.unwrap();
        scalar(
            &db,
            "SELECT COUNT(*) FROM market_alerts_events WHERE outcome = 'triggered'",
        )
        .await
            == 2
    })
    .await;
    // Replay the evaluation after both durable crossings exist.
    for _ in 0..3 {
        evaluator
            .evaluate_market(market(), &ctx(clock.clone()))
            .await
            .unwrap();
    }
    let rows: Vec<(i64, String, i64, Option<i64>)> = sqlx::query_as(
        "SELECT alert_id, delivery, price, baseline FROM market_alerts_events ORDER BY alert_id",
    )
    .fetch_all(db.pool())
    .await
    .unwrap();
    assert_eq!(
        rows,
        vec![
            (price_alert.0, "pending".to_owned(), 388, None),
            (average_alert.0, "pending".to_owned(), 388, Some(475)),
        ]
    );

    wait_until("both notifications sent", || async {
        dispatcher.tick().await.unwrap();
        scalar(
            &db,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='sent'",
        )
        .await
            == 2
    })
    .await;
    let messages = inbox.0.lock().unwrap().clone();
    assert_eq!(messages.len(), 2);
    assert_ne!(messages[0].nonce, messages[1].nonce);
    assert!(messages.iter().all(|m| m.body.contains("3.88 ISK")));
    assert!(messages.iter().any(|m| m.body.contains("4.75 ISK")));
    let pause = &messages
        .iter()
        .find(|m| m.body.contains("Jita IV"))
        .unwrap()
        .actions[0]
        .id;
    assert_eq!(
        alerts
            .notification_action(DiscordUserId::new(2), pause)
            .await,
        Err(AlertError::NotFound)
    );
    // Listing shows live data; another user sees nothing and cannot change anything.
    let list = alerts.list(owner).await.unwrap();
    assert_eq!(list.len(), 2);
    assert_eq!(list[0].price.price, Some(Isk::from_hundredths(388)));
    assert_eq!(list[0].location_name.as_deref(), Some("Jita IV - Moon 4"));
    let stranger = DiscordUserId::new(2);
    assert!(alerts.list(stranger).await.unwrap().is_empty());
    assert_eq!(
        alerts.delete(stranger, price_alert).await,
        Err(AlertError::NotFound)
    );

    // Pausing both releases the market: collection stops and no further requests are made.
    alerts.notification_action(owner, pause).await.unwrap();
    assert_eq!(scalar(&db, "SELECT COUNT(*) FROM scheduled_jobs").await, 2);
    alerts.pause(owner, average_alert).await.unwrap();
    assert_eq!(scalar(&db, "SELECT COUNT(*) FROM scheduled_jobs").await, 0);
    let before = server.received_requests().await.unwrap().len();
    clock.advance(Duration::from_secs(2 * 86_400));
    for _ in 0..20 {
        scheduler.tick().await.unwrap();
        dispatcher.tick().await.unwrap();
        tokio::task::yield_now().await;
    }
    assert_eq!(server.received_requests().await.unwrap().len(), before);

    // A restart's reconcile keeps paused alerts released and re-holds after a resume.
    assert!(demand.reconcile().await.unwrap().is_empty());
    assert_eq!(
        scalar(&db, "SELECT demand FROM market_data_subscriptions").await,
        0
    );
    alerts.resume(owner, price_alert).await.unwrap();
    assert_eq!(
        scalar(&db, "SELECT demand FROM market_data_subscriptions").await,
        1
    );

    shutdown.cancel();
    run.await.unwrap().unwrap();
}
