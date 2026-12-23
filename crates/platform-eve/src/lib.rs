//! EVE SSO client: PKCE, metadata, authorization URL, code exchange and token validation.
//! Only this crate talks to `login.eveonline.com`; it never keeps a token.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod body;
mod config;
mod error;
mod esi;
mod jwks;
mod metadata;
mod pkce;
mod sde;
mod token;

use std::sync::Arc;

use kernel::Clock;
use url::Url;

pub use config::SsoConfig;
pub use error::SsoError;
pub use esi::{
    AssetLocationType, AssetsFetch, BlueprintsFetch, ContractsFetch, EsiAsset, EsiBlueprint,
    EsiClient, EsiConfig, EsiContract, EsiContractItem, EsiError, EsiExtractor, EsiJournalEntry,
    EsiLayout, EsiOrder, EsiOutcome, EsiPin, EsiPlanetSummary, EsiResponse, EsiRoute, EsiStats,
    EsiWalletTransaction, HistoryDay, HistoryResult, JournalFetch, OrderRange, OrdersFetch,
    OrdersResult, Permit, PlanetsFetch, RateBudget, TransactionsFetch,
};
pub use esi::{
    EsiCostIndex, EsiJob, EsiPrice, EsiStanding, JobsFetch, PricesFetch, SkillsFetch,
    StandingsFetch, SystemsFetch,
};
pub use pkce::{challenge_for, random_state, Pkce};
pub use sde::{
    SdeBlueprints, SdeCatalog, SdeClient, SdeConfig, SdeError, SdeRecipe, SdeRegion, SdeRelease,
    SdeStation, SdeType,
};
pub use token::{GrantTokens, VerifiedIdentity};

/// The SSO client. Cheap to share behind an `Arc`.
pub struct SsoClient {
    config: SsoConfig,
    http: reqwest::Client,
    clock: Arc<dyn Clock>,
    metadata: metadata::MetadataCache,
    jwks: jwks::JwksCache,
    /// The `iss` values accepted in tokens: host, origin, and origin with a trailing slash.
    issuer_forms: [String; 3],
}

impl SsoClient {
    pub fn new(config: SsoConfig, clock: Arc<dyn Clock>) -> Result<SsoClient, SsoError> {
        let http = metadata::http_client(&config)?;
        let metadata =
            metadata::MetadataCache::new(http.clone(), config.base_url.clone(), clock.clone());
        let jwks = jwks::JwksCache::new(http.clone(), clock.clone());
        let origin = config.base_url.origin().ascii_serialization();
        let host = config
            .base_url
            .host_str()
            .ok_or(SsoError::Metadata("issuer URL has no host"))?
            .to_owned();
        let issuer_forms = [host, origin.clone(), format!("{origin}/")];
        Ok(SsoClient {
            config,
            http,
            clock,
            metadata,
            jwks,
            issuer_forms,
        })
    }

    /// The URL the user opens to log in. Scopes are omitted when none are configured.
    pub async fn authorize_url(&self, state: &str, challenge: &str) -> Result<Url, SsoError> {
        self.authorize_url_with_scopes(state, challenge, &self.config.scopes)
            .await
    }

    /// The URL that asks for exactly `scopes` (a grant consent); none omits the parameter.
    pub async fn authorize_url_with_scopes(
        &self,
        state: &str,
        challenge: &str,
        scopes: &[String],
    ) -> Result<Url, SsoError> {
        let mut url = self.metadata.get().await?.authorization_endpoint;
        {
            let mut query = url.query_pairs_mut();
            query
                .append_pair("response_type", "code")
                .append_pair("client_id", &self.config.client_id)
                .append_pair("redirect_uri", self.config.redirect_uri.as_str());
            if !scopes.is_empty() {
                query.append_pair("scope", &scopes.join(" "));
            }
            query
                .append_pair("state", state)
                .append_pair("code_challenge", challenge)
                .append_pair("code_challenge_method", "S256");
        }
        Ok(url)
    }
}
