use std::sync::Arc;
use std::time::Duration;

use jsonwebtoken::DecodingKey;
use kernel::{Clock, UnixMillis};
use serde::Deserialize;
use tokio::sync::Mutex;
use url::Url;

use crate::body::{read_limited, BodyError, MAX_BODY};
use crate::SsoError;

/// How long a fetched key set is trusted.
const JWKS_TTL: Duration = Duration::from_secs(5 * 60);
/// An unknown `kid` triggers a refetch at most this often, so forged tokens cannot make us hammer EVE.
const MIN_REFETCH: Duration = Duration::from_secs(30);

#[derive(Debug, Deserialize)]
struct JwkSet {
    keys: Vec<RawKey>,
}

#[derive(Debug, Deserialize)]
struct RawKey {
    kty: String,
    kid: Option<String>,
    alg: Option<String>,
    n: Option<String>,
    e: Option<String>,
}

struct Key {
    kid: String,
    n: String,
    e: String,
}

#[derive(Default)]
struct State {
    keys: Vec<Key>,
    fetched: Option<UnixMillis>,
}

pub(crate) struct JwksCache {
    http: reqwest::Client,
    clock: Arc<dyn Clock>,
    state: Mutex<State>,
}

impl JwksCache {
    pub(crate) fn new(http: reqwest::Client, clock: Arc<dyn Clock>) -> Self {
        Self {
            http,
            clock,
            state: Mutex::new(State::default()),
        }
    }

    /// The verification key for `kid`. Fetches the key set when it is missing or stale, and
    /// refetches once (rate limited) when `kid` is not in a fresh set.
    pub(crate) async fn key_for(&self, jwks_uri: &Url, kid: &str) -> Result<DecodingKey, SsoError> {
        let mut state = self.state.lock().await;
        let now = self.clock.now();
        let age = |fetched: UnixMillis| u64::try_from(now.as_i64() - fetched.as_i64()).unwrap_or(0);
        let ms = |d: Duration| u64::try_from(d.as_millis()).unwrap_or(u64::MAX);
        let must_fetch = match state.fetched {
            None => true,
            Some(f) if age(f) >= ms(JWKS_TTL) => true,
            Some(f) => find(&state.keys, kid).is_none() && age(f) >= ms(MIN_REFETCH),
        };
        if must_fetch {
            state.keys = self.fetch(jwks_uri).await?;
            state.fetched = Some(now);
        }
        let key = find(&state.keys, kid).ok_or(SsoError::InvalidToken("unknown signing key"))?;
        DecodingKey::from_rsa_components(&key.n, &key.e)
            .map_err(|_| SsoError::Jwks("signing key is malformed"))
    }

    async fn fetch(&self, uri: &Url) -> Result<Vec<Key>, SsoError> {
        let response = self
            .http
            .get(uri.clone())
            .send()
            .await
            .map_err(|_| SsoError::Transport("key set request failed"))?;
        let status = response.status();
        if status.is_server_error() || status.as_u16() == 429 {
            return Err(SsoError::Transport("key set endpoint is unavailable"));
        }
        if !status.is_success() {
            return Err(SsoError::Jwks("key set endpoint refused the request"));
        }
        let bytes = read_limited(response, MAX_BODY)
            .await
            .map_err(|e| match e {
                BodyError::TooLarge => SsoError::Jwks("key set is too large"),
                BodyError::CutOff => SsoError::Transport("key set response was cut off"),
            })?;
        let set: JwkSet = serde_json::from_slice(&bytes)
            .map_err(|_| SsoError::Jwks("key set is not valid JSON"))?;
        Ok(set
            .keys
            .into_iter()
            .filter(|k| k.kty == "RSA" && k.alg.as_deref().is_none_or(|a| a == "RS256"))
            .filter_map(|k| {
                Some(Key {
                    kid: k.kid?,
                    n: k.n?,
                    e: k.e?,
                })
            })
            .collect())
    }
}

fn find<'a>(keys: &'a [Key], kid: &str) -> Option<&'a Key> {
    keys.iter().find(|k| k.kid == kid)
}
