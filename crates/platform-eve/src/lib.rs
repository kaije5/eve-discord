//! EVE SSO client: PKCE, metadata, authorization URL, code exchange and token validation.
//! Only this crate talks to `login.eveonline.com`; it never keeps a token.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod config;
mod error;
mod metadata;
mod pkce;

use std::sync::Arc;

use kernel::Clock;
use url::Url;

pub use config::SsoConfig;
pub use error::SsoError;
pub use pkce::{challenge_for, random_state, Pkce};

/// The SSO client. Cheap to share behind an `Arc`.
pub struct SsoClient {
    config: SsoConfig,
    metadata: metadata::MetadataCache,
}

impl SsoClient {
    pub fn new(config: SsoConfig, clock: Arc<dyn Clock>) -> Result<SsoClient, SsoError> {
        let http = metadata::http_client(&config)?;
        let metadata = metadata::MetadataCache::new(http, config.base_url.clone(), clock);
        Ok(SsoClient { config, metadata })
    }

    /// The URL the user opens to log in. Scopes are omitted when none are configured.
    pub async fn authorize_url(&self, state: &str, challenge: &str) -> Result<Url, SsoError> {
        let mut url = self.metadata.get().await?.authorization_endpoint;
        {
            let mut query = url.query_pairs_mut();
            query
                .append_pair("response_type", "code")
                .append_pair("client_id", &self.config.client_id)
                .append_pair("redirect_uri", self.config.redirect_uri.as_str());
            if !self.config.scopes.is_empty() {
                query.append_pair("scope", &self.config.scopes.join(" "));
            }
            query
                .append_pair("state", state)
                .append_pair("code_challenge", challenge)
                .append_pair("code_challenge_method", "S256");
        }
        Ok(url)
    }
}
