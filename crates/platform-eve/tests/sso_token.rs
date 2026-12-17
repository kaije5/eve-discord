#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use base64::{engine::general_purpose::STANDARD, Engine};
use common::*;
use kernel::{ErrorCategory, EveCharacterId};
use platform_eve::SsoError;
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

async fn setup(claims_edit: impl FnOnce(&mut serde_json::Value)) -> (MockServer, TestKey, String) {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let key = TestKey::new("k1");
    mount_jwks(&server, &[&key]).await;
    let mut claims = valid_claims(&server);
    claims_edit(&mut claims);
    let jwt = key.sign(&claims);
    mount_token(&server, &jwt).await;
    (server, key, jwt)
}

async fn exchange(server: &MockServer) -> Result<platform_eve::VerifiedIdentity, SsoError> {
    let (sso, _) = client(server, &[]).await;
    sso.exchange_code("the-auth-code", &verifier()).await
}

fn assert_invalid(result: Result<platform_eve::VerifiedIdentity, SsoError>) {
    assert!(
        matches!(result, Err(SsoError::InvalidToken(_))),
        "expected InvalidToken, got {result:?}"
    );
}

#[tokio::test]
async fn exchange_sends_basic_auth_with_standard_base64_and_verifier() {
    let (server, _k, _jwt) = setup(|_| {}).await;
    exchange(&server).await.unwrap();
    let reqs = server.received_requests().await.unwrap();
    let token_req = reqs
        .iter()
        .find(|r| r.url.path() == "/v2/oauth/token")
        .unwrap();
    let expected = format!(
        "Basic {}",
        STANDARD.encode(format!("{CLIENT_ID}:{CLIENT_SECRET}"))
    );
    assert_eq!(
        token_req
            .headers
            .get("authorization")
            .unwrap()
            .to_str()
            .unwrap(),
        expected
    );
    let body: std::collections::HashMap<String, String> =
        url::form_urlencoded::parse(&token_req.body)
            .into_owned()
            .collect();
    assert_eq!(body["grant_type"], "authorization_code");
    assert_eq!(body["code"], "the-auth-code");
    assert_eq!(body["code_verifier"], "v".repeat(43));
    assert_eq!(body["redirect_uri"], REDIRECT);
}

#[tokio::test]
async fn valid_token_yields_identity() {
    let (server, _k, _j) = setup(|_| {}).await;
    let id = exchange(&server).await.unwrap();
    assert_eq!(id.character_id, EveCharacterId::new(2_112_625_428));
    assert_eq!(id.character_name, "Test Pilot");
    assert!(id.scopes.is_empty());
}

#[tokio::test]
async fn scopes_accept_string_array_or_absent() {
    let (server, _k, _j) = setup(|c| c["scp"] = serde_json::json!("publicData esi-a.b.v1")).await;
    assert_eq!(
        exchange(&server).await.unwrap().scopes,
        vec!["publicData", "esi-a.b.v1"]
    );
    let (server, _k, _j) = setup(|c| c["scp"] = serde_json::json!(["publicData"])).await;
    assert_eq!(exchange(&server).await.unwrap().scopes, vec!["publicData"]);
    let (server, _k, _j) = setup(|c| {
        c.as_object_mut().unwrap().remove("scp");
    })
    .await;
    assert!(exchange(&server).await.unwrap().scopes.is_empty());
}

#[tokio::test]
async fn rejects_audience_without_client_id() {
    let (s, _k, _j) = setup(|c| c["aud"] = serde_json::json!(["someone-else", "EVE Online"])).await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn rejects_audience_without_eve_online() {
    let (s, _k, _j) = setup(|c| c["aud"] = serde_json::json!([CLIENT_ID])).await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn rejects_audience_that_is_a_single_string() {
    let (s, _k, _j) = setup(|c| c["aud"] = serde_json::json!(CLIENT_ID)).await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn rejects_unknown_issuer() {
    let (s, _k, _j) = setup(|c| c["iss"] = serde_json::json!("https://evil.example/")).await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn accepts_all_three_issuer_forms() {
    for form in 0..3 {
        let server = MockServer::start().await;
        mount_metadata(&server, metadata_json(&server.uri())).await;
        let key = TestKey::new("k1");
        mount_jwks(&server, &[&key]).await;
        let origin = server.uri().trim_end_matches('/').to_owned();
        let host = url::Url::parse(&origin)
            .unwrap()
            .host_str()
            .unwrap()
            .to_owned();
        let iss = [host, origin.clone(), format!("{origin}/")][form].clone();
        let mut claims = valid_claims(&server);
        claims["iss"] = serde_json::json!(iss);
        mount_token(&server, &key.sign(&claims)).await;
        exchange(&server)
            .await
            .unwrap_or_else(|e| panic!("issuer {iss} rejected: {e}"));
    }
}

#[tokio::test]
async fn rejects_alg_none() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let key = TestKey::new("k1");
    mount_jwks(&server, &[&key]).await;
    mount_token(
        &server,
        &token_with_alg("none", "k1", &valid_claims(&server), b""),
    )
    .await;
    assert_invalid(exchange(&server).await);
}

#[tokio::test]
async fn rejects_hs256_signed_with_public_key_bytes() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let key = TestKey::new("k1");
    mount_jwks(&server, &[&key]).await;
    let jwt = token_with_alg("HS256", "k1", &valid_claims(&server), &key.public_modulus());
    mount_token(&server, &jwt).await;
    assert_invalid(exchange(&server).await);
}

#[tokio::test]
async fn rejects_expired() {
    let (s, _k, _j) = setup(|c| c["exp"] = serde_json::json!(999)).await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn rejects_missing_exp() {
    let (s, _k, _j) = setup(|c| {
        c.as_object_mut().unwrap().remove("exp");
    })
    .await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn rejects_sub_wrong_shape() {
    for sub in [
        "CHARACTER:EVE:abc",
        "CHARACTER:EVE:",
        "USER:EVE:1",
        "CHARACTER:EVE:0",
        "CHARACTER:EVE:9223372036854775808",
        "CHARACTER:EVE:12 34",
        "CHARACTER:EVE:-5",
        "CHARACTER:EVE:1:2",
    ] {
        let (s, _k, _j) = setup(|c| c["sub"] = serde_json::json!(sub)).await;
        assert_invalid(exchange(&s).await);
    }
}

#[tokio::test]
async fn accepts_the_largest_signed_id() {
    let (s, _k, _j) =
        setup(|c| c["sub"] = serde_json::json!("CHARACTER:EVE:9223372036854775807")).await;
    assert_eq!(
        exchange(&s).await.unwrap().character_id,
        EveCharacterId::new(i64::MAX as u64)
    );
}

#[tokio::test]
async fn rejects_missing_or_oversized_name() {
    let (s, _k, _j) = setup(|c| {
        c.as_object_mut().unwrap().remove("name");
    })
    .await;
    assert_invalid(exchange(&s).await);
    let (s, _k, _j) = setup(|c| c["name"] = serde_json::json!("x".repeat(500))).await;
    assert_invalid(exchange(&s).await);
}

#[tokio::test]
async fn returns_the_owner_claim_that_changes_when_a_character_changes_accounts() {
    let (s, _k, _j) = setup(|_| {}).await;
    assert_eq!(
        exchange(&s).await.unwrap().owner_hash.as_deref(),
        Some("8PmzCeTKb4VFUDrHLc/AeZXDSWM=")
    );
}

#[tokio::test]
async fn a_token_without_an_owner_claim_still_identifies_the_character() {
    let (s, _k, _j) = setup(|c| {
        c.as_object_mut().unwrap().remove("owner");
    })
    .await;
    let identity = exchange(&s).await.unwrap();
    assert_eq!(identity.character_id, EveCharacterId::new(2_112_625_428));
    assert_eq!(identity.owner_hash, None);
}

#[tokio::test]
async fn rejects_an_unacceptable_owner_claim() {
    for owner in [
        serde_json::json!(""),
        serde_json::json!("x".repeat(200)),
        serde_json::json!("bad\nowner"),
        serde_json::json!(7),
    ] {
        let (s, _k, _j) = setup(|c| c["owner"] = owner.clone()).await;
        assert_invalid(exchange(&s).await);
    }
}

#[tokio::test]
async fn rejects_bad_signature() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let real = TestKey::new("k1");
    let forger = TestKey::new("k1");
    mount_jwks(&server, &[&real]).await;
    mount_token(&server, &forger.sign(&valid_claims(&server))).await;
    assert_invalid(exchange(&server).await);
}

#[tokio::test]
async fn rejects_truncated_jwt() {
    let (server, _k, jwt) = setup(|_| {}).await;
    for bad in [
        jwt[..jwt.len() / 2].to_owned(),
        "a.b".into(),
        "not-a-jwt".into(),
        String::new(),
    ] {
        let server2 = MockServer::start().await;
        mount_metadata(&server2, metadata_json(&server2.uri())).await;
        mount_jwks(&server2, &[&TestKey::new("k1")]).await;
        mount_token(&server2, &bad).await;
        assert_invalid(exchange(&server2).await);
    }
    drop(server);
}

#[tokio::test]
async fn unknown_kid_refetches_jwks_once_then_rejects() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let known = TestKey::new("k1");
    mount_jwks(&server, &[&known]).await;
    mount_token(&server, &known.sign(&valid_claims(&server))).await;
    let (sso, clock) = client(&server, &[]).await;
    sso.exchange_code("c", &verifier()).await.unwrap();
    assert_eq!(requests_to(&server, "/oauth/jwks").await, 1);

    // A token signed by a key the JWKS does not list: one refetch, then rejection.
    let stranger = TestKey::new("rotated");
    server.reset().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    mount_jwks(&server, &[&known]).await;
    mount_token(&server, &stranger.sign(&valid_claims(&server))).await;
    clock.advance(Duration::from_secs(31));
    let err = sso.exchange_code("c", &verifier()).await.unwrap_err();
    assert!(matches!(err, SsoError::InvalidToken(_)));
    assert_eq!(requests_to(&server, "/oauth/jwks").await, 1);
}

#[tokio::test]
async fn unknown_kid_hammering_does_not_refetch_every_time() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let known = TestKey::new("k1");
    mount_jwks(&server, &[&known]).await;
    let stranger = TestKey::new("nope");
    mount_token(&server, &stranger.sign(&valid_claims(&server))).await;
    let (sso, _clock) = client(&server, &[]).await;
    for _ in 0..5 {
        assert_invalid(sso.exchange_code("c", &verifier()).await);
    }
    assert_eq!(requests_to(&server, "/oauth/jwks").await, 1);
}

#[tokio::test]
async fn jwks_is_cached_for_five_minutes() {
    let (server, _k, _j) = setup(|_| {}).await;
    let (sso, clock) = client(&server, &[]).await;
    sso.exchange_code("c", &verifier()).await.unwrap();
    clock.advance(Duration::from_secs(4 * 60));
    sso.exchange_code("c", &verifier()).await.unwrap();
    assert_eq!(requests_to(&server, "/oauth/jwks").await, 1);
    clock.advance(Duration::from_secs(2 * 60));
    sso.exchange_code("c", &verifier()).await.unwrap();
    assert_eq!(requests_to(&server, "/oauth/jwks").await, 2);
}

#[tokio::test]
async fn token_endpoint_5xx_is_transient() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .respond_with(ResponseTemplate::new(502).set_body_string("upstream-body-detail"))
        .mount(&server)
        .await;
    let err = exchange(&server).await.unwrap_err();
    assert_eq!(err, SsoError::TokenRejected { status: 502 });
    assert_eq!(err.category(), ErrorCategory::TransientInfra);
    assert!(!format!("{err} {err:?}").contains("upstream-body-detail"));
}

#[tokio::test]
async fn token_endpoint_400_is_token_rejected_and_permanent() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .respond_with(
            ResponseTemplate::new(400).set_body_json(serde_json::json!({"error": "invalid_grant"})),
        )
        .mount(&server)
        .await;
    let err = exchange(&server).await.unwrap_err();
    assert_eq!(err, SsoError::TokenRejected { status: 400 });
    assert_eq!(err.category(), ErrorCategory::Authentication);
}

#[tokio::test]
async fn garbage_body_is_upstream_protocol() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .respond_with(ResponseTemplate::new(200).set_body_string("<html>oops</html>"))
        .mount(&server)
        .await;
    let err = exchange(&server).await.unwrap_err();
    assert!(matches!(err, SsoError::UpstreamProtocol(_)));
    assert_eq!(err.category(), ErrorCategory::UpstreamProtocol);
}

#[tokio::test]
async fn token_redirects_are_not_followed() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .respond_with(
            ResponseTemplate::new(307).insert_header("location", "https://evil.example/steal"),
        )
        .mount(&server)
        .await;
    assert_eq!(
        exchange(&server).await.unwrap_err(),
        SsoError::TokenRejected { status: 307 }
    );
}

#[tokio::test]
async fn errors_and_debug_never_contain_secret_code_or_token() {
    let (server, _k, jwt) = setup(|c| c["aud"] = serde_json::json!(["x"])).await;
    let err = exchange(&server).await.unwrap_err();
    let shown = format!("{err} {err:?}");
    for secret in [
        CLIENT_SECRET,
        "the-auth-code",
        jwt.as_str(),
        "refresh-token-must-never-be-kept",
    ] {
        assert!(!shown.contains(secret));
    }
    let id = setup(|_| {}).await;
    let ok = exchange(&id.0).await.unwrap();
    let shown = format!("{ok:?}");
    assert!(!shown.contains(&id.2) && !shown.contains("refresh-token"));
}

// ---- final review: JWKS failures and slow EVE ----

async fn jwks_failure(template: ResponseTemplate) -> SsoError {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let key = TestKey::new("k1");
    Mock::given(method("GET"))
        .and(path("/oauth/jwks"))
        .respond_with(template)
        .mount(&server)
        .await;
    mount_token(&server, &key.sign(&valid_claims(&server))).await;
    exchange(&server).await.unwrap_err()
}

fn assert_no_upstream_text(err: &SsoError) {
    let shown = format!("{err} {err:?} {}", err.user_message());
    assert!(!shown.contains("SECRET-BODY"), "leaked: {shown}");
}

#[tokio::test]
async fn jwks_5xx_is_transient_without_body_text() {
    let err = jwks_failure(ResponseTemplate::new(503).set_body_string("SECRET-BODY")).await;
    assert!(matches!(err, SsoError::Transport(_)), "{err:?}");
    assert_eq!(err.category(), ErrorCategory::TransientInfra);
    assert_no_upstream_text(&err);
}

#[tokio::test]
async fn jwks_404_is_a_jwks_failure() {
    let err = jwks_failure(ResponseTemplate::new(404).set_body_string("SECRET-BODY")).await;
    assert!(matches!(err, SsoError::Jwks(_)), "{err:?}");
    assert_no_upstream_text(&err);
}

#[tokio::test]
async fn jwks_invalid_json_is_a_jwks_failure_without_body_text() {
    let err =
        jwks_failure(ResponseTemplate::new(200).set_body_string("SECRET-BODY {not json")).await;
    assert!(matches!(err, SsoError::Jwks(_)), "{err:?}");
    assert_no_upstream_text(&err);
}

#[tokio::test]
async fn jwks_oversized_body_is_a_jwks_failure() {
    let big = "x".repeat(2 * 1024 * 1024);
    let err = jwks_failure(ResponseTemplate::new(200).set_body_string(big)).await;
    assert!(matches!(err, SsoError::Jwks(_)), "{err:?}");
}

#[tokio::test]
async fn slow_token_endpoint_times_out_as_transient() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .respond_with(ResponseTemplate::new(200).set_delay(Duration::from_secs(3)))
        .mount(&server)
        .await;
    let mut cfg = config(&server, &[]);
    cfg.timeout = Duration::from_millis(200);
    let dyn_clock: std::sync::Arc<dyn kernel::Clock> = clock();
    let sso = platform_eve::SsoClient::new(cfg, dyn_clock).unwrap();
    let err = sso.exchange_code("c", &verifier()).await.unwrap_err();
    assert!(matches!(err, SsoError::Transport(_)), "{err:?}");
    assert_eq!(err.category(), ErrorCategory::TransientInfra);
}

#[tokio::test]
async fn slow_jwks_endpoint_times_out_as_transient() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let key = TestKey::new("k1");
    Mock::given(method("GET"))
        .and(path("/oauth/jwks"))
        .respond_with(ResponseTemplate::new(200).set_delay(Duration::from_secs(3)))
        .mount(&server)
        .await;
    mount_token(&server, &key.sign(&valid_claims(&server))).await;
    let mut cfg = config(&server, &[]);
    cfg.timeout = Duration::from_millis(200);
    let dyn_clock: std::sync::Arc<dyn kernel::Clock> = clock();
    let sso = platform_eve::SsoClient::new(cfg, dyn_clock).unwrap();
    let err = sso.exchange_code("c", &verifier()).await.unwrap_err();
    assert!(
        matches!(err, SsoError::Jwks(_) | SsoError::Transport(_)),
        "{err:?}"
    );
}
