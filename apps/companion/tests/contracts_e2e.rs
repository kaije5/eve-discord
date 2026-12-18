//! P04 acceptance: consent, a real contracts sync through the grants runner into the obligations
//! console, an idempotent second sync, a sync fenced by a generation change, disconnect, character
//! removal and account deletion (also with the module off), over real SQLite and Redis
//! (`REDIS_URL`). A scripted `TokenSource` stands in for EVE SSO and a fake `ContractsApi` for ESI;
//! everything between them is the production code.
#![allow(clippy::unwrap_used, clippy::expect_used)]

mod redis_cleanup;

use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use grants::{
    GrantStats, GrantSyncJob, GrantsDeps, GrantsService, KeyRing, RunnerDeps, SqliteGrantStore,
    SyncRunner, TokenDeps, TokenService, TokenSource,
};
use kernel::ObligationsConsole as _;
use kernel::{
    DeliveryFailure, DirectMessage, DiscordUserId, EveCharacterId, GrantCallback, GrantError,
    GrantId, ManualClock, NotificationSink, PortError, SyncError, UnixMillis, WorkspaceId,
};
use platform_eve::{EsiContract, EsiContractItem, GrantTokens, VerifiedIdentity};
use platform_jobs::{JobsConfig, Keys, RedisPool};
use platform_storage::{Database, StorageConfig};
use secrecy::{ExposeSecret, SecretString};
use tempfile::TempDir;
use url::Url;
use uuid::Uuid;

const NOW: i64 = 1_797_343_200_000;
const DAY: i64 = 86_400_000;
const CHARACTER: u64 = 2_112_625_428;
const OWNER: &str = "owner-hash-1";
const SCOPE: &str = "esi-contracts.read_character_contracts.v1";
const JITA: u64 = 60_003_760;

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
        Box::pin(async move { Ok((t.get() == 34).then(|| "Tritanium".to_owned())) })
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

fn state_of(url: &Url) -> String {
    url.query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned()
}

/// ESI's contract list and items.
struct FakeContracts {
    list: Mutex<Vec<EsiContract>>,
    items: Mutex<Vec<EsiContractItem>>,
    during_fetch: Mutex<Option<Box<dyn FnOnce() + Send>>>,
    fetches: AtomicU32,
}

impl contracts::ContractsApi for FakeContracts {
    fn contracts<'a>(
        &'a self,
        _c: EveCharacterId,
        _t: &'a SecretString,
    ) -> BoxFuture<'a, Result<platform_eve::ContractsFetch, SyncError>> {
        Box::pin(async move {
            self.fetches.fetch_add(1, Ordering::SeqCst);
            if let Some(hook) = self.during_fetch.lock().unwrap().take() {
                hook();
            }
            Ok(platform_eve::ContractsFetch {
                contracts: self.list.lock().unwrap().clone(),
                observed_at: Some(UnixMillis(NOW)),
                expires: None,
                skipped_invalid: 0,
            })
        })
    }
    fn items<'a>(
        &'a self,
        _c: EveCharacterId,
        _id: u64,
        _t: &'a SecretString,
    ) -> BoxFuture<'a, Result<Option<Vec<EsiContractItem>>, SyncError>> {
        Box::pin(async move { Ok(Some(self.items.lock().unwrap().clone())) })
    }
}

/// No market has been collected yet.
struct NoDepth;

impl kernel::MarketDepth for NoDepth {
    fn depth(
        &self,
        _l: u64,
        _t: kernel::TypeId,
    ) -> BoxFuture<'_, Result<kernel::DepthQuote, PortError>> {
        Box::pin(async {
            Ok(kernel::DepthQuote::without_prices(
                kernel::DepthState::NotCollected,
            ))
        })
    }
}

struct NoDemand;

impl kernel::MarketDemand for NoDemand {
    fn hold(&self, _h: String, _m: kernel::MarketId) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async { Ok(()) })
    }
    fn release(&self, _h: String) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async { Ok(()) })
    }
    fn replace_holds(
        &self,
        _p: String,
        _h: Vec<(String, kernel::MarketId)>,
    ) -> BoxFuture<'_, Result<Vec<String>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
}

struct Rig {
    clock: Arc<ManualClock>,
    db: Database,
    redis: RedisPool,
    keys: Keys,
    api: Arc<FakeContracts>,
    console: Arc<contracts::ObligationsService>,
    store: contracts::SqliteContractsStore,
    grants: Arc<GrantsService>,
    consent_while_enabled: Arc<GrantsService>,
    runner: Arc<SyncRunner>,
    accounts: accounts::AccountsService,
    account_store: Arc<accounts::SqliteAccountStore>,
    _dir: TempDir,
}

impl Rig {
    async fn start() -> Self {
        Self::start_with(true).await
    }

    /// `imports_on = false` is the production wiring with `CONTRACTS__IMPORTS_ENABLED=false`: no
    /// contracts source runs, but obligations stay readable and the cleanup hooks stay.
    async fn start_with(imports_on: bool) -> Self {
        let dir = TempDir::new().unwrap();
        let db = Database::connect(&StorageConfig {
            path: dir.path().join("c.db"),
            max_connections: 4,
            busy_timeout: Duration::from_secs(5),
        })
        .await
        .unwrap();
        db.migrate().await.unwrap();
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
        let api = Arc::new(FakeContracts {
            list: Mutex::new(Vec::new()),
            items: Mutex::new(Vec::new()),
            during_fetch: Mutex::new(None),
            fetches: AtomicU32::new(0),
        });
        let store = contracts::SqliteContractsStore::new(db.clone());
        let source = Arc::new(contracts::ContractsSource::new(
            api.clone(),
            store.clone(),
            clock.clone(),
        ));
        let demand: Arc<dyn kernel::MarketDemand> = Arc::new(NoDemand);
        let console = Arc::new(contracts::ObligationsService::new(
            contracts::ObligationsDeps {
                store: store.clone(),
                clock: clock.clone(),
                depth: Arc::new(NoDepth),
                assets: None,
                demand: demand.clone(),
                catalog: Arc::new(NoCatalog),
                stock: None,
                imports_enabled: imports_on,
                reminders_enabled: true,
            },
        ));
        let grant_store = Arc::new(SqliteGrantStore::new(db.clone()));
        let ring = Arc::new(KeyRing::new([7; 32], None));
        let registry = Arc::new(if imports_on {
            grants::FeatureRegistry::new(vec![source.clone()])
        } else {
            grants::FeatureRegistry::new(vec![]).with_cleanup_only(source.clone())
        });
        let account_store = Arc::new(accounts::SqliteAccountStore::new(db.clone()));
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
        let grants_service = |registry| {
            Arc::new(
                GrantsService::new(GrantsDeps {
                    store: grant_store.clone(),
                    registry,
                    tokens: eve.clone(),
                    characters: Arc::new(accounts::AccountCharacters::new(account_store.clone())),
                    one_time: one_time.clone(),
                    keys: ring.clone(),
                    clock: clock.clone(),
                    secrets: Arc::new(grants::OsConsentSecrets),
                    state_ttl: Duration::from_secs(600),
                })
                .with_stats(stats.clone()),
            )
        };
        let grants = grants_service(registry.clone());
        let consent_while_enabled =
            grants_service(Arc::new(grants::FeatureRegistry::new(vec![source])));
        let runner = Arc::new(
            SyncRunner::new(RunnerDeps {
                store: grant_store,
                registry,
                tokens,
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
        let eraser = Arc::new(contracts::ContractsEraser::new(
            store.clone(),
            demand,
            Arc::new(NoCatalog),
            clock.clone(),
        ));
        let accounts = accounts
            .also_workspace_modules(vec![eraser.clone()], vec![eraser])
            .with_obligations(console.clone());
        Self {
            clock,
            db,
            redis,
            keys,
            api,
            console,
            store,
            grants,
            consent_while_enabled,
            runner,
            accounts,
            account_store,
            _dir: dir,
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
        self.account_store
            .discord_workspace(DiscordUserId::new(user))
            .await
            .unwrap()
            .expect("the user has a workspace")
    }

    /// Runs the whole consent for `ws`, as the browser would, and returns the grant.
    async fn consent(&self, ws: &WorkspaceId) -> GrantId {
        let url = self
            .consent_while_enabled
            .start_consent(ws, EveCharacterId::new(CHARACTER), vec!["contracts".into()])
            .await
            .unwrap();
        let state = state_of(&url);
        self.consent_while_enabled
            .complete(&state, "code", Some(ws))
            .await
            .unwrap()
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

fn job(id: &GrantId, generation: u64) -> GrantSyncJob {
    GrantSyncJob {
        grant_id: id.to_string(),
        source: "contracts".into(),
        expected_generation: generation,
    }
}

/// An open item exchange the character issued: 100 Tritanium for 5 000 ISK.
fn exchange(id: u64) -> EsiContract {
    EsiContract {
        contract_id: id,
        kind: "item_exchange".into(),
        status: "outstanding".into(),
        issuer_id: CHARACTER,
        assignee_id: 0,
        acceptor_id: 0,
        for_corporation: false,
        start_location_id: Some(JITA),
        end_location_id: Some(JITA),
        price: kernel::Isk::from_hundredths(500_000),
        reward: kernel::Isk::from_hundredths(0),
        collateral: kernel::Isk::from_hundredths(0),
        volume_micro_m3: None,
        days_to_complete: None,
        title: "tritanium".into(),
        date_issued: UnixMillis(NOW - DAY),
        date_expired: UnixMillis(NOW + 7 * DAY),
        date_accepted: None,
        date_completed: None,
    }
}

fn tritanium() -> EsiContractItem {
    EsiContractItem {
        record_id: 1,
        type_id: kernel::TypeId::new(34),
        quantity: 100,
        is_included: true,
        is_singleton: false,
        raw_quantity: None,
    }
}

#[tokio::test]
async fn consent_sync_overview_stale_job_disconnect_and_account_deletion() {
    let rig = Rig::start().await;
    let ws = rig.link(1).await;
    *rig.api.list.lock().unwrap() = vec![exchange(42)];
    *rig.api.items.lock().unwrap() = vec![tritanium()];

    assert!(rig
        .console
        .overview(&ws)
        .await
        .unwrap()
        .obligations
        .is_empty());

    // A job for a generation the grant is not at never reaches ESI.
    let id = rig.consent(&ws).await;
    rig.runner.run_job(job(&id, 99)).await.unwrap();
    assert_eq!(rig.api.fetches.load(Ordering::SeqCst), 0);
    assert!(rig
        .console
        .overview(&ws)
        .await
        .unwrap()
        .obligations
        .is_empty());

    // The real sync stores the obligation; the issuer receives the price.
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    let overview = rig.console.overview(&ws).await.unwrap();
    assert_eq!(overview.obligations.len(), 1);
    let o = &overview.obligations[0];
    assert_eq!((o.origin, o.role, o.phase), ("esi", Some("issuer"), "open"));
    assert_eq!((o.isk_in, o.isk_out), (500_000, 0));
    assert_eq!(o.items.len(), 1);
    assert_eq!(
        o.appraisal.as_ref().unwrap().lines[0].status,
        "not_collected"
    );
    assert_eq!(o.appraisal.as_ref().unwrap().net_estimate, None);
    assert_eq!(overview.sources.len(), 1);

    // Syncing again changes nothing the player can see.
    let version = o.version;
    rig.clock.advance(Duration::from_secs(3_700));
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    let again = rig.console.overview(&ws).await.unwrap();
    assert_eq!(again.obligations.len(), 1);
    assert_eq!(again.obligations[0].version, version);

    // A manual entry survives disconnect; imported rows do not.
    rig.console
        .add_manual(
            &ws,
            kernel::ManualRequest {
                kind: "courier".into(),
                title: "hand-off".into(),
                start_location_id: Some(JITA),
                end_location_id: None,
                isk_in: "0".into(),
                isk_out: "0".into(),
                collateral: "0".into(),
                volume_m3: Some("100".into()),
                expires_at: None,
                items: Vec::new(),
            },
        )
        .await
        .unwrap();
    rig.grants.disconnect(&ws, &id).await.unwrap();
    let after = rig.console.overview(&ws).await.unwrap();
    assert_eq!(after.obligations.len(), 1);
    assert_eq!(after.obligations[0].origin, "manual");
    assert!(after.sources.is_empty());

    // Account deletion erases everything.
    let again = rig.consent(&ws).await;
    rig.runner.run_job(job(&again, 1)).await.unwrap();
    assert_eq!(
        rig.console.overview(&ws).await.unwrap().obligations.len(),
        2
    );
    rig.accounts
        .delete_account(DiscordUserId::new(1))
        .await
        .unwrap();
    for sql in [
        "SELECT COUNT(*) FROM contracts_obligations",
        "SELECT COUNT(*) FROM contracts_items",
        "SELECT COUNT(*) FROM contracts_evidence",
        "SELECT COUNT(*) FROM contracts_sources",
    ] {
        assert_eq!(rig.count(sql).await, 0, "{sql} was not erased");
    }
    let _ = &rig.store;
    rig.stop().await;
}

#[tokio::test]
async fn with_imports_switched_off_disconnect_still_purges_imports() {
    let rig = Rig::start_with(false).await;
    let ws = rig.link(1).await;
    // The permission cannot be requested: no source offers the feature.
    assert!(rig
        .grants
        .start_consent(
            &ws,
            EveCharacterId::new(CHARACTER),
            vec!["contracts".into()]
        )
        .await
        .is_err());
    // Obligations saved while imports were on are still there.
    rig.store
        .commit_sync(&contracts::SyncCommit {
            workspace: ws.clone(),
            character: EveCharacterId::new(CHARACTER),
            now: UnixMillis(NOW),
            observed_at: None,
            skipped_invalid: 0,
            skipped_other: 0,
            contracts: vec![contracts::Imported {
                contract_id: 42,
                kind: contracts::ContractKind::Courier,
                role: contracts::Role::Issuer,
                status: contracts::Status::Outstanding,
                title: "Existing courier".into(),
                start_location_id: None,
                end_location_id: None,
                isk_in: 0,
                isk_out: 0,
                collateral: 0,
                volume_micro_m3: Some(1_000_000),
                issued_at: UnixMillis(NOW),
                expires_at: UnixMillis(NOW + DAY),
                accepted_at: None,
                completed_at: None,
                days_to_complete: None,
                acceptor_id: 0,
                items_state: contracts::ItemsState::Sealed,
                items: vec![],
            }],
        })
        .await
        .unwrap();
    let overview = rig.console.overview(&ws).await.unwrap();
    assert!(!overview.imports_enabled);
    assert_eq!(overview.sources.len(), 1);
    assert_eq!(overview.obligations.len(), 1);
    assert_eq!(rig.api.fetches.load(Ordering::SeqCst), 0);
    // Seed a grant saved by a previous run with imports enabled.
    let grant_id = rig.consent(&ws).await;
    rig.runner.run_job(job(&grant_id, 1)).await.unwrap();
    assert_eq!(rig.api.fetches.load(Ordering::SeqCst), 0);
    rig.grants.disconnect(&ws, &grant_id).await.unwrap();
    assert!(rig
        .console
        .overview(&ws)
        .await
        .unwrap()
        .obligations
        .is_empty());
    assert_eq!(rig.count("SELECT COUNT(*) FROM contracts_sources").await, 0);
    rig.stop().await;
}
