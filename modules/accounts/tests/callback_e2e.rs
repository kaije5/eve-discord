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
    NotificationSink, OneTimeStore, PortError,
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
    fn active_alerts(&self, _: DiscordUserId) -> BoxFuture<'_, Result<u32, PortError>> {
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
        },
    ));
    let app = callback_router(service.clone(), "/auth/callback");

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
