//! P09 acceptance: consent for the wallet scope, a real wallet sync through the grants runner into
//! the finance console, one actual sale reconciled with its fees before a realized result shows,
//! duplicate-free repeat syncs, a sync fenced by a generation change, revoked consent (manual
//! records stay), account deletion, and imports switched off, over real PostgreSQL
//! (`TEST_POSTGRES_URL`) and Redis (`REDIS_URL`). A scripted `TokenSource` stands in for EVE SSO
//! and a fake `WalletApi` for ESI; everything between them is the production code.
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
use kernel::FinanceConsole as _;
use kernel::{
    DeliveryFailure, DirectMessage, DiscordUserId, EveCharacterId, GrantCallback, GrantError,
    GrantId, ManualClock, NotificationSink, SyncError, UnixMillis, WorkspaceId,
};
use platform_eve::{
    EsiJournalEntry, EsiWalletTransaction, GrantTokens, JournalFetch, TransactionsFetch,
    VerifiedIdentity,
};
use platform_jobs::{JobsConfig, Keys, RedisPool};
use platform_storage::testing::TestDb;
use platform_storage::Database;
use secrecy::{ExposeSecret, SecretString};
use url::Url;
use uuid::Uuid;

const NOW: i64 = 1_797_343_200_000;
const DAY: i64 = 86_400_000;
const CHARACTER: u64 = 2_112_625_428;
const OWNER: &str = "owner-hash-1";
const SCOPE: &str = "esi-wallet.read_character_wallet.v1";
const JITA: u64 = 60_003_760;
const TRIT: u32 = 34;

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

/// ESI's wallet.
struct FakeWallet {
    journal: Mutex<Vec<EsiJournalEntry>>,
    transactions: Mutex<Vec<EsiWalletTransaction>>,
    fetches: AtomicU32,
}

impl finance::WalletApi for FakeWallet {
    fn journal<'a>(
        &'a self,
        _c: EveCharacterId,
        _t: &'a SecretString,
    ) -> BoxFuture<'a, Result<JournalFetch, SyncError>> {
        Box::pin(async move {
            self.fetches.fetch_add(1, Ordering::SeqCst);
            Ok(JournalFetch {
                entries: self.journal.lock().unwrap().clone(),
                observed_at: Some(UnixMillis(NOW)),
                expires: None,
                skipped_invalid: 0,
            })
        })
    }
    fn transactions<'a>(
        &'a self,
        _c: EveCharacterId,
        _t: &'a SecretString,
    ) -> BoxFuture<'a, Result<TransactionsFetch, SyncError>> {
        Box::pin(async move {
            Ok(TransactionsFetch {
                transactions: self.transactions.lock().unwrap().clone(),
                observed_at: Some(UnixMillis(NOW)),
                expires: None,
                skipped_invalid: 0,
            })
        })
    }
}

struct Rig {
    clock: Arc<ManualClock>,
    db: Database,
    redis: RedisPool,
    keys: Keys,
    api: Arc<FakeWallet>,
    console: Arc<finance::FinanceService>,
    store: finance::PgFinanceStore,
    grants: Arc<GrantsService>,
    consent_while_enabled: Arc<GrantsService>,
    runner: Arc<SyncRunner>,
    accounts: accounts::AccountsService,
    account_store: Arc<accounts::PgAccountStore>,
    _test_db: TestDb,
}

impl Rig {
    async fn start() -> Self {
        Self::start_with(true).await
    }

    /// `imports_on = false` is the production wiring with `FINANCE__IMPORTS_ENABLED=false`: no
    /// wallet source runs, but records stay readable and the cleanup hooks stay.
    async fn start_with(imports_on: bool) -> Self {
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
        let api = Arc::new(FakeWallet {
            journal: Mutex::new(Vec::new()),
            transactions: Mutex::new(Vec::new()),
            fetches: AtomicU32::new(0),
        });
        let store = finance::PgFinanceStore::new(db.clone());
        let source = Arc::new(finance::WalletSource::new(
            api.clone(),
            store.clone(),
            clock.clone(),
        ));
        let console = Arc::new(finance::FinanceService::new(
            store.clone(),
            clock.clone(),
            imports_on,
        ));
        let grant_store = Arc::new(PgGrantStore::new(db.clone()));
        let ring = Arc::new(KeyRing::new([7; 32], None));
        let registry = Arc::new(if imports_on {
            grants::FeatureRegistry::new(vec![source.clone()])
        } else {
            grants::FeatureRegistry::new(vec![]).with_cleanup_only(source.clone())
        });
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
        let eraser = Arc::new(finance::FinanceEraser::new(store.clone()));
        let accounts = accounts
            .also_workspace_modules(vec![eraser.clone()], vec![eraser])
            .with_finance(console.clone());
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
            .start_consent(ws, EveCharacterId::new(CHARACTER), vec!["finance".into()])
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
        source: "wallet".into(),
        expected_generation: generation,
    }
}

/// The sale of 40 Tritanium at 8.00 ISK as the wallet reports it, and its journal row.
fn sale_transaction() -> EsiWalletTransaction {
    EsiWalletTransaction {
        transaction_id: 777,
        journal_ref_id: 5,
        type_id: TRIT,
        quantity: 40,
        unit_price: 800,
        is_buy: false,
        location_id: JITA,
        date: UnixMillis(NOW - DAY),
    }
}

fn entry(id: u64, ref_type: &str, amount: i64) -> EsiJournalEntry {
    EsiJournalEntry {
        id,
        ref_type: ref_type.into(),
        amount,
        context_id: Some(777),
        context_id_type: Some("market_transaction_id".into()),
        date: UnixMillis(NOW - DAY),
    }
}

fn manual_purchase() -> kernel::LotRequest {
    kernel::LotRequest {
        type_id: TRIT,
        quantity: 100,
        unit_cost: Some("5".into()),
        fees: "0".into(),
        character_id: None,
        location_id: Some(JITA),
        acquired_at: Some(UnixMillis(NOW - 5 * DAY)),
        category: "unclassified".into(),
        note: String::new(),
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn consent_sync_reconcile_repeat_revoke_and_account_deletion() {
    let rig = Rig::start().await;
    let ws = rig.link(1).await;
    rig.console.add_lot(&ws, manual_purchase()).await.unwrap();
    *rig.api.transactions.lock().unwrap() = vec![sale_transaction()];
    // The journal has the ISK of the sale but not yet its tax.
    *rig.api.journal.lock().unwrap() = vec![entry(5, "market_transaction", 32_000)];

    // The permission asked for is exactly the wallet scope.
    let id = rig.consent(&ws).await;
    // A job for a generation the grant is not at never reaches ESI.
    rig.runner.run_job(job(&id, 99)).await.unwrap();
    assert_eq!(rig.api.fetches.load(Ordering::SeqCst), 0);
    assert!(rig.console.overview(&ws).await.unwrap().sales.is_empty());

    // The sale arrives, but with unconfirmed fees no result is shown.
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    let o = rig.console.overview(&ws).await.unwrap();
    assert_eq!((o.sales.len(), o.sources.len()), (1, 1));
    assert_eq!(o.sales[0].reason, Some("fees_unreconciled"));
    assert_eq!((o.realized_total, o.unresolved_gross), (0, 32_000));

    // The journal catches up. Syncing twice more stores and counts nothing twice.
    *rig.api.journal.lock().unwrap() = vec![
        entry(5, "market_transaction", 32_000),
        entry(7, "transaction_tax", -800),
        entry(8, "brokers_fee", -200),
    ];
    for _ in 0..2 {
        rig.clock.advance(Duration::from_secs(3_700));
        rig.runner.run_job(job(&id, 1)).await.unwrap();
    }
    let o = rig.console.overview(&ws).await.unwrap();
    assert_eq!(o.sales.len(), 1);
    assert_eq!(o.sales[0].fees, Some(1_000));
    // 320.00 proceeds once, 10.00 fees once, 40 * 5.00 basis: 100.00 realized.
    assert_eq!(o.sales[0].profit, Some(11_000));
    assert_eq!(o.realized_total, 11_000);
    assert_eq!(rig.count("SELECT COUNT(*) FROM finance_sales").await, 1);
    assert_eq!(rig.count("SELECT COUNT(*) FROM finance_journal").await, 3);

    // Revoked consent: the import goes, the manual purchase stays, and nothing is invented.
    rig.grants.disconnect(&ws, &id).await.unwrap();
    let after = rig.console.overview(&ws).await.unwrap();
    assert!(after.sales.is_empty() && after.sources.is_empty());
    assert_eq!(after.lots.len(), 1);
    assert_eq!(after.lots[0].origin, "manual");
    assert_eq!(after.realized_total, 0);
    assert_eq!(rig.count("SELECT COUNT(*) FROM finance_journal").await, 0);

    // Account deletion erases everything.
    let again = rig.consent(&ws).await;
    rig.runner.run_job(job(&again, 1)).await.unwrap();
    assert_eq!(rig.console.overview(&ws).await.unwrap().sales.len(), 1);
    rig.accounts
        .delete_account(DiscordUserId::new(1))
        .await
        .unwrap();
    for sql in [
        "SELECT COUNT(*) FROM finance_lots",
        "SELECT COUNT(*) FROM finance_sales",
        "SELECT COUNT(*) FROM finance_journal",
        "SELECT COUNT(*) FROM finance_sources",
    ] {
        assert_eq!(rig.count(sql).await, 0, "{sql} was not erased");
    }
    rig.stop().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn with_imports_switched_off_manual_records_work_and_disconnect_still_purges() {
    let rig = Rig::start_with(false).await;
    let ws = rig.link(1).await;
    // The permission cannot be requested: no source offers the feature.
    assert!(rig
        .grants
        .start_consent(&ws, EveCharacterId::new(CHARACTER), vec!["finance".into()])
        .await
        .is_err());
    // Manual records need no wallet and no grant.
    rig.console.add_lot(&ws, manual_purchase()).await.unwrap();
    rig.console
        .add_sale(
            &ws,
            kernel::SaleRequest {
                type_id: TRIT,
                quantity: 100,
                unit_price: "8".into(),
                fees: Some("24".into()),
                character_id: None,
                location_id: None,
                sold_at: Some(UnixMillis(NOW - DAY)),
                category: "gas".into(),
                note: String::new(),
            },
        )
        .await
        .unwrap();
    let o = rig.console.overview(&ws).await.unwrap();
    assert!(!o.imports_enabled);
    assert_eq!(o.realized_total, 27_600);
    // Rows imported by an earlier run are still there and a grant saved then still cleans up.
    rig.store
        .commit_wallet(&finance::WalletCommit {
            workspace: ws.clone(),
            character: EveCharacterId::new(CHARACTER),
            now: UnixMillis(NOW),
            observed_at: None,
            skipped_invalid: 0,
            skipped_other: 0,
            transactions: vec![finance::WalletTransaction {
                transaction_id: 900,
                journal_ref_id: 9,
                type_id: TRIT,
                quantity: 5,
                unit_price: 100,
                is_buy: false,
                location_id: JITA,
                date: UnixMillis(NOW),
            }],
            journal: vec![],
        })
        .await
        .unwrap();
    assert_eq!(rig.console.overview(&ws).await.unwrap().sales.len(), 2);
    let grant_id = rig.consent(&ws).await;
    rig.runner.run_job(job(&grant_id, 1)).await.unwrap();
    assert_eq!(rig.api.fetches.load(Ordering::SeqCst), 0);
    rig.grants.disconnect(&ws, &grant_id).await.unwrap();
    let after = rig.console.overview(&ws).await.unwrap();
    assert_eq!(after.sales.len(), 1);
    assert_eq!(after.sales[0].origin, "manual");
    assert_eq!(rig.count("SELECT COUNT(*) FROM finance_sources").await, 0);
    rig.stop().await;
}
