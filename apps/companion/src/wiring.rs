//! Builds the accounts module from configuration and the platform services.

use std::sync::Arc;

use accounts::{
    AccountsConfig, AccountsService, EveIdentityProvider, OsLoginSecrets, SqliteAccountStore,
};
use futures_util::future::BoxFuture;
use kernel::{ActiveAlertCount, Clock, DiscordUserId, NotificationSink, PortError};
use platform_eve::{SsoClient, SsoConfig};
use platform_jobs::{Keys, RedisOneTimeStore, RedisPool};
use platform_storage::Database;
use secrecy::{ExposeSecret, SecretString};
use url::Url;

use crate::config::AppConfig;
use crate::error::RunError;

/// EVE's single sign-on host. Endpoints come from its metadata document.
const EVE_SSO_BASE: &str = "https://login.eveonline.com";

/// Active alerts per user. Always zero until the alert module exists (Phase 5), so `/eve-profile`
/// can already show the field.
pub struct ZeroAlerts;

impl ActiveAlertCount for ZeroAlerts {
    fn active_alerts(&self, _user: DiscordUserId) -> BoxFuture<'_, Result<u32, PortError>> {
        Box::pin(async { Ok(0) })
    }
}

pub fn sso_config(config: &AppConfig) -> Result<SsoConfig, RunError> {
    let base_url =
        Url::parse(EVE_SSO_BASE).map_err(|_| RunError::Task("invalid built-in SSO URL".into()))?;
    Ok(SsoConfig {
        client_id: config.eve.client_id.clone(),
        client_secret: SecretString::from(config.eve.client_secret.expose_secret().to_owned()),
        redirect_uri: config.eve.redirect_uri.clone(),
        scopes: config.eve.scopes.clone(),
        base_url,
        timeout: config.eve.request_timeout,
        user_agent: config.eve.user_agent.clone(),
    })
}

/// The path the OAuth callback is served on: the path of the registered redirect URI.
#[must_use]
pub fn callback_path(config: &AppConfig) -> String {
    config.eve.redirect_uri.path().to_owned()
}

pub fn accounts_service(
    config: &AppConfig,
    db: &Database,
    redis: &RedisPool,
    keys: &Keys,
    sink: Arc<dyn NotificationSink>,
    clock: Arc<dyn Clock>,
) -> Result<Arc<AccountsService>, RunError> {
    let sso = SsoClient::new(sso_config(config)?, clock.clone())?;
    Ok(Arc::new(AccountsService::new(
        Arc::new(SqliteAccountStore::new(db.clone())),
        Arc::new(RedisOneTimeStore::new(redis.clone(), keys.clone())),
        Arc::new(EveIdentityProvider::new(Arc::new(sso))),
        Arc::new(OsLoginSecrets),
        sink,
        Arc::new(ZeroAlerts),
        clock,
        AccountsConfig {
            state_ttl: config.security.oauth_state_ttl,
            rate_limit_per_minute: config.security.command_rate_limit_per_minute,
            scopes: config.eve.scopes.clone(),
        },
    )))
}
