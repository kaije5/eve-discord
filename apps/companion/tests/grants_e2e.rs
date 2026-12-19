//! P02 acceptance: consent, sync, refresh rotation, disconnect, a replayed job and account
//! deletion, over real PostgreSQL (`TEST_POSTGRES_URL`) and Redis (`REDIS_URL`), the real accounts and grants services and
//! the real job runner. The EVE SSO wire format is covered with signed tokens in
//! `platform-eve/tests/sso_grant.rs`; here a scripted `TokenSource` stands in for EVE, and a
//! counting source stands in for a feature module (the production registry is empty until P03).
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
use kernel::{
    AccessTokens, DeliveryFailure, DirectMessage, DiscordUserId, EveCharacterId, GrantCallback,
    GrantError, GrantId, GrantStatus, ManualClock, NotificationSink, PortError, StagedSync,
    SyncError, SyncReport, SyncRun, SyncSource, SyncSourceSpec, SyncState, UnixMillis, WorkspaceId,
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

/// A feature module's source that only counts.
#[derive(Default)]
struct CountingAssets {
    runs: AtomicU32,
    commits: AtomicU32,
    purges: AtomicU32,
}

impl SyncSource for CountingAssets {
    fn spec(&self) -> SyncSourceSpec {
        SyncSourceSpec {
            source: "assets",
            feature: kernel::FeatureSpec {
                id: "assets",
                scopes: &[SCOPE],
            },
            interval: Duration::from_secs(3600),
        }
    }
    fn run<'a>(&'a self, _run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            self.runs.fetch_add(1, Ordering::SeqCst);
            Ok(StagedSync(Box::new(())))
        })
    }
    fn commit<'a>(
        &'a self,
        _run: &'a SyncRun,
        _staged: StagedSync,
    ) -> BoxFuture<'a, Result<SyncReport, SyncError>> {
        Box::pin(async move {
            self.commits.fetch_add(1, Ordering::SeqCst);
            Ok(SyncReport::default())
        })
    }
    fn purge<'a>(
        &'a self,
        _workspace: &'a WorkspaceId,
        _character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.purges.fetch_add(1, Ordering::SeqCst);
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

struct Rig {
    clock: Arc<ManualClock>,
    db: Database,
    redis: RedisPool,
    keys: Keys,
    eve: Arc<ScriptedEve>,
    source: Arc<CountingAssets>,
    grants: Arc<GrantsService>,
    tokens: Arc<TokenService>,
    runner: Arc<SyncRunner>,
    accounts: accounts::AccountsService,
    store: Arc<accounts::SqliteAccountStore>,
    _test_db: TestDb,
}

impl Rig {
    async fn start() -> Self {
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
        let source = Arc::new(CountingAssets::default());
        let grant_store = Arc::new(SqliteGrantStore::new(db.clone()));
        let ring = Arc::new(KeyRing::new([7; 32], None));
        let registry = Arc::new(grants::FeatureRegistry::new(vec![source.clone()]));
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
        Self {
            clock,
            db,
            redis,
            keys,
            eve,
            source,
            grants,
            tokens,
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

    async fn access(&self, ws: &WorkspaceId) -> Result<kernel::AccessToken, GrantError> {
        self.tokens
            .access_token(ws, EveCharacterId::new(CHARACTER), "assets")
            .await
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

/// Every row of every table rendered as text, plus the stored ciphertext in raw form, to prove
/// no token is stored in the clear.
async fn database_bytes(db: &Database) -> Vec<u8> {
    let tables: Vec<String> = sqlx::query_scalar(
        "SELECT table_name::TEXT FROM information_schema.tables WHERE table_schema = 'public'",
    )
    .fetch_all(db.pool())
    .await
    .unwrap();
    let mut all = Vec::new();
    for table in tables {
        // The names come from the catalog, not from input.
        let dump: Option<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
            "SELECT string_agg(t::TEXT, ' ') FROM \"{table}\" t"
        )))
        .fetch_one(db.pool())
        .await
        .unwrap();
        all.extend(dump.unwrap_or_default().into_bytes());
    }
    // `t::TEXT` shows a binary column as hex; look at the raw bytes as well.
    let raw: Vec<Vec<u8>> = sqlx::query_scalar("SELECT refresh_ciphertext FROM grants_grants")
        .fetch_all(db.pool())
        .await
        .unwrap();
    all.extend(raw.into_iter().flatten());
    all
}

fn contains(haystack: &[u8], needle: &str) -> bool {
    haystack
        .windows(needle.len())
        .any(|w| w == needle.as_bytes())
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn consent_sync_rotation_disconnect_replay_and_account_deletion() {
    let rig = Rig::start().await;
    let ws = rig.link(1).await;

    // Consent: only the registered feature's scope is requested, and the grant is stored.
    let id = rig.consent(&ws).await;
    assert_eq!(
        rig.eve.scopes_asked.lock().unwrap().as_slice(),
        &[vec![SCOPE.to_owned()]]
    );
    let views = rig.grants.list(&ws).await.unwrap();
    assert_eq!(views.len(), 1);
    assert_eq!(views[0].scopes, vec![SCOPE.to_owned()]);
    assert_eq!(views[0].status, GrantStatus::Active);
    // The refresh token is encrypted at rest. (Access tokens are never written at all.)
    let bytes = database_bytes(&rig.db).await;
    assert!(!contains(&bytes, "refresh-token-1"));
    assert!(!contains(&bytes, "access-token-1"));

    // Sync: the runner runs the source and records the state.
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    assert_eq!(rig.source.runs.load(Ordering::SeqCst), 1);
    assert_eq!(rig.source.commits.load(Ordering::SeqCst), 1);
    let views = rig.grants.list(&ws).await.unwrap();
    assert_eq!(views[0].sources[0].state, SyncState::Ok);
    assert!(views[0].sources[0].last_complete_at.is_some());

    // Refresh rotation: each refresh sends the token the previous one returned.
    *rig.eve.next_refresh.lock().unwrap() = Some("refresh-token-2".into());
    rig.clock.advance(Duration::from_secs(1300));
    rig.access(&ws).await.unwrap();
    *rig.eve.next_refresh.lock().unwrap() = Some("refresh-token-3".into());
    rig.clock.advance(Duration::from_secs(1300));
    rig.access(&ws).await.unwrap();
    assert_eq!(
        rig.eve.refresh_seen.lock().unwrap().as_slice(),
        &[
            // The sync's own token (the consent's access token is not kept), then the rotation.
            "refresh-token-1".to_owned(),
            "refresh-token-1".to_owned(),
            "refresh-token-2".to_owned()
        ]
    );

    // Redis loses everything: the grant and its ciphertext live in PostgreSQL and survive.
    redis_cleanup::remove_namespace(&rig.redis, &rig.keys).await;
    assert_eq!(rig.grants.list(&ws).await.unwrap().len(), 1);
    rig.clock.advance(Duration::from_secs(1300));
    rig.access(&ws).await.unwrap();
    assert_eq!(
        rig.eve.refresh_seen.lock().unwrap().last().unwrap(),
        "refresh-token-3"
    );

    // Disconnect: the credential is gone, EVE is asked to revoke the latest token and the
    // source purges what it stored.
    rig.grants.disconnect(&ws, &id).await.unwrap();
    assert!(rig.grants.list(&ws).await.unwrap().is_empty());
    assert_eq!(rig.count("SELECT COUNT(*) FROM grants_grants").await, 0);
    assert_eq!(
        rig.eve.revoked.lock().unwrap().as_slice(),
        &["refresh-token-3".to_owned()]
    );
    assert_eq!(rig.source.purges.load(Ordering::SeqCst), 1);
    let bytes = database_bytes(&rig.db).await;
    assert!(!contains(&bytes, "refresh-token-3"));

    // A job queued before the disconnect finds nothing to do and never reaches EVE or the source.
    let runs = rig.source.runs.load(Ordering::SeqCst);
    let refreshes = rig.eve.refresh_seen.lock().unwrap().len();
    rig.runner.run_job(job(&id, 1)).await.unwrap();
    assert_eq!(rig.source.runs.load(Ordering::SeqCst), runs);
    assert_eq!(rig.eve.refresh_seen.lock().unwrap().len(), refreshes);
    assert_eq!(rig.access(&ws).await.unwrap_err(), GrantError::NotFound);

    // Account deletion removes a grant made afterwards, with its schedules.
    let again = rig.consent(&ws).await;
    assert_ne!(again, id);
    assert_eq!(rig.count("SELECT COUNT(*) FROM grants_grants").await, 1);
    rig.accounts
        .delete_account(DiscordUserId::new(1))
        .await
        .unwrap();
    assert_eq!(rig.count("SELECT COUNT(*) FROM grants_grants").await, 0);
    assert_eq!(rig.count("SELECT COUNT(*) FROM grants_features").await, 0);
    assert_eq!(
        rig.count("SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'")
            .await,
        0
    );
    assert_eq!(rig.eve.revoked.lock().unwrap().len(), 2);
    assert!(rig.source.purges.load(Ordering::SeqCst) >= 2);
    assert!(rig.grants.list(&ws).await.unwrap().is_empty());
    rig.stop().await;
}
