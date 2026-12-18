use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, UnixMillis};
use reqwest::redirect::Policy;
use serde::Deserialize;
use tokio::sync::Mutex;
use url::Url;

use crate::body::{read_limited, BodyError, MAX_BODY};
use crate::{SsoConfig, SsoError};

const METADATA_TTL: Duration = Duration::from_secs(60 * 60);
const WELL_KNOWN: &str = ".well-known/oauth-authorization-server";

#[derive(Debug, Clone, Deserialize)]
struct Raw {
    issuer: String,
    authorization_endpoint: Option<String>,
    token_endpoint: Option<String>,
    jwks_uri: Option<String>,
    revocation_endpoint: Option<String>,
    #[serde(default)]
    code_challenge_methods_supported: Vec<String>,
}

/// The validated endpoints from the SSO metadata document.
#[derive(Debug, Clone)]
pub struct Metadata {
    pub authorization_endpoint: Url,
    pub token_endpoint: Url,
    pub jwks_uri: Url,
    /// Absent when the issuer publishes none; revoking then fails with a metadata error.
    pub revocation_endpoint: Option<Url>,
}

fn origin_of(url: &Url) -> String {
    url.origin().ascii_serialization()
}

fn endpoint(raw: Option<String>, base: &Url) -> Result<Url, SsoError> {
    let url = raw
        .as_deref()
        .and_then(|s| Url::parse(s).ok())
        .ok_or(SsoError::Metadata(
            "a required endpoint is missing or invalid",
        ))?;
    // The client secret goes to the token endpoint, so every endpoint must stay on the issuer's origin.
    if origin_of(&url) != origin_of(base) {
        return Err(SsoError::Metadata("endpoint is not on the issuer's origin"));
    }
    Ok(url)
}

impl Raw {
    fn validate(self, base: &Url) -> Result<Metadata, SsoError> {
        if self.issuer.trim_end_matches('/') != base.as_str().trim_end_matches('/') {
            return Err(SsoError::Metadata(
                "issuer does not match the configured issuer",
            ));
        }
        if !self
            .code_challenge_methods_supported
            .iter()
            .any(|m| m == "S256")
        {
            return Err(SsoError::Metadata("S256 code challenge is not supported"));
        }
        Ok(Metadata {
            authorization_endpoint: endpoint(self.authorization_endpoint, base)?,
            token_endpoint: endpoint(self.token_endpoint, base)?,
            jwks_uri: endpoint(self.jwks_uri, base)?,
            revocation_endpoint: match self.revocation_endpoint {
                Some(raw) => Some(endpoint(Some(raw), base)?),
                None => None,
            },
        })
    }
}

/// Fetches and caches the metadata document for one hour.
pub(crate) struct MetadataCache {
    http: reqwest::Client,
    base: Url,
    clock: Arc<dyn Clock>,
    cached: Mutex<Option<(Metadata, UnixMillis)>>,
}

pub(crate) fn http_client(config: &SsoConfig) -> Result<reqwest::Client, SsoError> {
    reqwest::Client::builder()
        .user_agent(&config.user_agent)
        .timeout(config.timeout)
        // A redirect could carry the Authorization header to another host.
        .redirect(Policy::none())
        .build()
        .map_err(|_| SsoError::Transport("cannot build the HTTP client"))
}

impl MetadataCache {
    pub(crate) fn new(http: reqwest::Client, base: Url, clock: Arc<dyn Clock>) -> Self {
        Self {
            http,
            base,
            clock,
            cached: Mutex::new(None),
        }
    }

    pub(crate) async fn get(&self) -> Result<Metadata, SsoError> {
        let mut cached = self.cached.lock().await;
        let now = self.clock.now();
        if let Some((metadata, fetched)) = cached.as_ref() {
            if now.as_i64() < fetched.plus(METADATA_TTL).as_i64() {
                return Ok(metadata.clone());
            }
        }
        let url = self
            .base
            .join(WELL_KNOWN)
            .map_err(|_| SsoError::Metadata("invalid issuer URL"))?;
        let response = self
            .http
            .get(url)
            .send()
            .await
            .map_err(|_| SsoError::Transport("metadata request failed"))?;
        let status = response.status();
        if status.is_server_error() || status.as_u16() == 429 {
            return Err(SsoError::Transport("metadata endpoint is unavailable"));
        }
        if !status.is_success() {
            return Err(SsoError::Metadata("metadata endpoint refused the request"));
        }
        let bytes = read_limited(response, MAX_BODY)
            .await
            .map_err(|e| match e {
                BodyError::TooLarge => SsoError::Metadata("metadata is too large"),
                BodyError::CutOff => SsoError::Transport("metadata response was cut off"),
            })?;
        let raw: Raw = serde_json::from_slice(&bytes)
            .map_err(|_| SsoError::Metadata("metadata is not valid JSON"))?;
        let metadata = raw.validate(&self.base)?;
        *cached = Some((metadata.clone(), now));
        Ok(metadata)
    }
}
