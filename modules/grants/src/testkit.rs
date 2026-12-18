//! In-memory fakes and a real temp-file SQLite for the grants tests.
#![allow(dead_code)]

use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, GrantError, ManualClock, OneTimeStore, PortError, StagedSync, SyncError,
    SyncReport, SyncRun, SyncSource, SyncSourceSpec, UnixMillis, WorkspaceCharacters, WorkspaceId,
};
use platform_eve::{GrantTokens, VerifiedIdentity};
use platform_storage::{Database, StorageConfig};
use secrecy::{ExposeSecret, SecretString};
use tempfile::TempDir;
use url::Url;

use crate::{
    CharacterLeases, ConsentSecrets, FeatureRegistry, GrantsDeps, GrantsService, KeyRing,
    LeaseGuard, SqliteGrantStore, TokenDeps, TokenService, TokenSource,
};

pub const START_MS: i64 = 10_000_000;
pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const OWNER: &str = "owner-hash-1";
pub const ASSETS_SCOPE: &str = "esi-assets.read_assets.v1";

pub fn ws(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

#[derive(Default)]
pub struct FakeOneTime {
    pub entries: Mutex<HashMap<String, (String, Duration)>>,
}

impl OneTimeStore for FakeOneTime {
    fn put(&self, key: &str, value: &str, ttl: Duration) -> BoxFuture<'_, Result<bool, PortError>> {
        let (key, value) = (key.to_owned(), value.to_owned());
        Box::pin(async move {
            let mut map = self.entries.lock().unwrap();
            if map.contains_key(&key) {
                return Ok(false);
            }
            map.insert(key, (value, ttl));
            Ok(true)
        })
    }
    fn take(&self, key: &str) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        let key = key.to_owned();
        Box::pin(async move { Ok(self.entries.lock().unwrap().remove(&key).map(|(v, _)| v)) })
    }
}

/// Who owns which character: `(workspace, character)` → stored owner hash.
#[derive(Default)]
pub struct FakeCharacters {
    pub owners: Mutex<HashMap<(String, u64), Option<String>>>,
    /// After this many more lookups every character is removed, as if a logout landed in
    /// between two checks.
    pub vanish_after: Mutex<Option<u32>>,
}

impl FakeCharacters {
    pub fn set(&self, workspace: &str, character: u64, owner: Option<&str>) {
        self.owners
            .lock()
            .unwrap()
            .insert((workspace.to_owned(), character), owner.map(str::to_owned));
    }
    pub fn remove(&self, workspace: &str, character: u64) {
        self.owners
            .lock()
            .unwrap()
            .remove(&(workspace.to_owned(), character));
    }
}

impl WorkspaceCharacters for FakeCharacters {
    fn owner_of<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<Option<Option<String>>, PortError>> {
        Box::pin(async move {
            let answer = self
                .owners
                .lock()
                .unwrap()
                .get(&(w.as_str().to_owned(), c.get()))
                .cloned();
            let mut vanish = self.vanish_after.lock().unwrap();
            if let Some(left) = vanish.as_mut() {
                *left = left.saturating_sub(1);
                if *left == 0 {
                    *vanish = None;
                    self.owners.lock().unwrap().clear();
                }
            }
            Ok(answer)
        })
    }
}

/// What the fake SSO returns for the next exchange.
#[derive(Clone)]
pub struct FakeIdentity {
    pub character: u64,
    pub owner: Option<String>,
    pub scopes: Vec<String>,
    pub refresh_token: String,
    pub fail: Option<GrantError>,
}

/// What the fake SSO returns for the next refresh.
#[derive(Clone)]
pub struct RefreshPlan {
    pub character: u64,
    pub owner: Option<String>,
    /// A rotated refresh token; `None` keeps the one that was sent.
    pub rotated: Option<String>,
    pub lifetime_ms: i64,
    pub fail: Option<GrantError>,
}

pub type RefreshHook = Arc<dyn Fn() -> BoxFuture<'static, ()> + Send + Sync>;

pub struct FakeSso {
    pub revoke_calls: AtomicU32,
    pub revoked: Mutex<Vec<String>>,
    pub revoke_fails: AtomicBool,
    pub identity: Mutex<FakeIdentity>,
    pub refresh_plan: Mutex<RefreshPlan>,
    pub refresh_calls: AtomicU32,
    pub refresh_seen: Mutex<Vec<String>>,
    pub refresh_hook: Mutex<Option<RefreshHook>>,
    pub exchanges: AtomicU32,
    pub authorize_calls: Mutex<Vec<(String, Vec<String>)>>,
    clock: Arc<ManualClock>,
}

impl FakeSso {
    pub fn new(clock: Arc<ManualClock>) -> Self {
        Self {
            revoke_calls: AtomicU32::new(0),
            revoked: Mutex::new(Vec::new()),
            revoke_fails: AtomicBool::new(false),
            identity: Mutex::new(FakeIdentity {
                character: CHARACTER,
                owner: Some(OWNER.to_owned()),
                scopes: vec![ASSETS_SCOPE.to_owned()],
                refresh_token: "refresh-token-1".to_owned(),
                fail: None,
            }),
            refresh_plan: Mutex::new(RefreshPlan {
                character: CHARACTER,
                owner: Some(OWNER.to_owned()),
                rotated: None,
                lifetime_ms: 1_200_000,
                fail: None,
            }),
            refresh_calls: AtomicU32::new(0),
            refresh_seen: Mutex::new(Vec::new()),
            refresh_hook: Mutex::new(None),
            exchanges: AtomicU32::new(0),
            authorize_calls: Mutex::new(Vec::new()),
            clock,
        }
    }
}

impl TokenSource for FakeSso {
    fn authorize_url<'a>(
        &'a self,
        state: &'a str,
        challenge: &'a str,
        scopes: &'a [String],
    ) -> BoxFuture<'a, Result<Url, GrantError>> {
        Box::pin(async move {
            self.authorize_calls
                .lock()
                .unwrap()
                .push((state.to_owned(), scopes.to_vec()));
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
        Box::pin(async move {
            self.exchanges.fetch_add(1, Ordering::SeqCst);
            let id = self.identity.lock().unwrap().clone();
            if let Some(error) = id.fail {
                return Err(error);
            }
            Ok(GrantTokens {
                identity: VerifiedIdentity {
                    character_id: EveCharacterId::new(id.character),
                    character_name: "Test Pilot".to_owned(),
                    owner_hash: id.owner,
                    scopes: id.scopes,
                },
                access_token: SecretString::from("access-token-1".to_owned()),
                expires_at: UnixMillis(self.clock.now().as_i64() + 1_200_000),
                refresh_token: SecretString::from(id.refresh_token),
            })
        })
    }

    fn revoke<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<(), GrantError>> {
        Box::pin(async move {
            self.revoke_calls.fetch_add(1, Ordering::SeqCst);
            self.revoked
                .lock()
                .unwrap()
                .push(refresh_token.expose_secret().to_owned());
            if self.revoke_fails.load(Ordering::SeqCst) {
                return Err(GrantError::Unavailable);
            }
            Ok(())
        })
    }

    fn refresh<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>> {
        Box::pin(async move {
            let n = self.refresh_calls.fetch_add(1, Ordering::SeqCst) + 1;
            self.refresh_seen
                .lock()
                .unwrap()
                .push(refresh_token.expose_secret().to_owned());
            // Let a concurrent caller run while this refresh is "in flight".
            tokio::task::yield_now().await;
            let hook = self.refresh_hook.lock().unwrap().clone();
            if let Some(hook) = hook {
                hook().await;
            }
            let plan = self.refresh_plan.lock().unwrap().clone();
            if let Some(error) = plan.fail {
                return Err(error);
            }
            Ok(GrantTokens {
                identity: VerifiedIdentity {
                    character_id: EveCharacterId::new(plan.character),
                    character_name: "Test Pilot".to_owned(),
                    owner_hash: plan.owner,
                    scopes: vec![ASSETS_SCOPE.to_owned()],
                },
                access_token: SecretString::from(format!("access-token-r{n}")),
                expires_at: UnixMillis(self.clock.now().as_i64() + plan.lifetime_ms),
                refresh_token: SecretString::from(
                    plan.rotated
                        .unwrap_or_else(|| refresh_token.expose_secret().to_owned()),
                ),
            })
        })
    }
}

/// An in-memory lease table; `refuse` makes every acquire fail as if someone else held it.
#[derive(Default)]
pub struct FakeLeases {
    /// Runs once when a lease is granted: what another process did while this one waited.
    pub on_acquire: Mutex<Option<RefreshHook>>,
    pub refuse: AtomicBool,
    pub acquired: AtomicU32,
    pub released: AtomicU32,
    pub held: Mutex<std::collections::HashSet<String>>,
}

struct FakeGuard {
    leases: Arc<FakeLeases>,
    key: String,
}

impl LeaseGuard for FakeGuard {
    fn release(self: Box<Self>) -> BoxFuture<'static, ()> {
        Box::pin(async move {
            self.leases.held.lock().unwrap().remove(&self.key);
            self.leases.released.fetch_add(1, Ordering::SeqCst);
        })
    }
}

pub struct SharedLeases(pub Arc<FakeLeases>);

impl CharacterLeases for SharedLeases {
    fn acquire<'a>(
        &'a self,
        key: &'a str,
        _ttl: Duration,
    ) -> BoxFuture<'a, Result<Option<Box<dyn LeaseGuard>>, PortError>> {
        Box::pin(async move {
            if self.0.refuse.load(Ordering::SeqCst) {
                return Ok(None);
            }
            if !self.0.held.lock().unwrap().insert(key.to_owned()) {
                return Ok(None);
            }
            self.0.acquired.fetch_add(1, Ordering::SeqCst);
            let hook = self.0.on_acquire.lock().unwrap().take();
            if let Some(hook) = hook {
                hook().await;
            }
            Ok(Some(Box::new(FakeGuard {
                leases: self.0.clone(),
                key: key.to_owned(),
            }) as Box<dyn LeaseGuard>))
        })
    }
}

#[derive(Default)]
pub struct CountingSecrets {
    n: AtomicU64,
}

impl ConsentSecrets for CountingSecrets {
    fn state(&self) -> Result<String, GrantError> {
        Ok(format!("s{}", self.n.fetch_add(1, Ordering::SeqCst)))
    }
    fn pkce(&self) -> Result<(SecretString, String), GrantError> {
        Ok((SecretString::from("v".repeat(43)), "challenge".to_owned()))
    }
    fn grant_id(&self) -> Result<kernel::GrantId, GrantError> {
        Ok(
            format!("{:032x}", self.n.fetch_add(1, Ordering::SeqCst) + 0x1000)
                .parse()
                .unwrap(),
        )
    }
}

pub type RunHook = Arc<dyn Fn() -> BoxFuture<'static, ()> + Send + Sync>;

/// A source for feature `assets`; counts its calls.
#[derive(Default)]
pub struct MockAssetsSource {
    /// Returned (once) by the next `run`.
    pub run_error: Mutex<Option<SyncError>>,
    /// Awaited inside `run`, to change the world while a sync is in flight.
    pub during_run: Mutex<Option<RunHook>>,
    /// Awaited inside `commit`, after the data is written.
    pub during_commit: Mutex<Option<RunHook>>,
    /// Reported by `commit` as the ESI cache expiry.
    pub report_next: Mutex<Option<Duration>>,
    pub fail_purge: AtomicBool,
    pub runs: AtomicU32,
    pub commits: AtomicU32,
    pub purges: AtomicU32,
}

impl SyncSource for MockAssetsSource {
    fn spec(&self) -> SyncSourceSpec {
        SyncSourceSpec {
            source: "assets",
            feature: kernel::FeatureSpec {
                id: "assets",
                scopes: &[ASSETS_SCOPE],
            },
            interval: Duration::from_secs(3600),
        }
    }
    fn run<'a>(&'a self, _run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            self.runs.fetch_add(1, Ordering::SeqCst);
            let hook = self.during_run.lock().unwrap().clone();
            if let Some(hook) = hook {
                hook().await;
            }
            if let Some(error) = self.run_error.lock().unwrap().take() {
                return Err(error);
            }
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
            let hook = self.during_commit.lock().unwrap().clone();
            if let Some(hook) = hook {
                hook().await;
            }
            Ok(SyncReport {
                next_eligible_in: *self.report_next.lock().unwrap(),
            })
        })
    }
    fn purge<'a>(
        &'a self,
        _workspace: &'a WorkspaceId,
        _character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.purges.fetch_add(1, Ordering::SeqCst);
            if self.fail_purge.load(Ordering::SeqCst) {
                return Err(PortError::new(
                    kernel::ErrorCategory::TransientInfra,
                    "purge failed",
                ));
            }
            Ok(())
        })
    }
}

pub struct Harness {
    pub svc: Arc<GrantsService>,
    pub store: Arc<SqliteGrantStore>,
    pub sso: Arc<FakeSso>,
    pub characters: Arc<FakeCharacters>,
    pub one_time: Arc<FakeOneTime>,
    pub keys: Arc<KeyRing>,
    pub source: Arc<MockAssetsSource>,
    pub clock: Arc<ManualClock>,
    pub tokens: Arc<TokenService>,
    pub runner: Arc<crate::SyncRunner>,
    pub stats: Arc<crate::GrantStats>,
    pub leases: Arc<FakeLeases>,
    pub registry: Arc<FeatureRegistry>,
    pub db: Database,
    pub db_path: std::path::PathBuf,
    _dir: TempDir,
}

/// Builds a token service over this harness's store with the given key ring.
pub fn token_service(h: &Harness, keys: Arc<KeyRing>) -> Arc<TokenService> {
    Arc::new(TokenService::new(TokenDeps {
        store: h.store.clone(),
        keys,
        tokens: h.sso.clone(),
        leases: Arc::new(SharedLeases(h.leases.clone())),
        registry: h.registry.clone(),
        clock: h.clock.clone(),
    }))
}

/// Starts and completes a consent for the default workspace and character.
pub async fn connect(h: &Harness) -> kernel::GrantId {
    use kernel::GrantCallback;
    let url = h
        .svc
        .start_consent(
            &ws(WS),
            EveCharacterId::new(CHARACTER),
            vec!["assets".into()],
        )
        .await
        .unwrap();
    let state = url
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned();
    h.svc.complete(&state, "code", Some(&ws(WS))).await.unwrap()
}

pub async fn harness() -> Harness {
    let dir = TempDir::new().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("t.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let clock = Arc::new(ManualClock::new(UnixMillis(START_MS)));
    let store = Arc::new(SqliteGrantStore::new(db.clone()));
    let sso = Arc::new(FakeSso::new(clock.clone()));
    let characters = Arc::new(FakeCharacters::default());
    characters.set(WS, CHARACTER, Some(OWNER));
    let one_time = Arc::new(FakeOneTime::default());
    let keys = Arc::new(KeyRing::new([9; 32], None));
    let source = Arc::new(MockAssetsSource::default());
    let registry = Arc::new(FeatureRegistry::new(vec![
        source.clone() as Arc<dyn SyncSource>
    ]));
    let leases = Arc::new(FakeLeases::default());
    let stats = Arc::new(crate::GrantStats::default());
    let svc = Arc::new(
        GrantsService::new(GrantsDeps {
            store: store.clone(),
            registry: registry.clone(),
            tokens: sso.clone(),
            characters: characters.clone(),
            one_time: one_time.clone(),
            keys: keys.clone(),
            clock: clock.clone(),
            secrets: Arc::new(CountingSecrets::default()),
            state_ttl: Duration::from_secs(600),
        })
        .with_stats(stats.clone()),
    );
    let db_path = dir.path().join("t.db");
    let tokens = Arc::new(
        TokenService::new(TokenDeps {
            store: store.clone(),
            keys: keys.clone(),
            tokens: sso.clone(),
            leases: Arc::new(SharedLeases(leases.clone())),
            registry: registry.clone(),
            clock: clock.clone(),
        })
        .with_stats(stats.clone()),
    );
    let runner = Arc::new(
        crate::SyncRunner::new(crate::RunnerDeps {
            store: store.clone(),
            registry: registry.clone(),
            tokens: tokens.clone(),
            clock: clock.clone(),
        })
        .with_stats(stats.clone()),
    );
    Harness {
        svc,
        store,
        sso,
        characters,
        one_time,
        keys,
        source,
        clock,
        tokens,
        runner,
        stats,
        leases,
        registry,
        db,
        db_path,
        _dir: dir,
    }
}
