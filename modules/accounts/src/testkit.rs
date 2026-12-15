//! In-memory fakes for the ports, shared by unit tests.
#![allow(dead_code)]

use std::collections::HashMap;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    ActiveAlertCount, DeliveryFailure, DirectMessage, DiscordUserId, ErrorCategory, EveCharacterId,
    ManualClock, NotificationSink, OneTimeStore, PortError, UnixMillis,
};
use platform_storage::{Database, StorageConfig};
use secrecy::SecretString;
use tempfile::TempDir;
use url::Url;

use crate::{
    AccountsConfig, AccountsError, AccountsService, IdentityClaim, IdentityProvider, LoginSecrets,
    SqliteAccountStore,
};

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

pub struct FakeIdentity {
    pub calls: AtomicU32,
    pub result: Mutex<Result<IdentityClaim, AccountsError>>,
}

impl FakeIdentity {
    pub fn ok(id: u64, name: &str) -> Self {
        Self {
            calls: AtomicU32::new(0),
            result: Mutex::new(Ok(IdentityClaim {
                character_id: EveCharacterId::new(id),
                name: name.into(),
            })),
        }
    }
    pub fn set(&self, result: Result<IdentityClaim, AccountsError>) {
        *self.result.lock().unwrap() = result;
    }
    pub fn calls(&self) -> u32 {
        self.calls.load(Ordering::SeqCst)
    }
}

impl IdentityProvider for FakeIdentity {
    fn authorize_url(
        &self,
        state: &str,
        challenge: &str,
    ) -> BoxFuture<'_, Result<Url, AccountsError>> {
        let url = Url::parse(&format!(
            "https://login.example.test/authorize?state={state}&code_challenge={challenge}"
        ))
        .unwrap();
        Box::pin(async move { Ok(url) })
    }
    fn exchange(
        &self,
        _code: &str,
        _verifier: &SecretString,
    ) -> BoxFuture<'_, Result<IdentityClaim, AccountsError>> {
        self.calls.fetch_add(1, Ordering::SeqCst);
        let result = self.result.lock().unwrap().clone();
        Box::pin(async move { result })
    }
}

#[derive(Default)]
pub struct CountingSecrets(AtomicU32);

impl LoginSecrets for CountingSecrets {
    fn state(&self) -> Result<String, AccountsError> {
        Ok(format!(
            "state-{}",
            self.0.fetch_add(1, Ordering::SeqCst) + 1
        ))
    }
    fn pkce(&self) -> Result<(SecretString, String), AccountsError> {
        let n = self.0.load(Ordering::SeqCst);
        Ok((
            SecretString::from(format!("verifier-{n}")),
            format!("challenge-{n}"),
        ))
    }
}

pub struct FakeSink {
    pub calls: Mutex<Vec<DiscordUserId>>,
    pub result: Mutex<Result<(), DeliveryFailure>>,
}

impl FakeSink {
    pub fn new() -> Self {
        Self {
            calls: Mutex::new(Vec::new()),
            result: Mutex::new(Ok(())),
        }
    }
    pub fn set(&self, result: Result<(), DeliveryFailure>) {
        *self.result.lock().unwrap() = result;
    }
    pub fn calls(&self) -> usize {
        self.calls.lock().unwrap().len()
    }
}

impl NotificationSink for FakeSink {
    fn send_direct(
        &self,
        user: DiscordUserId,
        _message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        self.calls.lock().unwrap().push(user);
        let result = self.result.lock().unwrap().clone();
        Box::pin(async move { result })
    }
}

pub struct FakeAlerts(pub Mutex<Result<u32, ()>>);

impl ActiveAlertCount for FakeAlerts {
    fn active_alerts(&self, _user: DiscordUserId) -> BoxFuture<'_, Result<u32, PortError>> {
        let result = *self.0.lock().unwrap();
        Box::pin(async move {
            result.map_err(|()| PortError::new(ErrorCategory::TransientInfra, "alerts down"))
        })
    }
}

pub struct Harness {
    pub svc: Arc<AccountsService>,
    pub store: Arc<SqliteAccountStore>,
    pub one_time: Arc<FakeOneTime>,
    pub identity: Arc<FakeIdentity>,
    pub sink: Arc<FakeSink>,
    pub alerts: Arc<FakeAlerts>,
    pub clock: Arc<ManualClock>,
    pub db: Database,
    _dir: TempDir,
}

pub const START_MS: i64 = 10_000_000;

pub async fn harness() -> Harness {
    harness_with_limit(100).await
}

pub async fn harness_with_limit(limit: u32) -> Harness {
    let dir = TempDir::new().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("t.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let store = Arc::new(SqliteAccountStore::new(db.clone()));
    let one_time = Arc::new(FakeOneTime::default());
    let identity = Arc::new(FakeIdentity::ok(2_112_625_428, "Test Pilot"));
    let sink = Arc::new(FakeSink::new());
    let alerts = Arc::new(FakeAlerts(Mutex::new(Ok(0))));
    let clock = Arc::new(ManualClock::new(UnixMillis(START_MS)));
    let svc = Arc::new(AccountsService::new(
        store.clone(),
        one_time.clone(),
        identity.clone(),
        Arc::new(CountingSecrets::default()),
        sink.clone(),
        alerts.clone(),
        clock.clone(),
        AccountsConfig {
            state_ttl: Duration::from_secs(600),
            rate_limit_per_minute: limit,
            scopes: Vec::new(),
        },
    ));
    Harness {
        svc,
        store,
        one_time,
        identity,
        sink,
        alerts,
        clock,
        db,
        _dir: dir,
    }
}
