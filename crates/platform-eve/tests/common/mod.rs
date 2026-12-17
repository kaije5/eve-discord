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

// ---- token helpers (Task 5) ----

use aws_lc_rs::rsa::{KeyPair, KeySize, PublicKeyComponents};
use aws_lc_rs::signature::{KeyPair as _, RSA_PKCS1_SHA256};
use base64::{engine::general_purpose::URL_SAFE_NO_PAD as B64, Engine};

pub struct TestKey {
    pair: KeyPair,
    pub kid: String,
}

impl TestKey {
    pub fn new(kid: &str) -> Self {
        Self {
            pair: KeyPair::generate(KeySize::Rsa2048).unwrap(),
            kid: kid.into(),
        }
    }

    pub fn jwk(&self) -> serde_json::Value {
        let c: PublicKeyComponents<Vec<u8>> = self.pair.public_key().into();
        serde_json::json!({
            "kty": "RSA", "alg": "RS256", "use": "sig", "kid": self.kid,
            "n": B64.encode(&c.n), "e": B64.encode(&c.e),
        })
    }

    pub fn public_modulus(&self) -> Vec<u8> {
        let c: PublicKeyComponents<Vec<u8>> = self.pair.public_key().into();
        c.n
    }

    /// Signs `header.claims` with RS256 whatever the header says.
    pub fn sign_with_header(
        &self,
        header: &serde_json::Value,
        claims: &serde_json::Value,
    ) -> String {
        let signing_input = format!(
            "{}.{}",
            B64.encode(header.to_string()),
            B64.encode(claims.to_string())
        );
        let mut sig = vec![0u8; self.pair.public_modulus_len()];
        self.pair
            .sign(
                &RSA_PKCS1_SHA256,
                &aws_lc_rs::rand::SystemRandom::new(),
                signing_input.as_bytes(),
                &mut sig,
            )
            .unwrap();
        format!("{signing_input}.{}", B64.encode(sig))
    }

    pub fn sign(&self, claims: &serde_json::Value) -> String {
        self.sign_with_header(
            &serde_json::json!({"alg": "RS256", "typ": "JWT", "kid": self.kid}),
            claims,
        )
    }
}

/// Unsigned-looking and HMAC tokens for algorithm-confusion tests.
pub fn token_with_alg(alg: &str, kid: &str, claims: &serde_json::Value, hmac_key: &[u8]) -> String {
    let header = serde_json::json!({"alg": alg, "typ": "JWT", "kid": kid});
    let input = format!(
        "{}.{}",
        B64.encode(header.to_string()),
        B64.encode(claims.to_string())
    );
    let sig = if alg == "HS256" {
        let key = aws_lc_rs::hmac::Key::new(aws_lc_rs::hmac::HMAC_SHA256, hmac_key);
        B64.encode(aws_lc_rs::hmac::sign(&key, input.as_bytes()).as_ref())
    } else {
        String::new()
    };
    format!("{input}.{sig}")
}

pub fn valid_claims(server: &MockServer) -> serde_json::Value {
    let now_secs = 1_000; // ManualClock starts at 1_000_000 ms
    serde_json::json!({
        "iss": format!("{}/", server.uri().trim_end_matches('/')),
        "aud": [CLIENT_ID, "EVE Online"],
        "sub": "CHARACTER:EVE:2112625428",
        "name": "Test Pilot",
        "owner": "8PmzCeTKb4VFUDrHLc/AeZXDSWM=",
        "scp": [],
        "exp": now_secs + 1200,
        "iat": now_secs,
    })
}

pub async fn mount_jwks(server: &MockServer, keys: &[&TestKey]) {
    let body = serde_json::json!({"keys": keys.iter().map(|k| k.jwk()).collect::<Vec<_>>()});
    Mock::given(method("GET"))
        .and(path("/oauth/jwks"))
        .respond_with(ResponseTemplate::new(200).set_body_json(body))
        .mount(server)
        .await;
}

pub async fn mount_token(server: &MockServer, jwt: &str) {
    Mock::given(method("POST"))
        .and(path("/v2/oauth/token"))
        .respond_with(ResponseTemplate::new(200).set_body_json(serde_json::json!({
            "access_token": jwt,
            "refresh_token": "refresh-token-must-never-be-kept",
            "token_type": "Bearer",
            "expires_in": 1199,
        })))
        .mount(server)
        .await;
}

pub fn verifier() -> secrecy::SecretString {
    secrecy::SecretString::from("v".repeat(43))
}

pub async fn requests_to(server: &MockServer, p: &str) -> usize {
    server
        .received_requests()
        .await
        .unwrap()
        .iter()
        .filter(|r| r.url.path() == p)
        .count()
}
