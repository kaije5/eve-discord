use std::time::Duration;

use secrecy::SecretString;
use url::Url;

/// Everything the SSO client needs. `Debug` never prints the secret (`SecretString` redacts).
#[derive(Debug, Clone)]
pub struct SsoConfig {
    pub client_id: String,
    pub client_secret: SecretString,
    pub redirect_uri: Url,
    /// Empty means identity only.
    pub scopes: Vec<String>,
    /// The issuer, `https://login.eveonline.com` in production.
    pub base_url: Url,
    pub timeout: Duration,
    pub user_agent: String,
}
