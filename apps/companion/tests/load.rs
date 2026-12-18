//! Opt-in load measurement (Phase 7). Seeds a realistic population through the real services,
//! runs collection, evaluation and delivery through the real scheduler, dispatcher and supervisor
//! against a mocked ESI and a counting Discord sink, and prints timings. Run with
//! `LOAD_USERS=1000 LOAD_ALERTS_PER_USER=10 LOAD_MARKETS=1000 cargo test -p companion --release
//! --test load -- --ignored --nocapture` (needs `REDIS_URL`); the defaults are a small smoke size.
//! Results and their limits are recorded in `docs/development/testing.md`.
//!
//! `LOAD_SAMPLING=1` also runs the Phase 9 monitoring sampler (a sample per simulated minute,
//! every provider real) so two runs of the same population can be compared: the monitoring
//! overhead is the difference between the `LOAD_SAMPLING=0` and `LOAD_SAMPLING=1` lines.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod redis_cleanup;

use std::sync::{Arc, Mutex};
use std::time::Duration;

use companion::monitoring::{Monitoring, PlatformMonitor, PROVIDER_TIMEOUT};
use companion::sampler::Sampler;

use futures_util::future::BoxFuture;
use kernel::{
    Clock as _, CommandAdmission, DeliveryBlock, DeliveryFailure, DirectMessage, DiscordUserId,
    Isk, ManualClock, MarketId, Module, NotificationPermission, NotificationPolicy,
    NotificationSink, PortError, PriceSide, RegionId, Scope, Thresholds, TypeId, UnixMillis,
};
use market_alerts::{
    AlertPorts, AlertService, AlertSettings, AlertSpec, DemandSync, Direction, Evaluator,
    MarketAlertsModule, NotificationWorker, Threshold,
};
use market_data::catalog::{
    CatalogData, CatalogImporter, CatalogRegion, CatalogSearch, CatalogSource, CatalogStation,
    CatalogType, ReleaseInfo,
};
use market_data::{
    DemandPort, EsiHistorySource, EsiOrdersSource, HistoryCollector, MarketDataModule,
    MarketReader, MarketSettings, OrdersCollector, SubscriptionService,
};
use platform_discord::{ConnectionStage, GatewayHealth};
use platform_eve::{EsiClient, EsiConfig};
use platform_jobs::{
    Dispatcher, FixedJitter, JobsConfig, Keys, RedisPool, Registry, Scheduler, Streams, Supervisor,
};
use platform_storage::{Database, StorageConfig};
use secrecy::SecretString;
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;
use url::Url;
use uuid::Uuid;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

/// Tue 2026-12-15 14:00:00 UTC.
const NOW: i64 = 1_797_343_200_000;
const FORGE: u32 = 10_000_002;
const JITA: u64 = 60_003_760;

const FIRST_TYPE: u32 = 1_000;

/// The mocked ESI stamps every order book "one minute ago" on the test clock, so data never goes
/// stale just because the virtual time advanced (the real ESI regenerates it every few minutes).
static MOCK_NOW_MS: std::sync::atomic::AtomicI64 = std::sync::atomic::AtomicI64::new(NOW);

/// RFC 7231 date for a Unix time in milliseconds.
fn http_date(ms: i64) -> String {
    let secs = ms.div_euclid(1000);
    let days = secs.div_euclid(86_400);
    let rem = secs.rem_euclid(86_400);
    // Civil date from days since 1970-01-01 (Howard Hinnant's algorithm).
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1_460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = yoe + era * 400 + i64::from(month <= 2);
    const MONTHS: [&str; 12] = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ];
    const WEEKDAYS: [&str; 7] = ["Thu", "Fri", "Sat", "Sun", "Mon", "Tue", "Wed"];
    format!(
        "{}, {day:02} {} {year} {:02}:{:02}:{:02} GMT",
        WEEKDAYS[days.rem_euclid(7) as usize],
        MONTHS[(month - 1) as usize],
        rem / 3_600,
        rem % 3_600 / 60,
        rem % 60
    )
}

fn env_usize(key: &str, default: usize) -> usize {
    std::env::var(key)
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(default)
}

fn orders_body(type_id: u32) -> String {
    format!(
        r#"[{{"duration":90,"is_buy_order":false,"issued":"2026-12-14T17:56:02Z","location_id":60003760,"min_volume":1,"order_id":{type_id},"price":3.88,"range":"region","system_id":30000142,"type_id":{type_id},"volume_remain":1000,"volume_total":2000}}]"#
    )
}

fn history_body() -> &'static str {
    r#"[{"average":4.00,"date":"2026-12-13","highest":4.1,"lowest":3.9,"order_count":10,"volume":100}]"#
}

fn type_id_of(request: &wiremock::Request) -> u32 {
    request
        .url
        .query_pairs()
        .find(|(k, _)| k == "type_id")
        .and_then(|(_, v)| v.parse().ok())
        .unwrap_or(FIRST_TYPE)
}

struct FixedCatalog;

impl CatalogSource for FixedCatalog {
    fn latest_release(&self) -> BoxFuture<'_, Result<ReleaseInfo, PortError>> {
        Box::pin(async { Ok(release()) })
    }

    fn fetch(&self, _release: &ReleaseInfo) -> BoxFuture<'_, Result<CatalogData, PortError>> {
        Box::pin(async {
            Ok(CatalogData {
                release: release(),
                types: (0..env_usize("LOAD_MARKETS", 20) as u32)
                    .map(|i| CatalogType {
                        type_id: TypeId::new(FIRST_TYPE + i),
                        name: format!("Type {i}"),
                        market_group_id: Some(1857),
                        published: true,
                        volume_micro_m3: None,
                    })
                    .collect(),
                regions: vec![CatalogRegion {
                    region_id: RegionId::new(FORGE),
                    name: "The Forge".into(),
                }],
                stations: vec![CatalogStation {
                    station_id: JITA,
                    name: "Jita IV - Moon 4".into(),
                    region_id: RegionId::new(FORGE),
                }],
            })
        })
    }
}

fn release() -> ReleaseInfo {
    ReleaseInfo {
        id: "ops".into(),
        fingerprint: "ops".into(),
    }
}

struct Allowed;

impl NotificationPolicy for Allowed {
    fn block(
        &self,
        _: DiscordUserId,
        _: DeliveryBlock,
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

/// Records every direct message with its recipient.
#[derive(Default)]
struct Inbox(Mutex<Vec<(DiscordUserId, DirectMessage)>>);

impl Inbox {
    fn count(&self) -> usize {
        self.0.lock().unwrap().len()
    }
}

impl NotificationSink for Inbox {
    fn send_direct(
        &self,
        user: DiscordUserId,
        message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        self.0.lock().unwrap().push((user, message.clone()));
        Box::pin(async { Ok(()) })
    }
}

fn market_of(index: usize) -> MarketId {
    MarketId {
        region: RegionId::new(FORGE),
        type_id: TypeId::new(FIRST_TYPE + index as u32),
    }
}

fn jobs_config(namespace: &str) -> JobsConfig {
    JobsConfig {
        redis_url: SecretString::from(
            std::env::var("REDIS_URL")
                .expect("REDIS_URL must be set; see docs/development/testing.md"),
        ),
        key_namespace: namespace.to_owned(),
        stream_max_len: 10_000,
        lease_ttl: Duration::from_secs(30),
        reclaim_idle: Duration::from_millis(300),
        global_concurrency: 8,
        default_timeout: Duration::from_secs(5),
        default_max_attempts: 3,
        retry_base: Duration::from_secs(5),
        retry_max: Duration::from_secs(600),
        outbox_batch: 100,
        outbox_poll_interval: Duration::from_millis(50),
        scheduler_interval: Duration::from_millis(50),
        backpressure_limit: 100_000,
        job_retention: Duration::from_secs(14 * 86_400),
    }
}

async fn wait_until<F, Fut>(what: &str, mut check: F)
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = bool>,
{
    tokio::time::timeout(Duration::from_secs(20), async {
        while !check().await {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    })
    .await
    .unwrap_or_else(|_| panic!("timed out waiting for: {what}"));
}

async fn scalar(db: &Database, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql).fetch_one(db.pool()).await.unwrap()
}

async fn mount_market(server: &MockServer) {
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/orders")))
        .respond_with(|request: &wiremock::Request| {
            ResponseTemplate::new(200)
                .insert_header("x-pages", "1")
                .insert_header(
                    "last-modified",
                    http_date(MOCK_NOW_MS.load(std::sync::atomic::Ordering::Relaxed) - 60_000),
                )
                .insert_header("expires", "Tue, 15 Dec 2026 14:04:00 GMT")
                .set_body_string(orders_body(type_id_of(request)))
        })
        .mount(server)
        .await;
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/history")))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("etag", "\"h1\"")
                .insert_header("expires", "Wed, 16 Dec 2026 11:05:00 GMT")
                .set_body_string(history_body()),
        )
        .mount(server)
        .await;
}

async fn requests_to(server: &MockServer, suffix: &str) -> usize {
    server
        .received_requests()
        .await
        .unwrap()
        .iter()
        .filter(|r| r.url.path().ends_with(suffix))
        .count()
}

/// The Redis-facing half of the application: what a restart rebuilds.
struct Workers {
    redis: RedisPool,
    keys: Keys,
    scheduler: Scheduler,
    dispatcher: Dispatcher,
    shutdown: CancellationToken,
    supervisor: JoinHandle<()>,
}

/// The full stack over one database; Redis can be replaced to simulate a restart or a loss.
struct Rig {
    db: Database,
    _dir: tempfile::TempDir,
    server: MockServer,
    clock: Arc<ManualClock>,
    inbox: Arc<Inbox>,
    alerts: AlertService,
    evaluator: Arc<Evaluator>,
    esi: Arc<EsiClient>,
    workers: Option<Workers>,
}

impl Rig {
    async fn start(server: MockServer) -> Rig {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::connect(&StorageConfig {
            path: dir.path().join("ops.db"),
            max_connections: 5,
            busy_timeout: Duration::from_secs(5),
        })
        .await
        .unwrap();
        db.migrate().await.unwrap();
        let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
        CatalogImporter::new(db.clone(), Arc::new(FixedCatalog), clock.clone())
            .import()
            .await
            .unwrap();
        let esi = Arc::new(
            EsiClient::new(
                EsiConfig {
                    base_url: Url::parse(&server.uri()).unwrap(),
                    user_agent: "ops-e2e".into(),
                    compatibility_date: "2026-12-01".into(),
                    timeout: Duration::from_secs(5),
                    token_reserve: 0,
                    max_body_bytes: 1 << 20,
                },
                clock.clone(),
            )
            .unwrap(),
        );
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
            Arc::new(DemandPort(subscriptions)),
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
                demand,
                catalog: Arc::new(CatalogSearch::new(db.clone())),
                view: reader,
                admission: Arc::new(Allowed),
                policy: Arc::new(Allowed),
            },
            clock.clone(),
            AlertSettings {
                cooldown: Duration::from_secs(1800),
                max_alerts_per_user: 1_000,
                periods_days: vec![7, 30],
                default_region: RegionId::new(FORGE),
            },
        );
        let mut rig = Rig {
            db,
            _dir: dir,
            server,
            clock,
            inbox: Arc::new(Inbox::default()),
            alerts,
            evaluator,
            esi,
            workers: None,
        };
        rig.workers = Some(rig.build_workers().await);
        rig
    }

    async fn build_workers(&self) -> Workers {
        let cfg = jobs_config(&format!("test-{}", Uuid::new_v4()));
        let keys = Keys::new(&cfg.key_namespace).unwrap();
        let redis = RedisPool::connect(&cfg).await.unwrap();
        Streams::ensure_groups(&redis, &keys).await.unwrap();
        let importer = Arc::new(CatalogImporter::new(
            self.db.clone(),
            Arc::new(FixedCatalog),
            self.clock.clone(),
        ));
        let market_module = MarketDataModule::new(importer)
            .with_orders(Arc::new(OrdersCollector::new(
                self.db.clone(),
                self.clock.clone(),
                Arc::new(EsiOrdersSource(self.esi.clone())),
                true,
            )))
            .with_history(Arc::new(HistoryCollector::new(
                self.db.clone(),
                self.clock.clone(),
                Arc::new(EsiHistorySource(self.esi.clone())),
                vec![7, 30],
                true,
            )));
        let mut registry = Registry::new();
        market_module.register_jobs(&mut registry);
        MarketAlertsModule::new(
            self.evaluator.clone(),
            Arc::new(NotificationWorker::new(
                self.db.clone(),
                Arc::new(CatalogSearch::new(self.db.clone())),
                Arc::new(Allowed),
                self.inbox.clone(),
            )),
        )
        .register_jobs(&mut registry);
        let jitter = Arc::new(FixedJitter(1.0));
        let supervisor = Supervisor::new(
            self.db.clone(),
            redis.clone(),
            keys.clone(),
            cfg.clone(),
            registry.finish().unwrap(),
            self.clock.clone(),
            jitter.clone(),
        );
        let shutdown = CancellationToken::new();
        let handle = tokio::spawn({
            let shutdown = shutdown.clone();
            async move {
                let _ = supervisor.run(shutdown, Duration::from_secs(2)).await;
            }
        });
        Workers {
            redis: redis.clone(),
            keys: keys.clone(),
            scheduler: Scheduler::new(
                self.db.clone(),
                redis.clone(),
                keys.clone(),
                cfg.clone(),
                self.clock.clone(),
                jitter.clone(),
            ),
            dispatcher: Dispatcher::new(
                self.db.clone(),
                redis,
                keys,
                cfg,
                self.clock.clone(),
                jitter,
            ),
            shutdown,
            supervisor: handle,
        }
    }

    /// The sampler as `wiring::monitoring` builds it, over this rig.
    fn sampler(&self) -> Sampler {
        let market = Arc::new(market_data::MarketMonitor::new(
            self.db.clone(),
            Duration::from_secs(300),
        ));
        let redis = self.workers().redis.clone();
        let gateway = Arc::new(GatewayHealth::new());
        gateway.observe(0, ConnectionStage::Connected);
        let platform = PlatformMonitor::new(
            self.db.clone(),
            move || {
                let redis = redis.clone();
                async move { redis.ping().await.is_ok() }
            },
            gateway,
            self.esi.stats(),
            PROVIDER_TIMEOUT,
        );
        let monitoring = Arc::new(Monitoring::new(
            vec![
                market.clone(),
                Arc::new(market_alerts::EvaluationMonitor::new(
                    self.db.clone(),
                    market.clone(),
                    market,
                    Duration::from_secs(15 * 60),
                    UnixMillis(NOW),
                )),
                Arc::new(market_alerts::DeliveryMonitor::new(self.db.clone())),
            ],
            Arc::new(platform),
            PROVIDER_TIMEOUT,
        ));
        Sampler::new(
            monitoring,
            self.db.clone(),
            Thresholds::new(Duration::from_secs(300), Duration::from_secs(15 * 60)),
            self.clock.clone(),
        )
    }

    fn workers(&self) -> &Workers {
        self.workers.as_ref().unwrap()
    }

    async fn tick(&self) {
        self.workers().scheduler.tick().await.unwrap();
        self.workers().dispatcher.tick().await.unwrap();
    }

    async fn stop_workers(&mut self) {
        if let Some(w) = self.workers.take() {
            w.shutdown.cancel();
            w.supervisor.await.unwrap();
            redis_cleanup::remove_namespace(&w.redis, &w.keys).await;
        }
    }

    async fn stop(mut self) {
        self.stop_workers().await;
    }
}

/// Resident and peak resident memory of this process in KiB, from `/proc/self/status`.
fn rss_kib() -> (u64, u64) {
    let status = std::fs::read_to_string("/proc/self/status").unwrap_or_default();
    let field = |name: &str| {
        status
            .lines()
            .find_map(|l| l.strip_prefix(name))
            .and_then(|v| v.trim().trim_end_matches("kB").trim().parse().ok())
            .unwrap_or(0)
    };
    (field("VmRSS:"), field("VmHWM:"))
}

/// Count and total seconds of the database write-wait histogram (`BEGIN IMMEDIATE` waits).
fn write_wait(db: &Database) -> (u64, f64) {
    let mut out = observability::PromText::new();
    out.histogram("w", "w", db.write_wait());
    let text = out.finish();
    let number = |suffix: &str| {
        text.lines()
            .find_map(|l| l.strip_prefix(suffix))
            .and_then(|v| v.trim().parse::<f64>().ok())
            .unwrap_or(0.0)
    };
    (number("w_count ") as u64, number("w_sum "))
}

fn price_alert(index: usize) -> AlertSpec {
    AlertSpec {
        market: market_of(index),
        scope: Scope::Location(JITA),
        side: PriceSide::Sell,
        // Far below the mocked 3.88 ISK price, so every alert crosses: the worst-case burst.
        threshold: Threshold::absolute(Isk::from_hundredths(100), Direction::Above).unwrap(),
        repeat: true,
    }
}

#[tokio::test]
#[ignore = "load measurement; run explicitly, see the module documentation"]
async fn population_collects_evaluates_delivers_and_backs_up() {
    let users = env_usize("LOAD_USERS", 50);
    let per_user = env_usize("LOAD_ALERTS_PER_USER", 5);
    let markets = env_usize("LOAD_MARKETS", 20);
    assert!(
        per_user <= markets,
        "alerts of one user use distinct markets"
    );
    let total = users * per_user;

    let server = MockServer::start().await;
    mount_market(&server).await;
    let rig = Rig::start(server).await;

    let started = std::time::Instant::now();
    for u in 0..users {
        for k in 0..per_user {
            rig.alerts
                .create(
                    DiscordUserId::new(u as u64 + 1),
                    price_alert((u * per_user + k) % markets),
                )
                .await
                .unwrap();
        }
    }
    let seeded = started.elapsed();

    let sampling = std::env::var("LOAD_SAMPLING").is_ok_and(|v| v == "1");
    let sampler = sampling.then(|| rig.sampler());
    let mut sample_times: Vec<Duration> = Vec::new();
    let mut last_sample = rig.clock.now().0;
    let (_, peak_before) = rss_kib();
    let drive = std::time::Instant::now();
    rig.clock.advance(Duration::from_secs(331));
    MOCK_NOW_MS.store(rig.clock.now().0, std::sync::atomic::Ordering::Relaxed);
    let mut rounds = 0u32;
    tokio::time::timeout(Duration::from_secs(1_800), async {
        while rig.inbox.count() < total {
            rig.tick().await;
            rig.clock.advance(Duration::from_secs(30));
            MOCK_NOW_MS.store(rig.clock.now().0, std::sync::atomic::Ordering::Relaxed);
            rounds += 1;
            // One sample per simulated minute, as the real schedule would take.
            if let Some(sampler) = &sampler {
                if rig.clock.now().0 - last_sample >= 60_000 {
                    last_sample = rig.clock.now().0;
                    let t = std::time::Instant::now();
                    sampler.sample(rig.clock.now()).await.unwrap();
                    sample_times.push(t.elapsed());
                }
            }
            if rounds == 300 {
                for q in [
                    "SELECT outcome || ' ' || COUNT(*) FROM market_alerts_events GROUP BY outcome",
                    "SELECT state || ' ' || COUNT(*) FROM market_alerts_notifications GROUP BY state",
                    "SELECT status || ' ' || COUNT(*) FROM job_executions GROUP BY status",
                    "SELECT status || ' ' || COUNT(*) FROM outbox GROUP BY status",
                ] {
                    let rows: Vec<String> =
                        sqlx::query_scalar(q).fetch_all(rig.db.pool()).await.unwrap();
                    eprintln!("LOAD diag {q}: {rows:?}");
                }
            }
            if rounds.is_multiple_of(100) {
                eprintln!(
                    "LOAD progress rounds={rounds} delivered={} snapshots={} outbox_pending={}",
                    rig.inbox.count(),
                    scalar(&rig.db, "SELECT COUNT(*) FROM market_data_snapshots").await,
                    scalar(
                        &rig.db,
                        "SELECT COUNT(*) FROM outbox WHERE published_at IS NULL"
                    )
                    .await,
                );
            }
            tokio::time::sleep(Duration::from_millis(1)).await;
        }
    })
    .await
    .expect("every notification delivered within 30 minutes");
    let delivered = drive.elapsed();
    wait_until("all notifications recorded as sent", || async {
        rig.tick().await;
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'",
        )
        .await
            == total as i64
    })
    .await;

    let orders_requests = requests_to(&rig.server, "/orders").await;
    let history_requests = requests_to(&rig.server, "/history").await;
    assert_eq!(rig.inbox.count(), total, "no duplicate delivery");
    assert!(
        orders_requests >= markets && history_requests >= markets,
        "each market collected"
    );

    for (label, sql) in [
        ("outbox_rows", "SELECT COUNT(*) FROM outbox"),
        (
            "outbox_envelope_bytes",
            "SELECT COALESCE(SUM(LENGTH(envelope)), 0) FROM outbox",
        ),
        ("job_execution_rows", "SELECT COUNT(*) FROM job_executions"),
        ("event_rows", "SELECT COUNT(*) FROM market_alerts_events"),
        (
            "notification_rows",
            "SELECT COUNT(*) FROM market_alerts_notifications",
        ),
        (
            "snapshot_rows",
            "SELECT COUNT(*) FROM market_data_snapshots",
        ),
    ] {
        println!("LOAD rows {label}={}", scalar(&rig.db, sql).await);
    }
    let db_path = rig._dir.path().join("ops.db");
    let size_mb = std::fs::metadata(&db_path).unwrap().len() as f64 / 1_048_576.0;
    let backup = rig._dir.path().join("backup.db");
    let t = std::time::Instant::now();
    platform_storage::backup::create(&db_path, &backup)
        .await
        .unwrap();
    let backup_time = t.elapsed();
    let restored = rig._dir.path().join("restored.db");
    let t = std::time::Instant::now();
    platform_storage::backup::restore(&backup, &restored)
        .await
        .unwrap();
    let restore_time = t.elapsed();

    let (rss, peak) = rss_kib();
    let (waits, wait_secs) = write_wait(&rig.db);
    sample_times.sort();
    let pick = |q: f64| {
        sample_times
            .get(
                ((sample_times.len() as f64 * q) as usize)
                    .min(sample_times.len().saturating_sub(1)),
            )
            .map_or(0.0, Duration::as_secs_f64)
            * 1000.0
    };
    println!(
        "LOAD sampling={} samples={} sample_ms_p50={:.1} sample_ms_p95={:.1} sample_ms_max={:.1}",
        u8::from(sampling),
        sample_times.len(),
        pick(0.5),
        pick(0.95),
        pick(1.0)
    );
    println!(
        "LOAD rss_kib={rss} peak_rss_kib={peak} peak_before_drive_kib={peak_before} \
         write_waits={waits} write_wait_secs={wait_secs:.3}"
    );
    println!("LOAD users={users} alerts_per_user={per_user} markets={markets} alerts={total}");
    println!("LOAD seed_secs={:.2}", seeded.as_secs_f64());
    println!(
        "LOAD deliver_secs={:.2} rounds={rounds} notifications_per_sec={:.1}",
        delivered.as_secs_f64(),
        total as f64 / delivered.as_secs_f64()
    );
    println!("LOAD esi_orders_requests={orders_requests} esi_history_requests={history_requests}");
    println!(
        "LOAD db_size_mb={size_mb:.1} backup_secs={:.2} restore_secs={:.2}",
        backup_time.as_secs_f64(),
        restore_time.as_secs_f64()
    );
    rig.stop().await;
}

/// Steady-state cost of the monitoring sampler alone: after a population has been collected,
/// take many samples (one per simulated minute, no other work) and report the resident memory
/// before and after, the time per sample and the storage the history takes. A leak would show as
/// growth between the two readings.
#[tokio::test]
#[ignore = "load measurement; run explicitly, see the module documentation"]
async fn sampler_alone_does_not_grow_memory_and_its_history_stays_small() {
    let users = env_usize("LOAD_USERS", 50);
    let per_user = env_usize("LOAD_ALERTS_PER_USER", 5);
    let markets = env_usize("LOAD_MARKETS", 20);
    let samples = env_usize("LOAD_SAMPLES", 20_000);
    let server = MockServer::start().await;
    mount_market(&server).await;
    let rig = Rig::start(server).await;
    for u in 0..users {
        for k in 0..per_user {
            rig.alerts
                .create(
                    DiscordUserId::new(u as u64 + 1),
                    price_alert((u * per_user + k) % markets),
                )
                .await
                .unwrap();
        }
    }
    rig.clock.advance(Duration::from_secs(331));
    MOCK_NOW_MS.store(rig.clock.now().0, std::sync::atomic::Ordering::Relaxed);
    wait_until("every market collected", || async {
        rig.tick().await;
        scalar(&rig.db, "SELECT COUNT(*) FROM market_data_snapshots").await >= markets as i64
    })
    .await;
    let sampler = rig.sampler();

    let take = |n: usize| {
        let rig = &rig;
        let sampler = &sampler;
        async move {
            let started = std::time::Instant::now();
            for _ in 0..n {
                rig.clock.advance(Duration::from_secs(60));
                sampler.sample(rig.clock.now()).await.unwrap();
            }
            started.elapsed()
        }
    };
    take(500).await;
    let (before, _) = rss_kib();
    let elapsed = take(samples).await;
    let (after, peak) = rss_kib();

    let bytes: Option<i64> =
        sqlx::query_scalar("SELECT SUM(pgsize) FROM dbstat WHERE name LIKE 'monitoring_%'")
            .fetch_one(rig.db.pool())
            .await
            .ok()
            .flatten();
    println!(
        "LOAD steady alerts={} markets={markets} samples={samples}",
        users * per_user
    );
    println!(
        "LOAD steady sample_ms_mean={:.2} rss_kib_before={before} rss_kib_after={after} \
         rss_delta_kib={} peak_rss_kib={peak}",
        elapsed.as_secs_f64() * 1000.0 / samples as f64,
        after as i64 - before as i64
    );
    println!(
        "LOAD steady monitoring_buckets={} series_rows={} incidents={} storage_bytes={bytes:?}",
        scalar(&rig.db, "SELECT COUNT(*) FROM monitoring_buckets").await,
        scalar(&rig.db, "SELECT COUNT(*) FROM monitoring_bucket_series").await,
        scalar(&rig.db, "SELECT COUNT(*) FROM monitoring_incidents").await
    );
    rig.stop().await;
}
