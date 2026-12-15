#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use common::{client, config, metadata_json, mount_metadata};
use platform_eve::{challenge_for, random_state, Pkce, SsoError};
use wiremock::matchers::{method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

#[test]
fn pkce_challenge_matches_rfc7636_vector() {
    assert_eq!(
        challenge_for("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"),
        "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
    );
}

#[test]
fn verifier_is_43_url_safe_chars_and_unique() {
    use secrecy::ExposeSecret;
    let a = Pkce::generate().unwrap();
    let b = Pkce::generate().unwrap();
    let v = a.verifier.expose_secret();
    assert_eq!(v.len(), 43);
    assert!(v
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'));
    assert_ne!(v, b.verifier.expose_secret());
    assert_eq!(a.challenge, challenge_for(v));
}

#[test]
fn state_has_at_least_128_bits() {
    use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine};
    let s = random_state().unwrap();
    assert!(URL_SAFE_NO_PAD.decode(&s).unwrap().len() >= 16);
    assert_ne!(s, random_state().unwrap());
}

#[tokio::test]
async fn authorize_url_uses_metadata_endpoint_and_required_params() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let (sso, _) = client(&server, &["publicData", "esi-x.read_y.v1"]).await;
    let url = sso.authorize_url("STATE", "CHALLENGE").await.unwrap();
    assert_eq!(url.path(), "/v2/oauth/authorize");
    let q: std::collections::HashMap<_, _> = url.query_pairs().into_owned().collect();
    assert_eq!(q["response_type"], "code");
    assert_eq!(q["client_id"], common::CLIENT_ID);
    assert_eq!(q["redirect_uri"], common::REDIRECT);
    assert_eq!(q["scope"], "publicData esi-x.read_y.v1");
    assert_eq!(q["state"], "STATE");
    assert_eq!(q["code_challenge"], "CHALLENGE");
    assert_eq!(q["code_challenge_method"], "S256");
}

#[tokio::test]
async fn scope_is_omitted_when_empty() {
    let server = MockServer::start().await;
    mount_metadata(&server, metadata_json(&server.uri())).await;
    let (sso, _) = client(&server, &[]).await;
    let url = sso.authorize_url("S", "C").await.unwrap();
    assert!(url.query_pairs().all(|(k, _)| k != "scope"));
}

#[tokio::test]
async fn metadata_is_cached_for_one_hour() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(path("/.well-known/oauth-authorization-server"))
        .respond_with(ResponseTemplate::new(200).set_body_json(metadata_json(&server.uri())))
        .expect(2)
        .mount(&server)
        .await;
    let (sso, clock) = client(&server, &[]).await;
    sso.authorize_url("a", "b").await.unwrap();
    clock.advance(Duration::from_secs(59 * 60));
    sso.authorize_url("a", "b").await.unwrap();
    clock.advance(Duration::from_secs(2 * 60));
    sso.authorize_url("a", "b").await.unwrap();
    server.verify().await;
}

#[tokio::test]
async fn metadata_without_authorize_endpoint_is_rejected() {
    let server = MockServer::start().await;
    let mut body = metadata_json(&server.uri());
    body.as_object_mut()
        .unwrap()
        .remove("authorization_endpoint");
    mount_metadata(&server, body).await;
    let (sso, _) = client(&server, &[]).await;
    assert!(matches!(
        sso.authorize_url("a", "b").await.unwrap_err(),
        SsoError::Metadata(_)
    ));
}

#[tokio::test]
async fn metadata_without_s256_support_is_rejected() {
    let server = MockServer::start().await;
    let mut body = metadata_json(&server.uri());
    body["code_challenge_methods_supported"] = serde_json::json!(["plain"]);
    mount_metadata(&server, body).await;
    let (sso, _) = client(&server, &[]).await;
    assert!(matches!(
        sso.authorize_url("a", "b").await.unwrap_err(),
        SsoError::Metadata(_)
    ));
}

#[tokio::test]
async fn metadata_issuer_mismatch_is_rejected() {
    let server = MockServer::start().await;
    let mut body = metadata_json(&server.uri());
    body["issuer"] = serde_json::json!("https://evil.example");
    mount_metadata(&server, body).await;
    let (sso, _) = client(&server, &[]).await;
    assert!(matches!(
        sso.authorize_url("a", "b").await.unwrap_err(),
        SsoError::Metadata(_)
    ));
}

#[tokio::test]
async fn endpoint_on_another_origin_is_rejected() {
    let server = MockServer::start().await;
    let mut body = metadata_json(&server.uri());
    body["token_endpoint"] = serde_json::json!("https://evil.example/token");
    mount_metadata(&server, body).await;
    let (sso, _) = client(&server, &[]).await;
    assert!(matches!(
        sso.authorize_url("a", "b").await.unwrap_err(),
        SsoError::Metadata(_)
    ));
}

#[tokio::test]
async fn metadata_server_error_is_transient_and_hides_the_body() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .respond_with(ResponseTemplate::new(503).set_body_string("secret-internal-detail"))
        .mount(&server)
        .await;
    let (sso, _) = client(&server, &[]).await;
    let err = sso.authorize_url("a", "b").await.unwrap_err();
    assert_eq!(err.category(), kernel::ErrorCategory::TransientInfra);
    assert!(!format!("{err} {err:?}").contains("secret-internal-detail"));
}

#[tokio::test]
async fn sso_config_debug_hides_secret() {
    let server = MockServer::start().await;
    let cfg = config(&server, &[]);
    assert!(!format!("{cfg:?}").contains(common::CLIENT_SECRET));
}

#[tokio::test]
async fn metadata_that_streams_forever_is_cut_at_the_size_limit() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        let (mut socket, _) = listener.accept().await.unwrap();
        let mut buf = [0u8; 2048];
        let _ = socket.read(&mut buf).await;
        let _ = socket
            .write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
            .await;
        // 4 MiB in 64 KiB chunks, never terminated.
        for _ in 0..64 {
            let chunk = vec![b'x'; 64 * 1024];
            if socket
                .write_all(format!("{:x}\r\n", chunk.len()).as_bytes())
                .await
                .is_err()
                || socket.write_all(&chunk).await.is_err()
                || socket.write_all(b"\r\n").await.is_err()
            {
                return;
            }
        }
        tokio::time::sleep(std::time::Duration::from_secs(30)).await;
    });
    let server_uri = format!("http://{addr}");
    let mut cfg = platform_eve::SsoConfig {
        client_id: "c".into(),
        client_secret: secrecy::SecretString::from("s".to_owned()),
        redirect_uri: url::Url::parse(common::REDIRECT).unwrap(),
        scopes: Vec::new(),
        base_url: url::Url::parse(&server_uri).unwrap(),
        timeout: std::time::Duration::from_secs(10),
        user_agent: "t".into(),
    };
    cfg.timeout = std::time::Duration::from_secs(10);
    let sso = platform_eve::SsoClient::new(cfg, common::clock()).unwrap();
    let started = std::time::Instant::now();
    let err = sso.authorize_url("s", "c").await.unwrap_err();
    assert!(
        matches!(err, platform_eve::SsoError::Metadata(m) if m.contains("too large")),
        "{err:?}"
    );
    assert!(started.elapsed() < std::time::Duration::from_secs(5));
}
