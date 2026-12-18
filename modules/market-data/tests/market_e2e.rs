//! End to end: mocked ESI, real SQLite and Redis, the real scheduler, dispatcher and supervisor.
//! A subscribed market gets a snapshot, an alerts event and a baseline; releasing it stops all
//! requests. Needs `REDIS_URL` (see `docs/development/testing.md`).
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, ManualClock, MarketId, Module, Queue, RegionId, TypeId, UnixMillis};
use market_data::catalog::{
    CatalogData, CatalogImporter, CatalogRegion, CatalogSource, CatalogStation, CatalogType,
    ReleaseInfo,
};
use market_data::{
    EsiHistorySource, EsiOrdersSource, HistoryCollector, MarketDataModule, MarketSettings,
    OrdersCollector, SubscriptionService,
};
use platform_eve::{EsiClient, EsiConfig};
use platform_jobs::{
    Dispatcher, FixedJitter, JobsConfig, Keys, RedisPool, Registry, Scheduler, Streams, Supervisor,
};
use platform_storage::{Database, StorageConfig};
use secrecy::SecretString;
use tokio_util::sync::CancellationToken;
use url::Url;
use uuid::Uuid;
use wiremock::matchers::{method, path, query_param};
use wiremock::{Mock, MockServer, ResponseTemplate};

/// Tue 2026-12-15 14:00:00 UTC, epoch day 20802.
const NOW: i64 = 1_797_343_200_000;
const FORGE: u32 = 10_000_002;
const TRITANIUM: u32 = 34;

const ORDERS: &str = r#"[
 {"duration":90,"is_buy_order":false,"issued":"2026-12-14T17:56:02Z","location_id":60003760,
  "min_volume":1,"order_id":1,"price":3.88,"range":"region","system_id":30000142,
  "type_id":34,"volume_remain":1000,"volume_total":2000},
 {"duration":90,"is_buy_order":true,"issued":"2026-12-14T17:56:02Z","location_id":60003760,
  "min_volume":1,"order_id":2,"price":3.50,"range":"station","system_id":30000142,
  "type_id":34,"volume_remain":500,"volume_total":500}
]"#;

// Today (2026-12-15) is incomplete and must not count.
const HISTORY: &str = r#"[
 {"average":4.00,"date":"2026-12-13","highest":4.1,"lowest":3.9,"order_count":10,"volume":100},
 {"average":5.00,"date":"2026-12-14","highest":5.1,"lowest":4.9,"order_count":10,"volume":300},
 {"average":9.00,"date":"2026-12-15","highest":9.1,"lowest":8.9,"order_count":10,"volume":999}
]"#;

struct FixedCatalog;

impl CatalogSource for FixedCatalog {
    fn latest_release(
        &self,
    ) -> futures_util::future::BoxFuture<'_, Result<ReleaseInfo, kernel::PortError>> {
        Box::pin(async { Ok(release()) })
    }

    fn fetch(
        &self,
        _release: &ReleaseInfo,
    ) -> futures_util::future::BoxFuture<'_, Result<CatalogData, kernel::PortError>> {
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
    for _ in 0..1_000 {
        if check().await {
            return;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    panic!("timed out waiting for: {what}");
}

async fn scalar(db: &Database, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql).fetch_one(db.pool()).await.unwrap()
}

#[tokio::test]
async fn subscribed_market_is_collected_and_release_stops_all_requests() {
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
        max_connections: 4,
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
    let module = MarketDataModule::new(importer)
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
    let mut registry = Registry::new();
    module.register_jobs(&mut registry);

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
    let dispatcher = Dispatcher::new(
        db.clone(),
        redis.clone(),
        keys.clone(),
        cfg.clone(),
        clock.clone(),
        jitter,
    );
    let subscriptions = SubscriptionService::new(
        db.clone(),
        clock.clone(),
        MarketSettings {
            orders_interval: Duration::from_secs(300),
            history_interval: Duration::from_secs(86_400),
        },
    );

    subscriptions.hold("test:1", market()).await.unwrap();
    wait_until("snapshot and baseline", || async {
        scheduler.tick().await.unwrap();
        dispatcher.tick().await.unwrap();
        scalar(&db, "SELECT COUNT(*) FROM market_data_snapshots").await == 1
            && scalar(&db, "SELECT COUNT(*) FROM market_data_baselines").await == 2
    })
    .await;

    assert_eq!(
        scalar(&db, "SELECT best_sell FROM market_data_snapshot_locations").await,
        388
    );
    assert_eq!(
        scalar(&db, "SELECT best_buy FROM market_data_snapshot_locations").await,
        350
    );
    // (4.00 x 100 + 5.00 x 300) / 400 = 4.75; today's row is not counted.
    assert_eq!(
        scalar(
            &db,
            "SELECT average FROM market_data_baselines WHERE window_days = 7"
        )
        .await,
        475
    );
    // Both events reached the alerts stream through the outbox and dispatcher.
    wait_until("events on the alerts stream", || async {
        dispatcher.tick().await.unwrap();
        Streams::depth(&redis, &keys, Queue::AlertsEvaluate)
            .await
            .unwrap()
            == 2
    })
    .await;

    subscriptions.release("test:1").await.unwrap();
    assert_eq!(scalar(&db, "SELECT COUNT(*) FROM scheduled_jobs").await, 0);
    let before = server.received_requests().await.unwrap().len();
    clock.advance(Duration::from_secs(2 * 86_400));
    for _ in 0..20 {
        scheduler.tick().await.unwrap();
        dispatcher.tick().await.unwrap();
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    assert_eq!(server.received_requests().await.unwrap().len(), before);

    shutdown.cancel();
    run.await.unwrap().unwrap();
    let _ = clock.now();
}
