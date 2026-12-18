#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use common::*;
use kernel::ErrorCategory;
use platform_eve::SsoError;
use secrecy::{ExposeSecret, SecretString};
use wiremock::matchers::{body_string_contains, method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

const SCOPE: &str = "esi-assets.read_assets.v1";

async fn setup() -> (MockServer, TestKey) {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let key = TestKey::new("k1");
    mount_jwks(&server, &[&key]).await;
    (server, key)
}

fn claims(server: &MockServer) -> serde_json::Value {
    let mut c = valid_claims(server);
    c["scp"] = serde_json::json!([SCOPE]);
    c
}

async fn mount_grant_type(server: &MockServer, grant: &str, status: u16, body: serde_json::Value) {
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .and(body_string_contains(format!("grant_type={grant}")))
        .respond_with(ResponseTemplate::new(status).set_body_json(body))
        .mount(server)
        .await;
}

fn token_body(jwt: &str, refresh: Option<&str>) -> serde_json::Value {
    let mut b =
        serde_json::json!({"access_token": jwt, "token_type": "Bearer", "expires_in": 1199});
    if let Some(r) = refresh {
        b["refresh_token"] = serde_json::json!(r);
    }
    b
}

#[tokio::test]
async fn exchange_for_grant_returns_refresh_and_validated_identity() {
    let (server, key) = setup().await;
    let jwt = key.sign(&claims(&server));
    mount_grant_type(
        &server,
        "authorization_code",
        200,
        token_body(&jwt, Some("refresh-1")),
    )
    .await;
    let (sso, _) = client(&server, &[]).await;
    let got = sso
        .exchange_code_for_grant("code", &verifier())
        .await
        .unwrap();
    assert_eq!(got.identity.character_id.get(), 2_112_625_428);
    assert_eq!(got.identity.scopes, vec![SCOPE.to_owned()]);
    assert_eq!(got.refresh_token.expose_secret(), "refresh-1");
    assert_eq!(got.expires_at.as_i64(), 2_200_000);
}

#[tokio::test]
async fn exchange_for_grant_without_refresh_token_is_a_protocol_error() {
    let (server, key) = setup().await;
    let jwt = key.sign(&claims(&server));
    mount_grant_type(&server, "authorization_code", 200, token_body(&jwt, None)).await;
    let (sso, _) = client(&server, &[]).await;
    let err = sso
        .exchange_code_for_grant("code", &verifier())
        .await
        .unwrap_err();
    assert!(matches!(err, SsoError::UpstreamProtocol(_)));
}

#[tokio::test]
async fn plain_exchange_still_never_returns_a_refresh_token() {
    let (server, key) = setup().await;
    let jwt = key.sign(&claims(&server));
    mount_token(&server, &jwt).await;
    let (sso, _) = client(&server, &[]).await;
    // `exchange_code` returns only the identity; the type has no token field.
    let identity: platform_eve::VerifiedIdentity =
        sso.exchange_code("code", &verifier()).await.unwrap();
    assert!(!format!("{identity:?}").contains("refresh-token-must-never-be-kept"));
}

#[tokio::test]
async fn refresh_validates_signature_issuer_audience_and_expiry() {
    let (server, key) = setup().await;
    let other = TestKey::new("k1");
    let mut bad_iss = claims(&server);
    bad_iss["iss"] = serde_json::json!("https://evil.example");
    let mut bad_aud = claims(&server);
    bad_aud["aud"] = serde_json::json!(["someone-else", "EVE Online"]);
    let mut expired = claims(&server);
    expired["exp"] = serde_json::json!(999);
    let cases = [
        key.sign(&bad_iss),
        key.sign(&bad_aud),
        key.sign(&expired),
        other.sign(&claims(&server)),
    ];
    let (sso, _) = client(&server, &[]).await;
    for jwt in cases {
        server.reset().await;
        mount_metadata(&server, metadata_json(&server.uri())).await;
        mount_jwks(&server, &[&key]).await;
        mount_grant_type(&server, "refresh_token", 200, token_body(&jwt, Some("r2"))).await;
        let err = sso
            .refresh(&SecretString::from("r1".to_owned()))
            .await
            .unwrap_err();
        assert!(matches!(err, SsoError::InvalidToken(_)), "{err:?}");
    }
}

#[tokio::test]
async fn refresh_invalid_grant_is_grant_rejected() {
    let (server, _key) = setup().await;
    mount_grant_type(
        &server,
        "refresh_token",
        400,
        serde_json::json!({"error": "invalid_grant", "error_description": "Invalid refresh token"}),
    )
    .await;
    let (sso, _) = client(&server, &[]).await;
    let err = sso
        .refresh(&SecretString::from("r1".to_owned()))
        .await
        .unwrap_err();
    assert_eq!(err, SsoError::GrantRejected);
    assert_eq!(err.category(), ErrorCategory::Authentication);
    assert!(!err.to_string().contains("Invalid refresh token"));
}

#[tokio::test]
async fn refresh_without_rotation_returns_the_same_refresh_token() {
    let (server, key) = setup().await;
    let jwt = key.sign(&claims(&server));
    mount_grant_type(&server, "refresh_token", 200, token_body(&jwt, None)).await;
    let (sso, _) = client(&server, &[]).await;
    let got = sso
        .refresh(&SecretString::from("r1".to_owned()))
        .await
        .unwrap();
    assert_eq!(got.refresh_token.expose_secret(), "r1");
}

#[tokio::test]
async fn refresh_returns_a_rotated_refresh_token() {
    let (server, key) = setup().await;
    let jwt = key.sign(&claims(&server));
    mount_grant_type(&server, "refresh_token", 200, token_body(&jwt, Some("r2"))).await;
    let (sso, _) = client(&server, &[]).await;
    let got = sso
        .refresh(&SecretString::from("r1".to_owned()))
        .await
        .unwrap();
    assert_eq!(got.refresh_token.expose_secret(), "r2");
}

#[tokio::test]
async fn refresh_5xx_is_transient_category() {
    let (server, _key) = setup().await;
    mount_grant_type(&server, "refresh_token", 503, serde_json::json!({})).await;
    let (sso, _) = client(&server, &[]).await;
    let err = sso
        .refresh(&SecretString::from("r1".to_owned()))
        .await
        .unwrap_err();
    assert_eq!(err.category(), ErrorCategory::TransientInfra);
}

#[tokio::test]
async fn revoke_posts_token_and_hint() {
    let (server, _key) = setup().await;
    Mock::given(method("POST"))
        .and(path("/v2/oauth/revoke"))
        .and(body_string_contains("token=r1"))
        .and(body_string_contains("token_type_hint=refresh_token"))
        .respond_with(ResponseTemplate::new(200))
        .expect(1)
        .mount(&server)
        .await;
    let (sso, _) = client(&server, &[]).await;
    sso.revoke(&SecretString::from("r1".to_owned()))
        .await
        .unwrap();
}

#[tokio::test]
async fn revoke_without_endpoint_is_metadata_error() {
    let server = MockServer::start().await;
    let mut meta = metadata_json(&server.uri());
    meta.as_object_mut().unwrap().remove("revocation_endpoint");
    mount_metadata(&server, meta).await;
    let (sso, _) = client(&server, &[]).await;
    let err = sso
        .revoke(&SecretString::from("r1".to_owned()))
        .await
        .unwrap_err();
    assert!(matches!(err, SsoError::Metadata(_)));
}

#[tokio::test]
async fn authorize_url_with_scopes_uses_exactly_the_given_scopes() {
    let (server, _key) = setup().await;
    let (sso, _) = client(&server, &["publicData"]).await;
    let url = sso
        .authorize_url_with_scopes("g1.state", "challenge", &[SCOPE.to_owned()])
        .await
        .unwrap();
    let scope = url
        .query_pairs()
        .find(|(k, _)| k == "scope")
        .unwrap()
        .1
        .into_owned();
    assert_eq!(scope, SCOPE);
    assert!(url
        .query_pairs()
        .any(|(k, v)| k == "state" && v == "g1.state"));
}

#[tokio::test]
async fn grant_tokens_debug_redacts() {
    let (server, key) = setup().await;
    let jwt = key.sign(&claims(&server));
    mount_grant_type(
        &server,
        "authorization_code",
        200,
        token_body(&jwt, Some("refresh-secret-xyz")),
    )
    .await;
    let (sso, _) = client(&server, &[]).await;
    let got = sso
        .exchange_code_for_grant("code", &verifier())
        .await
        .unwrap();
    let shown = format!("{got:?}");
    assert!(!shown.contains("refresh-secret-xyz"));
    assert!(!shown.contains(&jwt));
}
