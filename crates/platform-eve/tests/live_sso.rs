#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Live checks against the real EVE SSO. Opt-in: `LIVE_EVE=1 cargo test -p platform-eve --test live_sso -- --ignored`.
//! Never run in CI. Only public, read-only endpoints are used; no credential is needed.

use std::sync::Arc;
use std::time::Duration;

use kernel::SystemClock;
use platform_eve::{challenge_for, SsoClient, SsoConfig};
use secrecy::SecretString;
use url::Url;

#[tokio::test]
#[ignore = "live: needs LIVE_EVE=1 and network access"]
async fn real_metadata_yields_an_authorize_url_with_pkce_and_no_scope() {
    if std::env::var("LIVE_EVE").as_deref() != Ok("1") {
        eprintln!("LIVE_EVE is not 1; skipping");
        return;
    }
    let config = SsoConfig {
        client_id: "live-check-client".into(),
        client_secret: SecretString::from("unused".to_owned()),
        redirect_uri: Url::parse("https://example.invalid/auth/callback").expect("static url"),
        scopes: Vec::new(),
        base_url: Url::parse("https://login.eveonline.com").expect("static url"),
        timeout: Duration::from_secs(15),
        user_agent: "eve-companion-live-check".into(),
    };
    let client = SsoClient::new(config, Arc::new(SystemClock)).expect("client builds");
    let url = client
        .authorize_url("live-state", &challenge_for("live-verifier"))
        .await
        .expect("real metadata is reachable and parses");
    assert_eq!(url.host_str(), Some("login.eveonline.com"));
    let query: Vec<(String, String)> = url
        .query_pairs()
        .map(|(k, v)| (k.into_owned(), v.into_owned()))
        .collect();
    assert!(query.contains(&("code_challenge_method".into(), "S256".into())));
    assert!(!query.iter().any(|(k, _)| k == "scope"));
}
