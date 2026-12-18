//! In-memory fakes and a real temp-file SQLite for the grants tests.
#![allow(dead_code)]

use std::collections::HashMap;
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, GrantError, ManualClock, OneTimeStore, PortError, StagedSync, SyncError,
    SyncReport, SyncRun, SyncSource, SyncSourceSpec, UnixMillis, WorkspaceCharacters, WorkspaceId,
};
use platform_eve::{GrantTokens, VerifiedIdentity};
use platform_storage::{Database, StorageConfig};
use secrecy::SecretString;
use tempfile::TempDir;
use url::Url;

use crate::{
    ConsentSecrets, FeatureRegistry, GrantsDeps, GrantsService, KeyRing, SqliteGrantStore,
    TokenSource,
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
            Ok(self
                .owners
                .lock()
                .unwrap()
                .get(&(w.as_str().to_owned(), c.get()))
                .cloned())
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

pub struct FakeSso {
    pub identity: Mutex<FakeIdentity>,
    pub exchanges: AtomicU32,
    pub authorize_calls: Mutex<Vec<(String, Vec<String>)>>,
    clock: Arc<ManualClock>,
}

impl FakeSso {
    pub fn new(clock: Arc<ManualClock>) -> Self {
        Self {
            identity: Mutex::new(FakeIdentity {
                character: CHARACTER,
                owner: Some(OWNER.to_owned()),
                scopes: vec![ASSETS_SCOPE.to_owned()],
                refresh_token: "refresh-token-1".to_owned(),
                fail: None,
            }),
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

/// A source for feature `assets`; counts its calls.
#[derive(Default)]
pub struct MockAssetsSource {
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

pub struct Harness {
    pub svc: Arc<GrantsService>,
    pub store: Arc<SqliteGrantStore>,
    pub sso: Arc<FakeSso>,
    pub characters: Arc<FakeCharacters>,
    pub one_time: Arc<FakeOneTime>,
    pub keys: Arc<KeyRing>,
    pub source: Arc<MockAssetsSource>,
    pub clock: Arc<ManualClock>,
    pub db: Database,
    _dir: TempDir,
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
    let svc = Arc::new(GrantsService::new(GrantsDeps {
        store: store.clone(),
        registry: Arc::new(FeatureRegistry::new(vec![
            source.clone() as Arc<dyn SyncSource>
        ])),
        tokens: sso.clone(),
        characters: characters.clone(),
        one_time: one_time.clone(),
        keys: keys.clone(),
        clock: clock.clone(),
        secrets: Arc::new(CountingSecrets::default()),
        state_ttl: Duration::from_secs(600),
    }));
    Harness {
        svc,
        store,
        sso,
        characters,
        one_time,
        keys,
        source,
        clock,
        db,
        _dir: dir,
    }
}
