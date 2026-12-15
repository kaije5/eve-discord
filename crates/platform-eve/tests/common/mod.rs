#![allow(dead_code, clippy::unwrap_used, clippy::expect_used)]
use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, ManualClock, UnixMillis};
use platform_eve::{SsoClient, SsoConfig};
use secrecy::SecretString;
use url::Url;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

pub const CLIENT_ID: &str = "test-client-id";
pub const CLIENT_SECRET: &str = "test-client-secret-value";
pub const REDIRECT: &str = "https://app.example.test/auth/callback";

pub fn metadata_json(base: &str) -> serde_json::Value {
    serde_json::json!({
        "issuer": base,
        "authorization_endpoint": format!("{base}/v2/oauth/authorize"),
        "token_endpoint": format!("{base}/v2/oauth/token"),
        "revocation_endpoint": format!("{base}/v2/oauth/revoke"),
        "jwks_uri": format!("{base}/oauth/jwks"),
        "code_challenge_methods_supported": ["S256"],
    })
}

pub async fn mount_metadata(server: &MockServer, body: serde_json::Value) {
    Mock::given(method("GET"))
        .and(path("/.well-known/oauth-authorization-server"))
        .respond_with(ResponseTemplate::new(200).set_body_json(body))
        .mount(server)
        .await;
}

pub fn config(server: &MockServer, scopes: &[&str]) -> SsoConfig {
    SsoConfig {
        client_id: CLIENT_ID.into(),
        client_secret: SecretString::from(CLIENT_SECRET.to_owned()),
        redirect_uri: Url::parse(REDIRECT).unwrap(),
        scopes: scopes.iter().map(|s| (*s).to_owned()).collect(),
        base_url: Url::parse(&server.uri()).unwrap(),
        timeout: Duration::from_secs(5),
        user_agent: "eve-companion-test/0".into(),
    }
}

pub fn clock() -> Arc<ManualClock> {
    Arc::new(ManualClock::new(UnixMillis(1_000_000)))
}

pub async fn client(server: &MockServer, scopes: &[&str]) -> (SsoClient, Arc<ManualClock>) {
    let clock = clock();
    let dyn_clock: Arc<dyn Clock> = clock.clone();
    (
        SsoClient::new(config(server, scopes), dyn_clock).unwrap(),
        clock,
    )
}
