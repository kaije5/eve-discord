//! P03 acceptance: consent, a real asset sync through the grants runner into the stock console,
//! a sync fenced by a generation change, disconnect, character removal and account deletion, over
//! real PostgreSQL (`TEST_POSTGRES_URL`) and Redis (`REDIS_URL`). A scripted `TokenSource` stands in for EVE SSO and a fake
//! `AssetsApi` for ESI's asset pages; everything between them is the production code.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod redis_cleanup;

use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use grants::{
    GrantStats, GrantSyncJob, GrantsDeps, GrantsService, KeyRing, PgGrantStore, RunnerDeps,
    SyncRunner, TokenDeps, TokenService, TokenSource,
};
use kernel::StockConsole as _;
use kernel::{
    DeliveryFailure, DirectMessage, DiscordUserId, EveCharacterId, GrantCallback, GrantError,
    GrantId, ManualClock, NotificationSink, PortError, SyncError, UnixMillis, WorkspaceId,
};
use platform_eve::{GrantTokens, VerifiedIdentity};
use platform_jobs::{JobsConfig, Keys, RedisPool};
use platform_storage::testing::TestDb;
use platform_storage::Database;
use secrecy::{ExposeSecret, SecretString};
use url::Url;
use uuid::Uuid;

const NOW: i64 = 1_797_343_200_000;
const CHARACTER: u64 = 2_112_625_428;
const OWNER: &str = "owner-hash-1";
const SCOPE: &str = "esi-assets.read_assets.v1";

/// What EVE would say. Refresh tokens rotate to `next_refresh` when it is set.
struct ScriptedEve {
    clock: Arc<ManualClock>,
    next_refresh: Mutex<Option<String>>,
    refresh_seen: Mutex<Vec<String>>,
    revoked: Mutex<Vec<String>>,
    scopes_asked: Mutex<Vec<Vec<String>>>,
}

impl ScriptedEve {
    fn tokens(&self, refresh: String, access: &str) -> GrantTokens {
        use kernel::Clock;
        GrantTokens {
            identity: VerifiedIdentity {
                character_id: EveCharacterId::new(CHARACTER),
                character_name: "Test Pilot".into(),
                owner_hash: Some(OWNER.into()),
                scopes: vec![SCOPE.into()],
            },
            access_token: SecretString::from(access.to_owned()),
            expires_at: UnixMillis(self.clock.now().as_i64() + 1_200_000),
            refresh_token: SecretString::from(refresh),
        }
    }
}

impl TokenSource for ScriptedEve {
    fn authorize_url<'a>(
        &'a self,
        state: &'a str,
        challenge: &'a str,
        scopes: &'a [String],
    ) -> BoxFuture<'a, Result<Url, GrantError>> {
        Box::pin(async move {
            self.scopes_asked.lock().unwrap().push(scopes.to_vec());
            Ok(Url::parse_with_params(
                "https://login.test/v2/oauth/authorize",
                [
                    ("state", state),
                    ("scope", scopes.join(" ").as_str()),
                    ("code_challenge", challenge),
                ],
            )
            .unwrap())
        })
    }

    fn exchange<'a>(
        &'a self,
        _code: &'a str,
        _verifier: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>> {
        Box::pin(async move { Ok(self.tokens("refresh-token-1".into(), "access-token-1")) })
    }

    fn refresh<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>> {
        Box::pin(async move {
            let sent = refresh_token.expose_secret().to_owned();
            self.refresh_seen.lock().unwrap().push(sent.clone());
            let next = self.next_refresh.lock().unwrap().take().unwrap_or(sent);
            let n = self.refresh_seen.lock().unwrap().len();
            Ok(self.tokens(next, &format!("access-token-r{n}")))
        })
    }

    fn revoke<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<(), GrantError>> {
        Box::pin(async move {
            self.revoked
                .lock()
                .unwrap()
                .push(refresh_token.expose_secret().to_owned());
            Ok(())
        })
    }
}

/// ESI's asset pages: the rows it returns, and a hook that runs while a fetch is in flight.
struct FakeAssets {
    rows: Mutex<Vec<inventory::AssetRow>>,
    during_fetch: Mutex<Option<Box<dyn FnOnce() + Send>>>,
    fetches: AtomicU32,
}

impl inventory::AssetsApi for FakeAssets {
    fn character_assets<'a>(
        &'a self,
        _character: EveCharacterId,
        _token: &'a SecretString,
    ) -> BoxFuture<'a, Result<inventory::FetchedAssets, SyncError>> {
        Box::pin(async move {
            self.fetches.fetch_add(1, Ordering::SeqCst);
            if let Some(hook) = self.during_fetch.lock().unwrap().take() {
                hook();
            }
            Ok(inventory::FetchedAssets {
                rows: self.rows.lock().unwrap().clone(),
                observed_at: Some(UnixMillis(NOW)),
                expires: None,
                skipped_invalid: 0,
            })
        })
    }
}

struct NoCatalog;

impl kernel::CatalogLookup for NoCatalog {
    fn items(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<kernel::ItemHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn regions(
        &self,
        _p: &str,
        _l: u8,
    ) -> BoxFuture<'_, Result<Vec<kernel::RegionHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn stations(
        &self,
        _p: &str,
        _r: Option<kernel::RegionId>,
        _l: u8,
    ) -> BoxFuture<'_, Result<Vec<kernel::StationHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn item_name(&self, t: kernel::TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async move { Ok((t.get() == 35).then(|| "Pyerite".to_owned())) })
    }
    fn region_name(
        &self,
        _r: kernel::RegionId,
    ) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async { Ok(None) })
    }
    fn station(&self, id: u64) -> BoxFuture<'_, Result<Option<kernel::StationHit>, PortError>> {
        Box::pin(async move {
            Ok((id == JITA).then(|| kernel::StationHit {
                station_id: JITA,
                name: "Jita IV - Moon 4".to_owned(),
                region_id: kernel::RegionId::new(10_000_002),
            }))
        })
    }
}

impl kernel::TypeCategories for NoCatalog {
    fn categories<'a>(
        &'a self,
        _t: &'a [kernel::TypeId],
    ) -> BoxFuture<'a, Result<std::collections::HashMap<kernel::TypeId, u32>, PortError>> {
        Box::pin(async { Ok(std::collections::HashMap::new()) })
    }
}

impl kernel::TypeVolumes for NoCatalog {
    fn volume(
        &self,
        _t: kernel::TypeId,
    ) -> BoxFuture<'_, Result<Option<kernel::Volume>, PortError>> {
        Box::pin(async { Ok(None) })
    }
}

/// Logs the one test character in.
struct ScriptedIdentity;

impl accounts::IdentityProvider for ScriptedIdentity {
    fn authorize_url(
        &self,
        state: &str,
        _challenge: &str,
    ) -> BoxFuture<'_, Result<Url, accounts::AccountsError>> {
        let url = Url::parse_with_params("https://login.test/identity", [("state", state)]);
        Box::pin(async move { Ok(url.unwrap()) })
    }
    fn exchange(
        &self,
        _code: &str,
        _verifier: &SecretString,
    ) -> BoxFuture<'_, Result<accounts::IdentityClaim, accounts::AccountsError>> {
        Box::pin(async move {
            Ok(accounts::IdentityClaim {
                character_id: EveCharacterId::new(CHARACTER),
                name: "Test Pilot".into(),
                owner_hash: Some(OWNER.into()),
            })
        })
    }
}

struct Silent;

impl NotificationSink for Silent {
    fn send_direct(
        &self,
        _user: DiscordUserId,
        _message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        Box::pin(async { Ok(()) })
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

struct Rig {
    clock: Arc<ManualClock>,
    db: Database,
    redis: RedisPool,
    keys: Keys,
    assets: Arc<FakeAssets>,
    console: Arc<inventory::StockService>,
    inventory_store: inventory::InventoryStore,
    grants: Arc<GrantsService>,
    runner: Arc<SyncRunner>,
    accounts: accounts::AccountsService,
    store: Arc<accounts::PgAccountStore>,
    _test_db: TestDb,
}

impl Rig {
    async fn start() -> Self {
        Self::start_with(true).await
    }

    /// `inventory_on = false` is the production wiring with `INVENTORY__ENABLED=false`: no stock
    /// routes, but the deletion hooks stay.
    async fn start_with(inventory_on: bool) -> Self {
        let test_db = TestDb::migrated().await;
        let db = test_db.db.clone();
        let cfg = jobs_config(&format!("test-{}", Uuid::new_v4()));
        let redis = RedisPool::connect(&cfg).await.unwrap();
        let keys = Keys::new(&cfg.key_namespace).unwrap();
        let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
        let eve = Arc::new(ScriptedEve {
            clock: clock.clone(),
            next_refresh: Mutex::new(None),
            refresh_seen: Mutex::new(Vec::new()),
            revoked: Mutex::new(Vec::new()),
            scopes_asked: Mutex::new(Vec::new()),
        });
        let assets = Arc::new(FakeAssets {
            rows: Mutex::new(Vec::new()),
            during_fetch: Mutex::new(None),
            fetches: AtomicU32::new(0),
        });
        let inventory_store = inventory::InventoryStore::new(db.clone());
        let source = Arc::new(inventory::AssetsSource::new(
            assets.clone(),
            inventory_store.clone(),
            clock.clone(),
            Arc::new(NoCatalog),
        ));
        let console = Arc::new(inventory::StockService::new(
            inventory_store.clone(),
            Arc::new(NoCatalog),
            Arc::new(NoCatalog),
            clock.clone(),
            true,
        ));
        let grant_store = Arc::new(PgGrantStore::new(db.clone()));
        let ring = Arc::new(KeyRing::new([7; 32], None));
        let registry = Arc::new(grants::FeatureRegistry::new(if inventory_on {
            vec![source]
        } else {
            Vec::new()
        }));
        let account_store = Arc::new(accounts::PgAccountStore::new(db.clone()));
        let one_time = Arc::new(platform_jobs::RedisOneTimeStore::new(
            redis.clone(),
            keys.clone(),
        ));
        let stats = Arc::new(GrantStats::default());
        let tokens = Arc::new(
            TokenService::new(TokenDeps {
                store: grant_store.clone(),
                keys: ring.clone(),
                tokens: eve.clone(),
                leases: Arc::new(grants::RedisCharacterLeases::new(
                    redis.clone(),
                    keys.clone(),
                )),
                registry: registry.clone(),
                clock: clock.clone(),
            })
            .with_stats(stats.clone()),
        );
        let grants = Arc::new(
            GrantsService::new(GrantsDeps {
                store: grant_store.clone(),
                registry: registry.clone(),
                tokens: eve.clone(),
                characters: Arc::new(accounts::AccountCharacters::new(account_store.clone())),
                one_time: one_time.clone(),
                keys: ring,
                clock: clock.clone(),
                secrets: Arc::new(grants::OsConsentSecrets),
                state_ttl: Duration::from_secs(600),
            })
            .with_stats(stats.clone()),
        );
        let runner = Arc::new(
            SyncRunner::new(RunnerDeps {
                store: grant_store,
                registry,
                tokens: tokens.clone(),
                clock: clock.clone(),
            })
            .with_stats(stats),
        );
        let accounts = accounts::AccountsService::new(
            account_store.clone(),
            one_time,
            Arc::new(platform_jobs::RedisSessionStore::new(
                redis.clone(),
                keys.clone(),
            )),
            Arc::new(ScriptedIdentity),
            Arc::new(accounts::OsLoginSecrets),
            Arc::new(Silent),
            Arc::new(companion::wiring::WorkspaceAlertCount::new(
                account_store.clone(),
                market_alerts::AlertCounter(db.clone()),
            )),
            Vec::new(),
            clock.clone(),
            accounts::AccountsConfig {
                state_ttl: Duration::from_secs(600),
                rate_limit_per_minute: 30,
                scopes: Vec::new(),
                session_ttl: Duration::from_secs(3600),
            },
        )
        .with_grants(
            grants.clone(),
            grants.clone(),
            vec![grants.clone()],
            vec![grants.clone()],
        );
        let accounts = companion::wiring::attach_inventory(accounts, &db, None);
        let accounts = if inventory_on {
            accounts.with_stock(console.clone())
        } else {
            accounts
        };
        Self {
            clock,
            db,
            redis,
            keys,
            assets,
            console,
            inventory_store,
            grants,
            runner,
            accounts,
            store: account_store,
            _test_db: test_db,
        }
    }

    /// Links the test character to Discord user `user` and returns the workspace.
    async fn link(&self, user: u64) -> WorkspaceId {
        use accounts::AccountStore;
        let url = self
            .accounts
            .begin_login(DiscordUserId::new(user))
            .await
            .unwrap();
        self.accounts
            .complete_login(&state_of(&url), "code")
            .await
            .unwrap();
        self.store
            .discord_workspace(DiscordUserId::new(user))
            .await
            .unwrap()
            .expect("the user has a workspace")
    }

    /// Runs the whole consent for `ws`, as the browser would, and returns the grant.
    async fn consent(&self, ws: &WorkspaceId) -> GrantId {
        let url = self
            .grants
            .start_consent(ws, EveCharacterId::new(CHARACTER), vec!["assets".into()])
            .await
            .unwrap();
        let state = state_of(&url);
        assert!(self.grants.owns_state(&state));
        let id = self
            .grants
            .complete(&state, "code", Some(ws))
            .await
            .unwrap();
        // The state was single-use.
        assert!(self
            .grants
            .complete(&state, "code", Some(ws))
            .await
            .is_err());
        id
    }

    async fn count(&self, sql: &'static str) -> i64 {
        sqlx::query_scalar(sql)
            .fetch_one(self.db.pool())
            .await
            .unwrap()
    }

    async fn stop(self) {
        redis_cleanup::remove_namespace(&self.redis, &self.keys).await;
        self.db.close().await;
    }
}

fn state_of(url: &Url) -> String {
    url.query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned()
}

fn job(id: &GrantId, generation: u64) -> GrantSyncJob {
    GrantSyncJob {
        grant_id: id.to_string(),
        source: "assets".into(),
        expected_generation: generation,
    }
}

const JITA: u64 = 60_003_760;

fn hangar_row(item_id: u64, type_id: u32, quantity: u64) -> inventory::AssetRow {
    inventory::AssetRow {
        item_id,
        type_id: kernel::TypeId::new(type_id),
        quantity,
        location_id: JITA,
        location_kind: inventory::LocationKind::Station,
        flag: "Hangar".into(),
        singleton: false,
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn consent_sync_stock_stale_job_disconnect_and_account_deletion() {
    let rig = Rig::start().await;
    let ws = rig.link(1).await;
    *rig.assets.rows.lock().unwrap() = vec![hangar_row(1, 34, 1_000), hangar_row(2, 34, 500)];

    // Before consent there is no stock.
    assert!(rig.console.overview(&ws).await.unwrap().lines.is_empty());

    // A job for a generation the grant is not at never reaches ESI.
    let id = rig.consent(&ws).await;
    rig.runner.run_job(job(&id, 99)).await.unwrap();
    assert_eq!(rig.assets.fetches.load(Ordering::SeqCst), 0);
    assert!(rig.console.overview(&ws).await.unwrap().lines.is_empty());

    // The real sync stores the group, and the console reads it.
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    assert_eq!(rig.assets.fetches.load(Ordering::SeqCst), 1);
    let overview = rig.console.overview(&ws).await.unwrap();
    assert_eq!(overview.lines.len(), 1);
    assert_eq!(overview.lines[0].eligible, 1_500);
    assert_eq!(overview.lines[0].available, 1_500);
    assert_eq!(overview.lines[0].location_id, JITA);
    assert_eq!(overview.snapshots.len(), 1);

    // A second sync replaces the snapshot and reports the change.
    *rig.assets.rows.lock().unwrap() = vec![hangar_row(1, 34, 1_200)];
    rig.clock.advance(Duration::from_secs(3_700));
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    let overview = rig.console.overview(&ws).await.unwrap();
    assert_eq!(overview.lines[0].eligible, 1_200);
    assert_eq!(overview.lines[0].eligible_change, Some(-300));

    // Disconnect purges the snapshots.
    rig.grants.disconnect(&ws, &id).await.unwrap();
    assert_eq!(
        rig.count("SELECT COUNT(*) FROM inventory_snapshots").await,
        0
    );
    assert!(rig.console.overview(&ws).await.unwrap().lines.is_empty());

    // Account deletion erases stock and manual entries made afterwards.
    let again = rig.consent(&ws).await;
    rig.runner.run_job(job(&again, 1)).await.unwrap();
    assert_eq!(rig.console.overview(&ws).await.unwrap().lines.len(), 1);
    rig.console
        .add_manual(&ws, JITA, kernel::TypeId::new(35), 7)
        .await
        .unwrap();
    assert_eq!(
        rig.count("SELECT COUNT(*) FROM inventory_manual_stock")
            .await,
        1
    );
    rig.accounts
        .delete_account(DiscordUserId::new(1))
        .await
        .unwrap();
    for table in [
        "inventory_snapshots",
        "inventory_groups",
        "inventory_manual_stock",
    ] {
        let sql: &'static str = match table {
            "inventory_snapshots" => "SELECT COUNT(*) FROM inventory_snapshots",
            "inventory_groups" => "SELECT COUNT(*) FROM inventory_groups",
            _ => "SELECT COUNT(*) FROM inventory_manual_stock",
        };
        assert_eq!(rig.count(sql).await, 0, "{table} was not erased");
    }
    let _ = &rig.inventory_store;
    rig.stop().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn account_deletion_erases_stock_even_when_inventory_is_switched_off() {
    // Stock saved while inventory was on stays in the database after the feature is switched off.
    let rig = Rig::start_with(false).await;
    let ws = rig.link(1).await;
    rig.console
        .add_manual(&ws, JITA, kernel::TypeId::new(35), 7)
        .await
        .unwrap();
    rig.inventory_store
        .set_alias(&ws, JITA, "Home", UnixMillis(NOW))
        .await
        .unwrap();
    assert_eq!(
        rig.count("SELECT COUNT(*) FROM inventory_manual_stock")
            .await,
        1
    );
    rig.accounts
        .delete_account(DiscordUserId::new(1))
        .await
        .unwrap();
    for sql in [
        "SELECT COUNT(*) FROM inventory_manual_stock",
        "SELECT COUNT(*) FROM inventory_aliases",
    ] {
        assert_eq!(rig.count(sql).await, 0, "{sql}");
    }
    rig.stop().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn character_removal_drops_its_stock_even_when_inventory_is_switched_off() {
    let rig = Rig::start_with(false).await;
    let ws = rig.link(1).await;
    rig.inventory_store
        .commit_snapshot(&inventory::SnapshotCommit {
            workspace: ws.clone(),
            character: EveCharacterId::new(CHARACTER),
            observed_at: None,
            now: UnixMillis(NOW),
            skipped_invalid: 0,
            groups: Vec::new(),
        })
        .await
        .unwrap();
    assert_eq!(
        rig.count("SELECT COUNT(*) FROM inventory_snapshots").await,
        1
    );
    rig.accounts.logout(DiscordUserId::new(1)).await.unwrap();
    assert_eq!(
        rig.count("SELECT COUNT(*) FROM inventory_snapshots").await,
        0
    );
    rig.stop().await;
}
