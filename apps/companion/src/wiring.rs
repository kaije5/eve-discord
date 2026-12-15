//! Builds the accounts module from configuration and the platform services.

use std::sync::Arc;

use accounts::{
    AccountsConfig, AccountsService, EveIdentityProvider, OsLoginSecrets, SqliteAccountStore,
};
use futures_util::future::BoxFuture;
use kernel::{ActiveAlertCount, Clock, DiscordUserId, Job, NotificationSink, PortError};
use market_data::{
    EsiHistorySource, EsiOrdersSource, HistoryCollector, MarketDataModule, MarketSettings,
    OrdersCollector, SdeCatalogSource, SubscriptionService, SyncStaticData,
};
use platform_eve::{EsiClient, EsiConfig, SdeClient, SdeConfig, SsoClient, SsoConfig};
use platform_jobs::{Keys, RedisOneTimeStore, RedisPool};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::Database;
use secrecy::{ExposeSecret, SecretString};
use url::Url;

use crate::config::AppConfig;
use crate::error::RunError;

/// EVE's single sign-on host. Endpoints come from its metadata document.
const EVE_SSO_BASE: &str = "https://login.eveonline.com";

/// CCP's static data export host.
const SDE_BASE: &str = "https://sde.evetech.net";

/// Largest decoded SDE table accepted.
const SDE_MAX_BYTES: u64 = 256 * 1024 * 1024;

/// The schedule key of the periodic catalog refresh.
pub const SDE_SYNC_KEY: &str = "sde-sync";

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

/// The market data module and the service other modules use to subscribe to markets.
pub struct MarketServices {
    pub module: MarketDataModule,
    pub subscriptions: Arc<SubscriptionService>,
}

/// Builds the market data module. `publish_events` stays off until a module consumes
/// `jobs:alerts:evaluate`; otherwise the stream would only grow.
pub fn market_services(
    config: &AppConfig,
    db: &Database,
    clock: Arc<dyn Clock>,
) -> Result<MarketServices, RunError> {
    let market_err = |e: &dyn std::fmt::Display| RunError::Market(e.to_string());
    let esi_base = config.eve.esi_base_url.clone();
    let esi = Arc::new(
        EsiClient::new(
            EsiConfig {
                base_url: esi_base,
                user_agent: config.eve.user_agent.clone(),
                compatibility_date: config.eve.compatibility_date.clone(),
                timeout: config.eve.request_timeout,
                token_reserve: config.market.token_reserve,
                max_body_bytes: 32 * 1024 * 1024,
            },
            clock.clone(),
        )
        .map_err(|e| market_err(&e))?,
    );
    let sde_base = Url::parse(SDE_BASE).map_err(|e| market_err(&e))?;
    let sde = SdeClient::new(SdeConfig {
        base_url: sde_base,
        timeout: config
            .eve
            .request_timeout
            .max(std::time::Duration::from_secs(120)),
        max_bytes: SDE_MAX_BYTES,
        user_agent: config.eve.user_agent.clone(),
    })
    .map_err(|e| market_err(&e))?;
    let importer = Arc::new(market_data::catalog::CatalogImporter::new(
        db.clone(),
        Arc::new(SdeCatalogSource::new(sde)),
        clock.clone(),
    ));
    let periods = config.market.supported_periods_days.clone();
    let orders = Arc::new(OrdersCollector::new(
        db.clone(),
        clock.clone(),
        Arc::new(EsiOrdersSource(esi.clone())),
        false,
    ));
    let history = Arc::new(HistoryCollector::new(
        db.clone(),
        clock.clone(),
        Arc::new(EsiHistorySource(esi)),
        periods,
        false,
    ));
    let subscriptions = Arc::new(SubscriptionService::new(
        db.clone(),
        clock,
        MarketSettings {
            orders_interval: config.market.orders_refresh,
            history_interval: std::time::Duration::from_secs(86_400),
        },
    ));
    Ok(MarketServices {
        module: MarketDataModule::new(importer)
            .with_orders(orders)
            .with_history(history),
        subscriptions,
    })
}

/// Rebuilds the market schedules from the stored subscriptions and makes sure the catalog
/// refresh is scheduled. Safe to run at every start.
pub async fn prepare_market_schedules(
    config: &AppConfig,
    db: &Database,
    clock: &dyn Clock,
    services: &MarketServices,
) -> Result<(), RunError> {
    let report = services
        .subscriptions
        .reconcile()
        .await
        .map_err(|e| RunError::Market(e.to_string()))?;
    tracing::info!(?report, "market schedules reconciled");
    let payload = serde_json::to_value(SyncStaticData::default())
        .map_err(|e| RunError::Market(e.to_string()))?;
    let spec = ScheduleSpec {
        schedule_key: SDE_SYNC_KEY.to_owned(),
        queue: <SyncStaticData as Job>::QUEUE,
        job_type: <SyncStaticData as Job>::JOB_TYPE.to_owned(),
        schema_version: <SyncStaticData as Job>::SCHEMA_VERSION,
        payload,
        interval: Some(config.market.sde_sync_interval),
        first_run_at: clock.now(),
    };
    schedule::upsert(db, &spec, clock.now()).await?;
    Ok(())
}
