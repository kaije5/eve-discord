#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Login end to end: real SSO client against a mock EVE, real SQLite, real callback route.

#[path = "../../../crates/platform-eve/tests/common/mod.rs"]
mod eve;

use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use accounts::{
    callback_router, AccountStore, AccountsConfig, AccountsService, EveIdentityProvider,
    OsLoginSecrets, SqliteAccountStore,
};
use axum::body::Body;
use axum::http::{Request, StatusCode};
use futures_util::future::BoxFuture;
use kernel::{
    ActiveAlertCount, DeliveryFailure, DirectMessage, DiscordUserId, EveCharacterId,
    NotificationSink, OneTimeStore, PortError, SessionRecord, SessionStore, WorkspaceId,
};
use platform_storage::{Database, StorageConfig};
use tower::ServiceExt;
use wiremock::MockServer;

#[derive(Default)]
struct Mem(Mutex<HashMap<String, String>>);

impl OneTimeStore for Mem {
    fn put(
        &self,
        key: &str,
        value: &str,
        _ttl: Duration,
    ) -> BoxFuture<'_, Result<bool, PortError>> {
        let (k, v) = (key.to_owned(), value.to_owned());
        Box::pin(async move { Ok(self.0.lock().unwrap().insert(k, v).is_none()) })
    }
    fn take(&self, key: &str) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        let k = key.to_owned();
        Box::pin(async move { Ok(self.0.lock().unwrap().remove(&k)) })
    }
}

/// Sessions without expiry; enough to follow one sign-in through the service.
#[derive(Default)]
struct MemSessions(Mutex<HashMap<String, SessionRecord>>);
impl SessionStore for MemSessions {
    fn create(
        &self,
        digest: &str,
        record: &SessionRecord,
        _ttl: Duration,
    ) -> BoxFuture<'_, Result<bool, PortError>> {
        let (digest, record) = (digest.to_owned(), record.clone());
        Box::pin(async move { Ok(self.0.lock().unwrap().insert(digest, record).is_none()) })
    }
    fn get(&self, digest: &str) -> BoxFuture<'_, Result<Option<SessionRecord>, PortError>> {
        let digest = digest.to_owned();
        Box::pin(async move { Ok(self.0.lock().unwrap().get(&digest).cloned()) })
    }
    fn revoke(&self, digest: &str) -> BoxFuture<'_, Result<(), PortError>> {
        let digest = digest.to_owned();
        Box::pin(async move {
            self.0.lock().unwrap().remove(&digest);
            Ok(())
        })
    }
    fn revoke_workspace(&self, workspace: &WorkspaceId) -> BoxFuture<'_, Result<u64, PortError>> {
        let workspace = workspace.clone();
        Box::pin(async move {
            let mut map = self.0.lock().unwrap();
            let before = map.len();
            map.retain(|_, record| record.workspace != workspace);
            Ok(u64::try_from(before - map.len()).unwrap())
        })
    }
}

struct NoSink;
impl NotificationSink for NoSink {
    fn send_direct(
        &self,
        _: DiscordUserId,
        _: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        Box::pin(async { Ok(()) })
    }
}

struct NoAlerts;
impl ActiveAlertCount for NoAlerts {
    fn active_alerts<'a>(
        &'a self,
        _: &'a kernel::WorkspaceId,
    ) -> BoxFuture<'a, Result<u32, PortError>> {
        Box::pin(async { Ok(0) })
    }
}

#[tokio::test]
async fn login_end_to_end_with_mock_eve_and_real_sqlite() {
    let server = MockServer::start().await;
    eve::mount_metadata(&server, eve::metadata_json(&server.uri())).await;
    let key = eve::TestKey::new("k1");
    eve::mount_jwks(&server, &[&key]).await;
    eve::mount_token(&server, &key.sign(&eve::valid_claims(&server))).await;

    let dir = tempfile::TempDir::new().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("e2e.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let store = Arc::new(SqliteAccountStore::new(db));

    let (sso, clock) = eve::client(&server, &[]).await;
    let service = Arc::new(AccountsService::new(
        store.clone(),
        Arc::new(Mem::default()),
        Arc::new(MemSessions::default()),
        Arc::new(EveIdentityProvider::new(Arc::new(sso))),
        Arc::new(OsLoginSecrets),
        Arc::new(NoSink),
        Arc::new(NoAlerts),
        Vec::new(),
        clock,
        AccountsConfig {
            state_ttl: Duration::from_secs(600),
            rate_limit_per_minute: 30,
            scopes: Vec::new(),
            session_ttl: Duration::from_secs(12 * 3600),
        },
    ));
    let app = callback_router(service.clone(), "/auth/callback", None);

    let url = service.begin_login(DiscordUserId::new(555)).await.unwrap();
    let q: HashMap<_, _> = url.query_pairs().into_owned().collect();
    assert_eq!(q["code_challenge_method"], "S256");
    let uri = format!("/auth/callback?code=authcode&state={}", q["state"]);

    let res = app
        .clone()
        .oneshot(Request::get(&uri).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(res.status(), StatusCode::OK);
    let linked = store.characters(DiscordUserId::new(555)).await.unwrap();
    assert_eq!(linked.len(), 1);
    assert_eq!(linked[0].character_id, EveCharacterId::new(2_112_625_428));
    assert_eq!(linked[0].name, "Test Pilot");

    // The verifier from begin_login reached the token endpoint, and the code was replayed once only.
    let token_calls = eve::requests_to(&server, "/v2/oauth/token").await;
    assert_eq!(token_calls, 1);
    let replay = app
        .oneshot(Request::get(&uri).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(replay.status(), StatusCode::BAD_REQUEST);
    assert_eq!(eve::requests_to(&server, "/v2/oauth/token").await, 1);
}

/// A browser signs in with the real SSO client against a mock EVE: the token's `owner` claim
/// reaches the database, and signing in again with the same owner opens the same workspace.
#[tokio::test]
async fn web_sign_in_end_to_end_records_the_owner_claim_from_the_token() {
    let server = MockServer::start().await;
    eve::mount_metadata(&server, eve::metadata_json(&server.uri())).await;
    let key = eve::TestKey::new("k1");
    eve::mount_jwks(&server, &[&key]).await;
    eve::mount_token(&server, &key.sign(&eve::valid_claims(&server))).await;

    let dir = tempfile::TempDir::new().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("e2e.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let (sso, clock) = eve::client(&server, &[]).await;
    let service = AccountsService::new(
        Arc::new(SqliteAccountStore::new(db.clone())),
        Arc::new(Mem::default()),
        Arc::new(MemSessions::default()),
        Arc::new(EveIdentityProvider::new(Arc::new(sso))),
        Arc::new(OsLoginSecrets),
        Arc::new(NoSink),
        Arc::new(NoAlerts),
        Vec::new(),
        clock,
        AccountsConfig {
            state_ttl: Duration::from_secs(600),
            rate_limit_per_minute: 30,
            scopes: Vec::new(),
            session_ttl: Duration::from_secs(12 * 3600),
        },
    );

    let mut workspaces = Vec::new();
    for _ in 0..2 {
        let start = service.begin_web_login(Some("/app/alerts")).await.unwrap();
        let state = start
            .url
            .query_pairs()
            .find(|(k, _)| k == "state")
            .unwrap()
            .1
            .into_owned();
        let session = service
            .complete_web_login(
                &state,
                "authcode",
                secrecy::ExposeSecret::expose_secret(&start.binding),
            )
            .await
            .unwrap();
        assert_eq!(session.return_to, "/app/alerts");
        let actor = service
            .session_actor(secrecy::ExposeSecret::expose_secret(&session.token))
            .await
            .unwrap();
        assert_eq!(actor, session.workspace);
        workspaces.push(actor);
    }
    assert_eq!(workspaces[0], workspaces[1]);
    let owner: Option<String> =
        sqlx::query_scalar("SELECT owner_hash FROM accounts_characters WHERE character_id = ?")
            .bind(2_112_625_428_i64)
            .fetch_one(db.pool())
            .await
            .unwrap();
    assert_eq!(owner.as_deref(), Some("8PmzCeTKb4VFUDrHLc/AeZXDSWM="));
}
