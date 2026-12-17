//! Operational end-to-end scenarios (Phase 7): shared collection for several owners, a partial
//! collection, Redis loss after a commit and an application restart. Real SQLite and Redis, the
//! real scheduler, dispatcher and supervisor, mocked ESI, a recording Discord sink. Needs
//! `REDIS_URL`. The delivery fault matrix (429, transient, exhausted, 50278, 50007, unknown
//! outcomes) is covered at module level in `market-alerts` (`notification_*` tests).
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod redis_cleanup;

use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    CommandAdmission, DeliveryBlock, DeliveryFailure, DirectMessage, DiscordUserId, Isk,
    ManualClock, MarketId, Module, NotificationPermission, NotificationPolicy, NotificationSink,
    PortError, PriceSide, RegionId, Scope, TypeId, UnixMillis,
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
use wiremock::matchers::{method, path, query_param};
use wiremock::{Mock, MockServer, ResponseTemplate};

/// Tue 2026-12-15 14:00:00 UTC.
const NOW: i64 = 1_797_343_200_000;
const FORGE: u32 = 10_000_002;
const TRITANIUM: u32 = 34;
const JITA: u64 = 60_003_760;

const ORDERS: &str = r#"[
 {"duration":90,"is_buy_order":false,"issued":"2026-12-14T17:56:02Z","location_id":60003760,
  "min_volume":1,"order_id":1,"price":3.88,"range":"region","system_id":30000142,
  "type_id":34,"volume_remain":1000,"volume_total":2000},
 {"duration":90,"is_buy_order":true,"issued":"2026-12-14T17:56:02Z","location_id":60003760,
  "min_volume":1,"order_id":2,"price":3.50,"range":"station","system_id":30000142,
  "type_id":34,"volume_remain":500,"volume_total":500}
]"#;

const HISTORY: &str = r#"[
 {"average":4.00,"date":"2026-12-13","highest":4.1,"lowest":3.9,"order_count":10,"volume":100}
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
                }],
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
    fn to(&self, user: u64) -> usize {
        self.0
            .lock()
            .unwrap()
            .iter()
            .filter(|(u, _)| *u == DiscordUserId::new(user))
            .count()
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

fn market() -> MarketId {
    MarketId {
        region: RegionId::new(FORGE),
        type_id: TypeId::new(TRITANIUM),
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
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("x-pages", "1")
                .insert_header("last-modified", "Tue, 15 Dec 2026 13:59:00 GMT")
                .insert_header("etag", "\"o1\"")
                .insert_header("expires", "Tue, 15 Dec 2026 14:04:00 GMT")
                .set_body_string(ORDERS),
        )
        .mount(server)
        .await;
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/history")))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("etag", "\"h1\"")
                .insert_header("expires", "Wed, 16 Dec 2026 11:05:00 GMT")
                .set_body_string(HISTORY),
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
            max_connections: 2,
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
                max_alerts_per_user: 25,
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

    /// Stops the workers and starts new ones on a brand-new Redis namespace: the application
    /// restarting after Redis lost everything.
    async fn restart_with_empty_redis(&mut self) {
        self.stop_workers().await;
        self.workers = Some(self.build_workers().await);
        // What `runtime::start` does before serving: republish unfinished work.
        self.workers()
            .dispatcher
            .reconcile_after_redis_loss()
            .await
            .unwrap();
    }

    async fn stop(mut self) {
        self.stop_workers().await;
    }
}

fn price_alert(threshold_hundredths: i64) -> AlertSpec {
    AlertSpec {
        market: market(),
        scope: Scope::Location(JITA),
        side: PriceSide::Sell,
        threshold: Threshold::absolute(
            Isk::from_hundredths(threshold_hundredths),
            Direction::Above,
        )
        .unwrap(),
        repeat: true,
    }
}

#[tokio::test]
async fn two_owners_share_one_market_one_collection_and_each_gets_their_own_message() {
    let server = MockServer::start().await;
    mount_market(&server).await;
    let rig = Rig::start(server).await;
    let (a, b) = (DiscordUserId::new(1), DiscordUserId::new(2));
    rig.alerts.create(a, price_alert(350)).await.unwrap();
    rig.alerts.create(b, price_alert(300)).await.unwrap();

    // One market, two holders, one pair of schedules: not one per owner or per alert.
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM market_data_subscriptions").await,
        1
    );
    assert_eq!(
        scalar(&rig.db, "SELECT demand FROM market_data_subscriptions").await,
        2
    );
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM scheduled_jobs").await,
        2
    );

    wait_until("both crossings delivered", || async {
        rig.tick().await;
        rig.inbox.count() == 2
    })
    .await;
    assert_eq!((rig.inbox.to(1), rig.inbox.to(2)), (1, 1));
    assert_eq!(
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM market_alerts_events WHERE outcome = 'triggered'"
        )
        .await,
        2
    );
    // The message reaches the inbox just before the notification row is marked sent.
    wait_until("both notifications recorded as sent", || async {
        rig.tick().await;
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'",
        )
        .await
            == 2
    })
    .await;
    // Shared polling: one orders request and one history request served both owners.
    assert_eq!(requests_to(&rig.server, "/orders").await, 1);
    assert_eq!(requests_to(&rig.server, "/history").await, 1);
    rig.stop().await;
}

#[tokio::test]
async fn a_partial_collection_leaves_no_snapshot_and_a_later_complete_one_is_used() {
    let server = MockServer::start().await;
    // Page 1 of 2 is fine, page 2 fails: the collection must not publish half a market.
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/orders")))
        .and(query_param("page", "1"))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("x-pages", "2")
                .insert_header("last-modified", "Tue, 15 Dec 2026 13:59:00 GMT")
                .insert_header("expires", "Tue, 15 Dec 2026 14:04:00 GMT")
                .set_body_string(ORDERS),
        )
        .mount(&server)
        .await;
    Mock::given(method("GET"))
        .and(path(format!("/markets/{FORGE}/orders")))
        .and(query_param("page", "2"))
        .respond_with(ResponseTemplate::new(503))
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
    let rig = Rig::start(server).await;
    rig.alerts
        .create(DiscordUserId::new(1), price_alert(350))
        .await
        .unwrap();

    wait_until("the failed attempt is recorded for retry", || async {
        rig.tick().await;
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM job_executions WHERE status = 'retry'",
        )
        .await
            >= 1
    })
    .await;
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM market_data_snapshots").await,
        0
    );
    assert_eq!(rig.inbox.count(), 0, "no evaluation on partial data");

    // ESI recovers: the retry (after its backoff) collects a complete snapshot.
    rig.server.reset().await;
    mount_market(&rig.server).await;
    wait_until("complete snapshot and notification", || async {
        rig.clock.advance(Duration::from_secs(30));
        rig.tick().await;
        rig.inbox.count() == 1
    })
    .await;
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM market_data_snapshots").await,
        1
    );
    rig.stop().await;
}

#[tokio::test]
async fn losing_redis_after_the_commit_neither_loses_nor_repeats_work() {
    let server = MockServer::start().await;
    mount_market(&server).await;
    let mut rig = Rig::start(server).await;
    rig.alerts
        .create(DiscordUserId::new(1), price_alert(350))
        .await
        .unwrap();

    // The schedule fires and its job is committed to the outbox, then Redis is lost before
    // anything ran: the restart must republish it.
    rig.workers().scheduler.tick().await.unwrap();
    assert!(scalar(&rig.db, "SELECT COUNT(*) FROM outbox").await >= 1);
    rig.restart_with_empty_redis().await;
    wait_until("delivered after the loss", || async {
        rig.tick().await;
        rig.inbox.count() == 1
    })
    .await;

    // Redis is lost again after the message was sent and recorded: nothing runs a second time.
    rig.restart_with_empty_redis().await;
    for _ in 0..40 {
        rig.tick().await;
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    assert_eq!(rig.inbox.count(), 1, "a recorded send must not repeat");
    assert_eq!(
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM market_alerts_events WHERE outcome = 'triggered'"
        )
        .await,
        1
    );
    assert_eq!(
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'"
        )
        .await,
        1
    );
    rig.stop().await;
}

#[tokio::test]
async fn a_restart_resumes_the_schedules_it_finds_in_sqlite() {
    let server = MockServer::start().await;
    mount_market(&server).await;
    let mut rig = Rig::start(server).await;
    rig.alerts
        .create(DiscordUserId::new(1), price_alert(350))
        .await
        .unwrap();
    // Restart before the first collection ran: nothing but the persisted schedule remains.
    rig.restart_with_empty_redis().await;
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM scheduled_jobs").await,
        2
    );
    wait_until("the schedule resumed and delivered", || async {
        rig.tick().await;
        rig.inbox.count() == 1
    })
    .await;
    // Another cycle five and a half minutes later collects again: one more orders request, no more.
    let before = requests_to(&rig.server, "/orders").await;
    // The interval is 300 s plus up to 10 % jitter.
    rig.clock.advance(Duration::from_secs(331));
    wait_until("next collection", || async {
        rig.tick().await;
        requests_to(&rig.server, "/orders").await > before
    })
    .await;
    assert_eq!(requests_to(&rig.server, "/orders").await, before + 1);
    assert_eq!(
        rig.inbox.count(),
        1,
        "the unchanged price does not notify again"
    );
    rig.stop().await;
}

/// Identity is not exercised by account deletion.
struct NoIdentity;

impl accounts::IdentityProvider for NoIdentity {
    fn authorize_url(
        &self,
        _: &str,
        _: &str,
    ) -> BoxFuture<'_, Result<Url, accounts::AccountsError>> {
        unreachable!("deletion does not log in")
    }
    fn exchange(
        &self,
        _: &str,
        _: &SecretString,
    ) -> BoxFuture<'_, Result<accounts::IdentityClaim, accounts::AccountsError>> {
        unreachable!("deletion does not log in")
    }
}

/// The accounts service wired as in `wiring::accounts_service`, with the alert eraser.
fn accounts_over(rig: &Rig) -> (accounts::AccountsService, Arc<accounts::SqliteAccountStore>) {
    let store = Arc::new(accounts::SqliteAccountStore::new(rig.db.clone()));
    let demand = Arc::new(DemandPort(Arc::new(SubscriptionService::new(
        rig.db.clone(),
        rig.clock.clone(),
        MarketSettings {
            orders_interval: Duration::from_secs(300),
            history_interval: Duration::from_secs(86_400),
        },
    ))));
    let eraser = Arc::new(market_alerts::AlertEraser::new(
        rig.db.clone(),
        demand,
        rig.clock.clone(),
    ));
    let service = accounts::AccountsService::new(
        store.clone(),
        Arc::new(platform_jobs::RedisOneTimeStore::new(
            rig.workers().redis.clone(),
            rig.workers().keys.clone(),
        )),
        Arc::new(platform_jobs::RedisSessionStore::new(
            rig.workers().redis.clone(),
            rig.workers().keys.clone(),
        )),
        Arc::new(NoIdentity),
        Arc::new(accounts::OsLoginSecrets),
        rig.inbox.clone(),
        Arc::new(market_alerts::AlertCounter(rig.db.clone())),
        vec![eraser],
        rig.clock.clone(),
        accounts::AccountsConfig {
            state_ttl: Duration::from_secs(600),
            rate_limit_per_minute: 30,
            scopes: Vec::new(),
            session_ttl: Duration::from_secs(12 * 3600),
        },
    );
    (service, store)
}

async fn owned(db: &Database, sql: &'static str, owner: i64) -> i64 {
    sqlx::query_scalar(sql)
        .bind(owner)
        .fetch_one(db.pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn account_deletion_removes_user_data_and_stops_collection() {
    use accounts::AccountStore;
    let server = MockServer::start().await;
    mount_market(&server).await;
    let rig = Rig::start(server).await;
    let (a, b) = (DiscordUserId::new(1), DiscordUserId::new(2));
    let (accounts, store) = accounts_over(&rig);
    for user in [a, b] {
        store
            .link_character(
                user,
                &accounts::IdentityClaim {
                    character_id: kernel::EveCharacterId::new(user.get() + 90_000_000),
                    name: "Pilot".into(),
                    owner_hash: None,
                },
                UnixMillis(NOW),
            )
            .await
            .unwrap();
        store.record_consent(user, UnixMillis(NOW)).await.unwrap();
    }
    rig.alerts.create(a, price_alert(350)).await.unwrap();
    rig.alerts.create(a, price_alert(300)).await.unwrap();
    rig.alerts.create(b, price_alert(300)).await.unwrap();
    wait_until("all three crossings delivered and recorded", || async {
        rig.tick().await;
        scalar(
            &rig.db,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'",
        )
        .await
            == 3
    })
    .await;

    let removed = accounts.delete_account(a).await.unwrap();
    // 1 character + 1 user, and 2 alerts, 2 crossings and 2 notification records.
    assert_eq!(removed, 8);
    for sql in [
        "SELECT COUNT(*) FROM accounts_users WHERE discord_user_id = ?",
        "SELECT COUNT(*) FROM accounts_characters c JOIN accounts_users u USING (workspace_id) \
         WHERE u.discord_user_id = ?",
        "SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = ?",
        "SELECT COUNT(*) FROM market_alerts_events WHERE owner_id = ?",
    ] {
        assert_eq!(owned(&rig.db, sql, 1).await, 0, "{sql}");
        assert_eq!(owned(&rig.db, sql, 2).await, 1, "{sql}");
    }
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM market_alerts_notifications").await,
        1
    );
    // The shared market is still held by user 2's alert and still collected.
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM market_data_demand_holders").await,
        1
    );
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM scheduled_jobs").await,
        2
    );
    assert_eq!(accounts.delete_account(a).await.unwrap(), 0, "idempotent");

    // The last holder leaves: the market is no longer collected.
    accounts.delete_account(b).await.unwrap();
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM market_data_demand_holders").await,
        0
    );
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM scheduled_jobs").await,
        0
    );
    assert_eq!(
        scalar(&rig.db, "SELECT COUNT(*) FROM accounts_users").await,
        0
    );
    rig.stop().await;
}
