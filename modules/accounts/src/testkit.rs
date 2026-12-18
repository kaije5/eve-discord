//! In-memory fakes for the ports, shared by unit tests.
#![allow(dead_code)]

use std::collections::HashMap;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    ActiveAlertCount, Clock, DeliveryFailure, DirectMessage, DiscordUserId, ErrorCategory,
    EveCharacterId, ManualClock, NotificationSink, OneTimeStore, PortError, SessionRecord,
    SessionStore, UnixMillis, UserDataEraser, WorkspaceId,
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

/// An in-memory session store that honors the TTL against the injected clock, and can be told
/// to fail or to ignore the TTL (so the service's own expiry check is what denies).
pub struct FakeSessions {
    clock: Arc<ManualClock>,
    pub entries: Mutex<HashMap<String, (SessionRecord, i64)>>,
    pub down: std::sync::atomic::AtomicBool,
    pub ignore_ttl: std::sync::atomic::AtomicBool,
    pub gets: AtomicU32,
    pub revoked_workspaces: Mutex<Vec<WorkspaceId>>,
}

impl FakeSessions {
    pub fn new(clock: Arc<ManualClock>) -> Self {
        Self {
            clock,
            entries: Mutex::default(),
            down: std::sync::atomic::AtomicBool::new(false),
            ignore_ttl: std::sync::atomic::AtomicBool::new(false),
            gets: AtomicU32::new(0),
            revoked_workspaces: Mutex::default(),
        }
    }
    fn check(&self) -> Result<(), PortError> {
        if self.down.load(Ordering::SeqCst) {
            Err(PortError::new(
                ErrorCategory::TransientInfra,
                "sessions down",
            ))
        } else {
            Ok(())
        }
    }
    pub fn count(&self) -> usize {
        self.entries.lock().unwrap().len()
    }
}

impl SessionStore for FakeSessions {
    fn create(
        &self,
        digest: &str,
        record: &SessionRecord,
        ttl: Duration,
    ) -> BoxFuture<'_, Result<bool, PortError>> {
        let (digest, record) = (digest.to_owned(), record.clone());
        Box::pin(async move {
            self.check()?;
            let mut map = self.entries.lock().unwrap();
            if map.contains_key(&digest) {
                return Ok(false);
            }
            let ends = self.clock.now().as_i64() + i64::try_from(ttl.as_millis()).unwrap();
            map.insert(digest, (record, ends));
            Ok(true)
        })
    }
    fn get(&self, digest: &str) -> BoxFuture<'_, Result<Option<SessionRecord>, PortError>> {
        let digest = digest.to_owned();
        Box::pin(async move {
            self.gets.fetch_add(1, Ordering::SeqCst);
            self.check()?;
            let live = self.ignore_ttl.load(Ordering::SeqCst);
            Ok(self
                .entries
                .lock()
                .unwrap()
                .get(&digest)
                .filter(|(_, ends)| live || *ends > self.clock.now().as_i64())
                .map(|(record, _)| record.clone()))
        })
    }
    fn revoke(&self, digest: &str) -> BoxFuture<'_, Result<(), PortError>> {
        let digest = digest.to_owned();
        Box::pin(async move {
            self.check()?;
            self.entries.lock().unwrap().remove(&digest);
            Ok(())
        })
    }
    fn revoke_workspace(&self, workspace: &WorkspaceId) -> BoxFuture<'_, Result<u64, PortError>> {
        let workspace = workspace.clone();
        Box::pin(async move {
            self.check()?;
            self.revoked_workspaces
                .lock()
                .unwrap()
                .push(workspace.clone());
            let mut map = self.entries.lock().unwrap();
            let before = map.len();
            map.retain(|_, (record, _)| record.workspace != workspace);
            Ok(u64::try_from(before - map.len()).unwrap())
        })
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
                owner_hash: None,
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

/// The count to answer, and the workspaces it was asked about.
pub struct FakeAlerts(
    pub Mutex<Result<u32, ()>>,
    pub Mutex<Vec<kernel::WorkspaceId>>,
);

impl ActiveAlertCount for FakeAlerts {
    fn active_alerts<'a>(
        &'a self,
        workspace: &'a kernel::WorkspaceId,
    ) -> BoxFuture<'a, Result<u32, PortError>> {
        self.1.lock().unwrap().push(workspace.clone());
        let result = *self.0.lock().unwrap();
        Box::pin(async move {
            result.map_err(|()| PortError::new(ErrorCategory::TransientInfra, "alerts down"))
        })
    }
}

/// Records each call as (user, whether the user row still existed), with failure injection.
pub struct FakeEraser {
    db: Database,
    calls: Mutex<Vec<(u64, bool)>>,
    rows: Mutex<u64>,
    fail_next: Mutex<u32>,
    fail_on_call: Mutex<Option<usize>>,
}

impl FakeEraser {
    pub fn new(db: Database) -> Self {
        Self {
            db,
            calls: Mutex::default(),
            rows: Mutex::new(0),
            fail_next: Mutex::new(0),
            fail_on_call: Mutex::new(None),
        }
    }
    pub fn calls(&self) -> Vec<(u64, bool)> {
        self.calls.lock().unwrap().clone()
    }
    pub fn set_rows(&self, rows: u64) {
        *self.rows.lock().unwrap() = rows;
    }
    pub fn fail_next(&self, n: u32) {
        *self.fail_next.lock().unwrap() = n;
    }
    /// Fails the `n`-th call (1-based) only.
    pub fn fail_on_call(&self, n: usize) {
        *self.fail_on_call.lock().unwrap() = Some(n);
    }
}

impl UserDataEraser for FakeEraser {
    fn module(&self) -> &'static str {
        "fake"
    }
    fn erase_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, PortError>> {
        Box::pin(async move {
            let id = i64::try_from(user.get()).unwrap();
            let exists: i64 =
                sqlx::query_scalar("SELECT COUNT(*) FROM accounts_users WHERE discord_user_id = ?")
                    .bind(id)
                    .fetch_one(self.db.pool())
                    .await
                    .unwrap();
            let n = {
                let mut calls = self.calls.lock().unwrap();
                calls.push((user.get(), exists == 1));
                calls.len()
            };
            let mut fail = self.fail_next.lock().unwrap();
            if *fail > 0 || *self.fail_on_call.lock().unwrap() == Some(n) {
                *fail = fail.saturating_sub(1);
                return Err(PortError::new(ErrorCategory::TransientInfra, "eraser down"));
            }
            Ok(*self.rows.lock().unwrap())
        })
    }
}

/// Stands in for the grants module: records what accounts hands over, answers as told.
pub struct FakeGrants {
    db: Database,
    /// `(state, code, session workspace)` of every `complete`.
    pub completes: Mutex<Vec<(String, String, Option<WorkspaceId>)>>,
    pub cancels: Mutex<Vec<String>>,
    pub complete_result: Mutex<Result<kernel::GrantId, kernel::GrantError>>,
    /// `(workspace, character)` of every removal notice.
    pub removed: Mutex<Vec<(WorkspaceId, u64)>>,
    /// `(workspace, whether the workspace row existed at that moment)` of every erase.
    pub erased: Mutex<Vec<(WorkspaceId, bool)>>,
    pub erase_rows: Mutex<u64>,
    pub fail_removal: std::sync::atomic::AtomicBool,
    pub fail_erase: std::sync::atomic::AtomicBool,
    /// The grants each workspace has, as the console lists them.
    pub views: Mutex<HashMap<WorkspaceId, Vec<kernel::GrantView>>>,
    /// The `(workspace, character)` pairs the console knows.
    pub characters: Mutex<std::collections::HashSet<(WorkspaceId, u64)>>,
    pub consents: Mutex<Vec<(WorkspaceId, u64, Vec<String>)>>,
    pub disconnects: Mutex<Vec<(WorkspaceId, kernel::GrantId)>>,
}

impl FakeGrants {
    pub fn new(db: Database) -> Self {
        Self {
            db,
            completes: Mutex::default(),
            cancels: Mutex::default(),
            complete_result: Mutex::new(Ok("0123456789abcdef0123456789abcdef".parse().unwrap())),
            removed: Mutex::default(),
            erased: Mutex::default(),
            erase_rows: Mutex::new(0),
            fail_removal: std::sync::atomic::AtomicBool::new(false),
            fail_erase: std::sync::atomic::AtomicBool::new(false),
            views: Mutex::default(),
            characters: Mutex::default(),
            consents: Mutex::default(),
            disconnects: Mutex::default(),
        }
    }
}

impl kernel::GrantCallback for FakeGrants {
    fn owns_state(&self, state: &str) -> bool {
        state.starts_with("g1.")
    }
    fn complete<'a>(
        &'a self,
        state: &'a str,
        code: &'a str,
        session: Option<&'a WorkspaceId>,
    ) -> BoxFuture<'a, Result<kernel::GrantId, kernel::GrantError>> {
        Box::pin(async move {
            self.completes.lock().unwrap().push((
                state.to_owned(),
                code.to_owned(),
                session.cloned(),
            ));
            self.complete_result.lock().unwrap().clone()
        })
    }
    fn cancel<'a>(&'a self, state: &'a str) -> BoxFuture<'a, ()> {
        Box::pin(async move { self.cancels.lock().unwrap().push(state.to_owned()) })
    }
}

/// The console answers like the real one: only a workspace's own grants and characters exist
/// for it, and only the offered feature is known.
impl kernel::GrantConsole for FakeGrants {
    fn offers(&self) -> Vec<kernel::FeatureOffer> {
        vec![kernel::FeatureOffer {
            id: "assets".to_owned(),
            scopes: vec!["esi-assets.read_assets.v1".to_owned()],
        }]
    }
    fn list<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<kernel::GrantView>, kernel::GrantError>> {
        Box::pin(async move {
            Ok(self
                .views
                .lock()
                .unwrap()
                .get(w)
                .cloned()
                .unwrap_or_default())
        })
    }
    fn start_consent<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
        features: Vec<String>,
    ) -> BoxFuture<'a, Result<Url, kernel::GrantError>> {
        Box::pin(async move {
            if features.is_empty() || features.iter().any(|f| f != "assets") {
                return Err(kernel::GrantError::Rejected(
                    "That permission is not available.",
                ));
            }
            if !self
                .characters
                .lock()
                .unwrap()
                .contains(&(w.clone(), c.get()))
            {
                return Err(kernel::GrantError::NotFound);
            }
            self.consents
                .lock()
                .unwrap()
                .push((w.clone(), c.get(), features));
            Ok(Url::parse("https://login.example.test/authorize?state=g1.x").unwrap())
        })
    }
    fn disconnect<'a>(
        &'a self,
        w: &'a WorkspaceId,
        g: &'a kernel::GrantId,
    ) -> BoxFuture<'a, Result<(), kernel::GrantError>> {
        Box::pin(async move {
            let mut views = self.views.lock().unwrap();
            let own = views.get_mut(w).ok_or(kernel::GrantError::NotFound)?;
            let before = own.len();
            own.retain(|v| &v.grant_id != g);
            if own.len() == before {
                return Err(kernel::GrantError::NotFound);
            }
            self.disconnects
                .lock()
                .unwrap()
                .push((w.clone(), g.clone()));
            Ok(())
        })
    }
}

impl kernel::CharacterRemovalListener for FakeGrants {
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.removed.lock().unwrap().push((w.clone(), c.get()));
            if self.fail_removal.load(Ordering::SeqCst) {
                return Err(PortError::new(ErrorCategory::TransientInfra, "hook down"));
            }
            Ok(())
        })
    }
}

impl kernel::WorkspaceDataEraser for FakeGrants {
    fn module(&self) -> &'static str {
        "fake-grants"
    }
    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            let exists: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM accounts_workspaces WHERE workspace_id = ?",
            )
            .bind(w.as_str())
            .fetch_one(self.db.pool())
            .await
            .unwrap();
            self.erased.lock().unwrap().push((w.clone(), exists == 1));
            if self.fail_erase.load(Ordering::SeqCst) {
                return Err(PortError::new(ErrorCategory::TransientInfra, "erase down"));
            }
            Ok(*self.erase_rows.lock().unwrap())
        })
    }
}

/// A stock console that records what the web layer asked of it.
#[derive(Default)]
pub struct FakeStock {
    pub overviews: Mutex<HashMap<WorkspaceId, kernel::StockOverview>>,
    /// `(workspace, call)` in order, e.g. `add_manual 60003760 34 25`.
    pub calls: Mutex<Vec<(WorkspaceId, String)>>,
    /// Returned (once) by the next mutating call.
    pub next_error: Mutex<Option<kernel::StockError>>,
}

impl FakeStock {
    fn note(&self, w: &WorkspaceId, call: String) -> Result<(), kernel::StockError> {
        self.calls.lock().unwrap().push((w.clone(), call));
        match self.next_error.lock().unwrap().take() {
            Some(error) => Err(error),
            None => Ok(()),
        }
    }

    fn line(location: u64, type_id: u32, quantity: u64, version: u64) -> kernel::ManualLine {
        kernel::ManualLine {
            stock_id: "cccccccccccccccccccccccccccccccc".to_owned(),
            location_id: location,
            location_label: Some("Jita IV - Moon 4".to_owned()),
            type_id: kernel::TypeId::new(type_id),
            type_name: Some("Tritanium".to_owned()),
            quantity,
            author: "web".to_owned(),
            updated_at: UnixMillis(1_765_000_000_000),
            version,
        }
    }
}

impl kernel::StockConsole for FakeStock {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<kernel::StockOverview, kernel::StockError>> {
        Box::pin(async move {
            Ok(self
                .overviews
                .lock()
                .unwrap()
                .get(w)
                .cloned()
                .unwrap_or(kernel::StockOverview {
                    lines: Vec::new(),
                    snapshots: Vec::new(),
                    manual: Vec::new(),
                    floors: Vec::new(),
                    reservations_enabled: true,
                }))
        })
    }
    fn add_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
        type_id: kernel::TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<kernel::ManualLine, kernel::StockError>> {
        Box::pin(async move {
            self.note(
                w,
                format!("add_manual {location_id} {} {quantity}", type_id.get()),
            )?;
            Ok(Self::line(location_id, type_id.get(), quantity, 1))
        })
    }
    fn update_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        stock_id: &'a str,
        quantity: u64,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<kernel::ManualLine, kernel::StockError>> {
        Box::pin(async move {
            self.note(
                w,
                format!("update_manual {stock_id} {quantity} {expected_version}"),
            )?;
            Ok(Self::line(60_003_760, 34, quantity, expected_version + 1))
        })
    }
    fn delete_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        stock_id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), kernel::StockError>> {
        Box::pin(
            async move { self.note(w, format!("delete_manual {stock_id} {expected_version}")) },
        )
    }
    fn set_alias<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
        alias: &'a str,
    ) -> BoxFuture<'a, Result<(), kernel::StockError>> {
        Box::pin(async move { self.note(w, format!("set_alias {location_id} {alias}")) })
    }
    fn clear_alias<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
    ) -> BoxFuture<'a, Result<(), kernel::StockError>> {
        Box::pin(async move { self.note(w, format!("clear_alias {location_id}")) })
    }
    fn set_floor<'a>(
        &'a self,
        w: &'a WorkspaceId,
        type_id: kernel::TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<(), kernel::StockError>> {
        Box::pin(async move { self.note(w, format!("set_floor {} {quantity}", type_id.get())) })
    }
}

pub struct Harness {
    pub stock: Arc<FakeStock>,
    pub grants: Arc<FakeGrants>,
    pub eraser: Arc<FakeEraser>,
    pub svc: Arc<AccountsService>,
    pub store: Arc<SqliteAccountStore>,
    pub one_time: Arc<FakeOneTime>,
    pub sessions: Arc<FakeSessions>,
    pub identity: Arc<FakeIdentity>,
    pub sink: Arc<FakeSink>,
    pub alerts: Arc<FakeAlerts>,
    pub clock: Arc<ManualClock>,
    pub db: Database,
    _dir: TempDir,
}

pub const START_MS: i64 = 10_000_000;
pub const SESSION_TTL: Duration = Duration::from_secs(12 * 3600);

pub async fn harness() -> Harness {
    harness_with_limit(100).await
}

/// An in-memory window counter. Keys carry their window, so expiry is not simulated.
#[derive(Default)]
pub struct FakeCounter {
    pub counts: Mutex<HashMap<String, u64>>,
    pub ttls: Mutex<Vec<Duration>>,
    pub fail: Mutex<bool>,
}

impl kernel::WindowCounter for FakeCounter {
    fn increment(&self, key: &str, ttl: Duration) -> BoxFuture<'_, Result<u64, PortError>> {
        let result = if *self.fail.lock().unwrap() {
            Err(PortError::new(ErrorCategory::TransientInfra, "redis down"))
        } else {
            self.ttls.lock().unwrap().push(ttl);
            let mut counts = self.counts.lock().unwrap();
            let n = counts.entry(key.to_owned()).or_insert(0);
            *n += 1;
            Ok(*n)
        };
        Box::pin(async move { result })
    }
}

pub async fn harness_with_limit(limit: u32) -> Harness {
    harness_configured(limit, |svc| svc).await
}

/// A harness whose service has the grants hooks and callback wired to [`FakeGrants`].
pub async fn harness_with_grants() -> Harness {
    build_harness(100, true, |svc| svc).await
}

/// A harness whose service has [`FakeGrants`] registered as a workspace module (the way
/// inventory is), with the grants hooks also wired when `with_grants` is true.
pub async fn harness_with_workspace_modules(with_grants: bool) -> Harness {
    build_harness_full(100, with_grants, true, false, |svc| svc).await
}

/// A harness whose service serves the stock routes from [`FakeStock`].
pub async fn harness_with_stock() -> Harness {
    build_harness_full(100, false, false, true, |svc| svc).await
}

/// A harness whose service is adjusted before it is shared, for builder options.
pub async fn harness_configured(
    limit: u32,
    configure: impl FnOnce(AccountsService) -> AccountsService,
) -> Harness {
    build_harness(limit, false, configure).await
}

async fn build_harness(
    limit: u32,
    with_grants: bool,
    configure: impl FnOnce(AccountsService) -> AccountsService,
) -> Harness {
    build_harness_full(limit, with_grants, false, false, configure).await
}

async fn build_harness_full(
    limit: u32,
    with_grants: bool,
    workspace_modules: bool,
    stock_routes: bool,
    configure: impl FnOnce(AccountsService) -> AccountsService,
) -> Harness {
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
    let alerts = Arc::new(FakeAlerts(Mutex::new(Ok(0)), Mutex::new(Vec::new())));
    let clock = Arc::new(ManualClock::new(UnixMillis(START_MS)));
    let eraser = Arc::new(FakeEraser::new(db.clone()));
    let sessions = Arc::new(FakeSessions::new(clock.clone()));
    let grants = Arc::new(FakeGrants::new(db.clone()));
    let svc = AccountsService::new(
        store.clone(),
        one_time.clone(),
        sessions.clone(),
        identity.clone(),
        Arc::new(CountingSecrets::default()),
        sink.clone(),
        alerts.clone(),
        vec![eraser.clone() as Arc<dyn UserDataEraser>],
        clock.clone(),
        AccountsConfig {
            state_ttl: Duration::from_secs(600),
            rate_limit_per_minute: limit,
            scopes: Vec::new(),
            session_ttl: SESSION_TTL,
        },
    );
    let svc = if workspace_modules {
        svc.with_workspace_modules(
            vec![grants.clone() as Arc<dyn kernel::CharacterRemovalListener>],
            vec![grants.clone() as Arc<dyn kernel::WorkspaceDataEraser>],
        )
    } else {
        svc
    };
    let stock = Arc::new(FakeStock::default());
    let svc = if stock_routes {
        svc.with_stock(stock.clone())
    } else {
        svc
    };
    let svc = Arc::new(configure(if with_grants {
        svc.with_grants(
            grants.clone(),
            grants.clone(),
            vec![grants.clone() as Arc<dyn kernel::CharacterRemovalListener>],
            vec![grants.clone() as Arc<dyn kernel::WorkspaceDataEraser>],
        )
    } else {
        svc
    }));
    Harness {
        stock,
        grants,
        eraser,
        svc,
        store,
        one_time,
        sessions,
        identity,
        sink,
        alerts,
        clock,
        db,
        _dir: dir,
    }
}
