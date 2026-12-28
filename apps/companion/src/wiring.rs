//! Builds the modules from configuration and the platform services.

use std::sync::Arc;

use accounts::{
    AccountCharacters, AccountStore, AccountsConfig, AccountsService, EveIdentityProvider,
    OsLoginSecrets, PgAccountStore,
};
use futures_util::future::BoxFuture;
use kernel::{
    ActiveAlertCount, Clock, ErrorCategory, Job, NotificationSink, PortError, RegionId,
    UserDataEraser, WorkspaceId,
};
use market_alerts::{
    AlertCounter, AlertEraser, AlertPorts, AlertService, AlertSettings, DemandSync, Evaluator,
    MarketAlertsModule,
};
use market_data::catalog::CatalogSearch;
use market_data::{
    DemandPort, EsiHistorySource, EsiOrdersSource, HistoryCollector, MarketDataModule,
    MarketReader, MarketSettings, OrdersCollector, SdeCatalogSource, SubscriptionService,
    SyncStaticData,
};
use platform_eve::{EsiClient, EsiConfig, SdeClient, SdeConfig, SsoClient, SsoConfig};
use platform_jobs::{Keys, RedisOneTimeStore, RedisPool, RedisSessionStore, RedisWindowCounter};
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

/// The grants module and what the metrics scrape reads from it. Built only when grants are
/// enabled; with grants off nothing of it exists (no routes, no jobs, no key use).
pub struct GrantServices {
    pub service: Arc<grants::GrantsService>,
    pub module: grants::GrantsModule,
    pub rotation: Arc<grants::KeyRotation>,
    pub store: Arc<grants::PgGrantStore>,
    pub stats: Arc<grants::GrantStats>,
}

/// Builds the grants module when `GRANTS__ENABLED` is true. Fails when a stored credential was
/// sealed with a key this process does not have.
pub async fn grant_services(
    config: &AppConfig,
    db: &Database,
    redis: &RedisPool,
    keys: &Keys,
    clock: Arc<dyn Clock>,
    registry: grants::FeatureRegistry,
) -> Result<Option<GrantServices>, RunError> {
    if !config.grants.enabled {
        return Ok(None);
    }
    let store = Arc::new(grants::PgGrantStore::new(db.clone()));
    let ring = Arc::new(grants::KeyRing::new(
        *config.security.encryption_key.expose(),
        config
            .security
            .previous_encryption_key
            .as_ref()
            .map(|k| *k.expose()),
    ));
    let registry = Arc::new(registry);
    let sso = Arc::new(SsoClient::new(sso_config(config)?, clock.clone())?);
    let source = Arc::new(grants::EveTokenSource::new(sso));
    let stats = Arc::new(grants::GrantStats::default());
    let tokens = Arc::new(
        grants::TokenService::new(grants::TokenDeps {
            store: store.clone(),
            keys: ring.clone(),
            tokens: source.clone(),
            leases: Arc::new(grants::RedisCharacterLeases::new(
                redis.clone(),
                keys.clone(),
            )),
            registry: registry.clone(),
            clock: clock.clone(),
        })
        .with_stats(stats.clone()),
    );
    let service = Arc::new(
        grants::GrantsService::new(grants::GrantsDeps {
            store: store.clone(),
            registry: registry.clone(),
            tokens: source,
            characters: Arc::new(AccountCharacters::new(Arc::new(PgAccountStore::new(
                db.clone(),
            )))),
            one_time: Arc::new(RedisOneTimeStore::new(redis.clone(), keys.clone())),
            keys: ring.clone(),
            clock: clock.clone(),
            secrets: Arc::new(grants::OsConsentSecrets),
            state_ttl: config.security.oauth_state_ttl,
        })
        .with_stats(stats.clone()),
    );
    let runner = Arc::new(
        grants::SyncRunner::new(grants::RunnerDeps {
            store: store.clone(),
            registry,
            tokens,
            clock: clock.clone(),
        })
        .with_stats(stats.clone()),
    );
    let rotation = Arc::new(grants::KeyRotation::new(store.clone(), ring, clock.clone()));
    service
        .verify_keys()
        .await
        .map_err(|e| RunError::Task(e.to_string()))?;
    schedule::upsert(db, &grants::rotation_schedule(clock.now()), clock.now()).await?;
    let module = grants::GrantsModule::new(runner)
        .with_rotation(rotation.clone())
        .with_purge_sweep(service.clone());
    Ok(Some(GrantServices {
        service,
        module,
        rotation,
        store,
        stats,
    }))
}

/// The alert count of a workspace. Market alerts are still keyed by Discord user, so the count is
/// that of the Discord user attached to the workspace; a workspace without Discord has none.
/// Rekeying the alerts themselves waits for the phase in which the web creates alerts (ADR 0028).
pub struct WorkspaceAlertCount {
    accounts: Arc<dyn AccountStore>,
    alerts: AlertCounter,
}

impl WorkspaceAlertCount {
    #[must_use]
    pub fn new(accounts: Arc<dyn AccountStore>, alerts: AlertCounter) -> Self {
        Self { accounts, alerts }
    }
}

impl ActiveAlertCount for WorkspaceAlertCount {
    fn active_alerts<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<u32, PortError>> {
        Box::pin(async move {
            let record = self
                .accounts
                .workspace(workspace)
                .await
                .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))?;
            match record.and_then(|r| r.discord_user) {
                Some(user) => self.alerts.active_for_user(user).await,
                None => Ok(0),
            }
        })
    }
}

pub fn accounts_service(
    config: &AppConfig,
    db: &Database,
    redis: &RedisPool,
    keys: &Keys,
    market: &MarketServices,
    sink: Arc<dyn NotificationSink>,
    clock: Arc<dyn Clock>,
) -> Result<AccountsService, RunError> {
    // The count needs only the database, so accounts can be built before the alert service,
    // which uses accounts for consent and the command limit.
    let alerts: Arc<dyn ActiveAlertCount> = Arc::new(WorkspaceAlertCount::new(
        Arc::new(PgAccountStore::new(db.clone())),
        AlertCounter(db.clone()),
    ));
    // Every module that stores per-user data registers its eraser here (ADR 0025).
    let erasers: Vec<Arc<dyn UserDataEraser>> = vec![Arc::new(AlertEraser::new(
        db.clone(),
        Arc::new(DemandPort(market.subscriptions.clone())),
        clock.clone(),
    ))];
    let sso = SsoClient::new(sso_config(config)?, clock.clone())?;
    let service = AccountsService::new(
        Arc::new(PgAccountStore::new(db.clone())),
        Arc::new(RedisOneTimeStore::new(redis.clone(), keys.clone())),
        Arc::new(RedisSessionStore::new(redis.clone(), keys.clone())),
        Arc::new(EveIdentityProvider::new(Arc::new(sso))),
        Arc::new(OsLoginSecrets),
        sink,
        alerts,
        erasers,
        clock,
        AccountsConfig {
            state_ttl: config.security.oauth_state_ttl,
            rate_limit_per_minute: config.security.command_rate_limit_per_minute,
            scopes: config.eve.scopes.clone(),
            session_ttl: config.web.session_ttl,
        },
    );
    // The per-address limit exists with the web routes it protects.
    let service = if config.web.enabled {
        service.with_sign_in_limit(
            Arc::new(RedisWindowCounter::new(redis.clone(), keys.clone())),
            config.web.sign_in_per_address_per_minute,
        )
    } else {
        service
    };
    Ok(service)
}

/// Connects the accounts service to the grants module when it exists: the consent callback,
/// the character removal hooks and the workspace eraser. Without grants none of it is set.
#[must_use]
pub fn attach_grants(
    service: AccountsService,
    grants: Option<&GrantServices>,
) -> Arc<AccountsService> {
    Arc::new(match grants {
        Some(g) => service.with_grants(
            g.service.clone(),
            g.service.clone(),
            vec![g.service.clone()],
            vec![g.service.clone()],
        ),
        None => service,
    })
}

/// The inventory module (P03): stock, reservations, the asset sync source and its deletion
/// hooks. Built only when inventory is enabled.
pub struct InventoryServices {
    pub store: inventory::InventoryStore,
    pub console: Arc<inventory::StockService>,
    pub reservations: Arc<inventory::ReservationService>,
    /// Registered with the grants runner when grants are on.
    pub source: Arc<inventory::AssetsSource>,
}

#[must_use]
pub fn inventory_services(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    clock: Arc<dyn Clock>,
) -> Option<InventoryServices> {
    if !config.inventory.enabled {
        return None;
    }
    let store = inventory::InventoryStore::new(db.clone());
    Some(InventoryServices {
        console: Arc::new(inventory::StockService::new(
            store.clone(),
            market.catalog.clone(),
            market.catalog.clone(),
            clock.clone(),
            config.inventory.reservations_enabled,
        )),
        reservations: Arc::new(inventory::ReservationService::new(
            store.clone(),
            clock.clone(),
            config.inventory.reservations_enabled,
        )),
        source: Arc::new(inventory::AssetsSource::new(
            Arc::new(inventory::EsiAssetsApi::new(market.esi.clone())),
            store.clone(),
            clock,
            market.catalog.clone(),
        )),
        store,
    })
}

/// Connects the accounts service to inventory. The deletion hooks are always set, even with
/// inventory switched off: stock saved earlier must still go when a workspace is deleted or a
/// character leaves it. The stock routes are set only when inventory is on.
#[must_use]
pub fn attach_inventory(
    service: AccountsService,
    db: &Database,
    inventory: Option<&InventoryServices>,
) -> AccountsService {
    let eraser = Arc::new(inventory::InventoryEraser::new(
        inventory::InventoryStore::new(db.clone()),
    ));
    let service = service.with_workspace_modules(vec![eraser.clone()], vec![eraser]);
    match inventory {
        Some(i) => service.with_stock(i.console.clone()),
        None => service,
    }
}

/// The contracts module (P04): obligations, the contracts sync source, reminders and the
/// deletion hooks. Built even when the module is switched off, because the hooks and the
/// reminder handler must exist for data and schedules left from an earlier run.
pub struct ContractsServices {
    pub console: Arc<contracts::ObligationsService>,
    pub source: Arc<contracts::ContractsSource>,
    pub demand: Arc<contracts::DemandPublisher>,
    pub eraser: Arc<contracts::ContractsEraser>,
}

pub fn contracts_services(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    inventory: Option<&InventoryServices>,
    clock: Arc<dyn Clock>,
) -> ContractsServices {
    let store = contracts::PgContractsStore::new(db.clone());
    let demand: Arc<dyn kernel::MarketDemand> = Arc::new(DemandPort(market.subscriptions.clone()));
    let publisher = Arc::new(contracts::DemandPublisher::new(
        store.clone(),
        demand.clone(),
        market.catalog.clone(),
        clock.clone(),
    ));
    let console = Arc::new(contracts::ObligationsService::new(
        contracts::ObligationsDeps {
            store: store.clone(),
            clock: clock.clone(),
            depth: market.reader.clone(),
            assets: inventory
                .map(|i| Arc::new(i.store.clone()) as Arc<dyn kernel::AssetObservations>),
            demand: demand.clone(),
            catalog: market.catalog.clone(),
            stock: inventory
                .map(|i| i.reservations.clone() as Arc<dyn kernel::InventoryReservations>),
            imports_enabled: config.contracts.imports_enabled,
            reminders_enabled: config.contracts.reminders_enabled,
        },
    ));
    let source = Arc::new(
        contracts::ContractsSource::new(
            Arc::new(contracts::EsiContractsApi::new(market.esi.clone())),
            store.clone(),
            clock.clone(),
        )
        .with_demand(publisher.clone()),
    );
    let eraser = Arc::new(contracts::ContractsEraser::new(
        store.clone(),
        demand,
        market.catalog.clone(),
        clock.clone(),
    ));
    ContractsServices {
        console,
        source,
        demand: publisher,
        eraser,
    }
}

/// The reminder runner. Built even when the module is off: the job handler must exist for a
/// schedule left from an earlier run, and a switched-off runner does nothing.
pub fn contracts_reminders(
    config: &AppConfig,
    db: &Database,
    accounts: &Arc<AccountsService>,
    sink: Arc<dyn NotificationSink>,
    clock: Arc<dyn Clock>,
) -> Arc<contracts::ReminderRunner> {
    Arc::new(contracts::ReminderRunner::new(
        contracts::PgContractsStore::new(db.clone()),
        clock,
        sink,
        accounts.clone(),
        Arc::new(AccountCharacters::new(Arc::new(PgAccountStore::new(
            db.clone(),
        )))),
        config.contracts.enabled && config.contracts.reminders_enabled,
    ))
}

/// Connects the accounts service to contracts: the deletion hooks always, the routes only when
/// the module is on.
#[must_use]
pub fn attach_contracts(
    service: AccountsService,
    contracts: &ContractsServices,
    enabled: bool,
) -> AccountsService {
    let service = service.also_workspace_modules(
        vec![contracts.eraser.clone()],
        vec![contracts.eraser.clone()],
    );
    if enabled {
        service.with_obligations(contracts.console.clone())
    } else {
        service
    }
}

/// The finance module (P09): the finance console, the wallet sync source and the deletion
/// hooks. Built even when the module is switched off, because the hooks must exist for records
/// left from an earlier run.
pub struct FinanceServices {
    pub console: Arc<finance::FinanceService>,
    pub source: Arc<finance::WalletSource>,
    pub eraser: Arc<finance::FinanceEraser>,
}

#[must_use]
pub fn finance_services(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    clock: Arc<dyn Clock>,
) -> FinanceServices {
    let store = finance::PgFinanceStore::new(db.clone());
    FinanceServices {
        console: Arc::new(finance::FinanceService::new(
            store.clone(),
            clock.clone(),
            config.finance.imports_enabled,
        )),
        source: Arc::new(finance::WalletSource::new(
            Arc::new(finance::EsiWalletApi::new(market.esi.clone())),
            store.clone(),
            clock,
        )),
        eraser: Arc::new(finance::FinanceEraser::new(store)),
    }
}

/// Offers the wallet permission to players only when the module and its imports are on;
/// otherwise the source stays registered for cleanup alone, so disconnecting a grant saved
/// earlier still purges what it imported.
#[must_use]
pub fn register_finance(
    registry: grants::FeatureRegistry,
    finance: &FinanceServices,
    config: &AppConfig,
) -> grants::FeatureRegistry {
    if config.finance.enabled && config.finance.imports_enabled {
        registry.with_source(finance.source.clone())
    } else {
        registry.with_cleanup_only(finance.source.clone())
    }
}

/// Connects the accounts service to finance: the deletion hooks always, the routes only when
/// the module is on.
#[must_use]
pub fn attach_finance(
    service: AccountsService,
    finance: &FinanceServices,
    enabled: bool,
) -> AccountsService {
    let service =
        service.also_workspace_modules(vec![finance.eraser.clone()], vec![finance.eraser.clone()]);
    if enabled {
        service.with_finance(finance.console.clone())
    } else {
        service
    }
}

/// The logistics module (P05): trips, custody and their Discord buttons. Built only when
/// logistics is enabled.
pub struct LogisticsServices {
    pub console: Arc<logistics::TripService>,
}

/// Builds the trip service over inventory's reservations and stock and market's catalog.
#[must_use]
pub fn logistics_services(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    inventory: Option<&InventoryServices>,
    clock: Arc<dyn Clock>,
) -> Option<LogisticsServices> {
    if !config.logistics.enabled {
        return None;
    }
    // Configuration guarantees inventory is on whenever logistics is; staying off is safer than
    // building trips that cannot reserve stock.
    let inventory = inventory?;
    let service = logistics::TripService::new(
        logistics::TripStore::new(db.clone()),
        inventory.reservations.clone(),
        market.catalog.clone(),
        market.catalog.clone(),
        inventory.console.clone(),
        clock,
        logistics::TripSettings {
            exit_stale_after: config.logistics.exit_stale_after,
            dispatch_enabled: config.logistics.dispatch_enabled,
        },
    )
    .with_discord(Arc::new(PgAccountStore::new(db.clone())));
    Some(LogisticsServices {
        console: Arc::new(service),
    })
}

/// Connects the accounts service to logistics. The deletion hooks are always set, even with
/// logistics switched off: trips saved earlier must still go when a workspace is deleted, and
/// uncollected lines of a removed character must still be dropped. The routes are set only when
/// logistics is on.
#[must_use]
pub fn attach_logistics(
    service: AccountsService,
    db: &Database,
    logistics: Option<&LogisticsServices>,
) -> AccountsService {
    let eraser = Arc::new(logistics::TripEraser::new(logistics::TripStore::new(
        db.clone(),
    )));
    let service = service.also_workspace_modules(vec![eraser.clone()], vec![eraser]);
    match logistics {
        Some(l) => service.with_trips(l.console.clone()),
        None => service,
    }
}

/// The industry module (P07): manufacturing plans. Built only when industry is enabled.
pub struct IndustryServices {
    pub console: Arc<industry::IndustryService>,
}

/// Builds the industry service over inventory's reservations.
#[must_use]
pub fn industry_services(
    config: &AppConfig,
    db: &Database,
    inventory: Option<&InventoryServices>,
    clock: Arc<dyn Clock>,
) -> Option<IndustryServices> {
    if !config.industry.enabled {
        return None;
    }
    // Configuration guarantees inventory is on whenever industry is; staying off is safer than
    // building plans that cannot reserve stock.
    let inventory = inventory?;
    Some(IndustryServices {
        console: Arc::new(industry::IndustryService::new(
            industry::IndustryStore::new(db.clone()),
            inventory.reservations.clone(),
            clock,
            industry::IndustrySettings {
                plans_enabled: config.industry.plans_enabled,
            },
        )),
    })
}

/// Connects the accounts service to industry. The deletion hooks are always set, even with
/// industry switched off: plans saved earlier must still go when a workspace is deleted.
#[must_use]
pub fn attach_industry(service: AccountsService, db: &Database) -> AccountsService {
    let eraser = Arc::new(industry::IndustryEraser::new(industry::IndustryStore::new(
        db.clone(),
    )));
    service.also_workspace_modules(vec![eraser.clone()], vec![eraser])
}

/// The L01 data feeds (ADR 0038): the two sync sources and the two reference-data runners. The
/// sources are built even when switched off, because a grant disconnect must still purge what an
/// earlier run stored.
pub struct IndustryFeeds {
    pub industry_source: Arc<industry::IndustrySource>,
    pub skills_source: Arc<industry::SkillsSource>,
    pub recipes: Option<Arc<industry::RecipeSync>>,
    pub costs: Option<Arc<industry::CostRefresh>>,
}

/// Builds the L01 feeds over the shared ESI client.
pub fn industry_feeds(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    clock: Arc<dyn Clock>,
) -> Result<IndustryFeeds, RunError> {
    let market_err = |e: &dyn std::fmt::Display| RunError::Market(e.to_string());
    let store = industry::IndustryStore::new(db.clone());
    let recipes = if config.industry.enabled && config.industry.sde_recipes_enabled {
        let client = SdeClient::new(SdeConfig {
            base_url: Url::parse(SDE_BASE).map_err(|e| market_err(&e))?,
            timeout: config
                .eve
                .request_timeout
                .max(std::time::Duration::from_secs(120)),
            max_bytes: SDE_MAX_BYTES,
            user_agent: config.eve.user_agent.clone(),
        })
        .map_err(|e| market_err(&e))?;
        Some(Arc::new(industry::RecipeSync::new(
            Arc::new(industry::SdeRecipeFeed::new(client)),
            store.clone(),
            clock.clone(),
        )))
    } else {
        None
    };
    let costs = (config.industry.enabled && config.industry.cost_data_enabled).then(|| {
        Arc::new(industry::CostRefresh::new(
            Arc::new(industry::EsiCostFeed::new(market.esi.clone())),
            store.clone(),
            clock.clone(),
        ))
    });
    Ok(IndustryFeeds {
        industry_source: Arc::new(industry::IndustrySource::new(
            Arc::new(industry::EsiIndustryApi::new(market.esi.clone())),
            store.clone(),
            clock.clone(),
        )),
        skills_source: Arc::new(industry::SkillsSource::new(
            Arc::new(industry::EsiSkillsApi::new(market.esi.clone())),
            store,
            clock,
        )),
        recipes,
        costs,
    })
}

/// Registers the L01 sync sources: with their feature when it is switched on, cleanup-only
/// otherwise (the finance pattern).
#[must_use]
pub fn register_industry_feeds(
    registry: grants::FeatureRegistry,
    feeds: &IndustryFeeds,
    config: &AppConfig,
) -> grants::FeatureRegistry {
    let on = config.industry.enabled;
    let registry = if on && config.industry.esi_sync_enabled {
        registry.with_source(feeds.industry_source.clone())
    } else {
        registry.with_cleanup_only(feeds.industry_source.clone())
    };
    if on && config.industry.skills_enabled {
        registry.with_source(feeds.skills_source.clone())
    } else {
        registry.with_cleanup_only(feeds.skills_source.clone())
    }
}

/// The L01 fill service (prefill, adopt, reconcile). It has no route or command yet (L02 adds the
/// pages); built so the port exists for them. `None` unless industry is on.
#[must_use]
pub fn industry_fill_service(
    config: &AppConfig,
    db: &Database,
    industry: Option<&IndustryServices>,
    clock: Arc<dyn Clock>,
) -> Option<Arc<industry::IndustryFillService>> {
    let industry = industry?;
    Some(Arc::new(industry::IndustryFillService::new(
        industry::IndustryStore::new(db.clone()),
        industry.console.clone(),
        clock,
        industry::FillSettings {
            formula_checked_version: config.industry.formula_checked_version.clone(),
        },
    )))
}

/// The colonies module (P06): colony layouts, forecasts, pickups, the colonies sync source and
/// the deletion hooks. Built even when the module is switched off, because the hooks and the
/// source's cleanup must exist for data left from an earlier run.
pub struct ColoniesServices {
    pub service: Arc<colonies::ColoniesService>,
    pub source: Arc<colonies::ColoniesSource>,
    pub eraser: Arc<colonies::ColoniesEraser>,
}

/// Builds the colonies services. With the module on, an unreadable or invalid recipe file stops
/// start-up: forecasting from half-read data would be worse than not starting.
pub fn colonies_services(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    clock: Arc<dyn Clock>,
) -> Result<ColoniesServices, RunError> {
    let book = match (&config.colonies.schematics_file, config.colonies.enabled) {
        (Some(path), true) => {
            let text = std::fs::read_to_string(path)
                .map_err(|e| RunError::Colonies(format!("cannot read the schematics file: {e}")))?;
            colonies::SchematicBook::from_json(&text)
                .map_err(|e| RunError::Colonies(e.to_string()))?
        }
        _ => colonies::SchematicBook::default(),
    };
    let store = colonies::ColoniesStore::new(db.clone());
    Ok(ColoniesServices {
        service: Arc::new(colonies::ColoniesService::new(
            store.clone(),
            Arc::new(book),
            clock.clone(),
            config.colonies.enabled,
            config.colonies.stale_after,
        )),
        source: Arc::new(colonies::ColoniesSource::new(
            Arc::new(colonies::EsiColoniesApi::new(market.esi.clone())),
            store.clone(),
            clock,
        )),
        eraser: Arc::new(colonies::ColoniesEraser::new(store)),
    })
}

/// Connects the accounts service to colonies: the deletion hooks always, so colony data saved
/// earlier still goes when a workspace is deleted or a character leaves it.
#[must_use]
pub fn attach_colonies(service: AccountsService, colonies: &ColoniesServices) -> AccountsService {
    service.also_workspace_modules(vec![colonies.eraser.clone()], vec![colonies.eraser.clone()])
}

/// The extractor reminder runner. Built even when the module is off: the job handler must exist
/// for a schedule left from an earlier run, and a switched-off runner does nothing.
pub fn colonies_reminders(
    config: &AppConfig,
    db: &Database,
    accounts: &Arc<AccountsService>,
    sink: Arc<dyn NotificationSink>,
    clock: Arc<dyn Clock>,
) -> Arc<colonies::ReminderRunner> {
    Arc::new(colonies::ReminderRunner::new(
        colonies::ColoniesStore::new(db.clone()),
        clock,
        sink,
        accounts.clone(),
        Arc::new(AccountCharacters::new(Arc::new(PgAccountStore::new(
            db.clone(),
        )))),
        config.colonies.enabled && config.colonies.reminders_enabled,
    ))
}

/// The planning module (P08): goals, pickup and shopping suggestions. Built only when planning
/// is enabled and the modules it reads are built.
pub struct PlanningServices {
    pub console: Arc<planning::PlanningService>,
}

/// Builds the planner over inventory's availability, colonies' forecasts and pickups, the
/// industry console and, when logistics is on, delivered trip lines. Configuration guarantees
/// industry and colonies are on whenever planning is; staying off is safer than planning
/// without them.
#[must_use]
pub fn planning_services(
    config: &AppConfig,
    db: &Database,
    inventory: Option<&InventoryServices>,
    industry: Option<&IndustryServices>,
    colonies: &ColoniesServices,
    logistics: Option<&LogisticsServices>,
    clock: Arc<dyn Clock>,
) -> Option<PlanningServices> {
    if !config.planning.enabled {
        return None;
    }
    let inventory = inventory?;
    let industry = industry?;
    let trips: Arc<dyn kernel::TripDeliveries> = match logistics {
        Some(l) => Arc::new(crate::planning_adapters::TripDeliveryReader::new(
            l.console.clone(),
        )),
        None => Arc::new(crate::planning_adapters::NoTrips),
    };
    Some(PlanningServices {
        console: Arc::new(planning::PlanningService::new(
            planning::PlanningStore::new(db.clone()),
            inventory.reservations.clone(),
            colonies.service.clone(),
            colonies.service.clone(),
            industry.console.clone(),
            trips,
            clock,
            planning::PlanningSettings {
                suggestions_enabled: config.planning.suggestions_enabled,
            },
        )),
    })
}

/// Connects the accounts service to planning. The deletion hook is always set, even with
/// planning switched off: goals saved earlier must still go when a workspace is deleted.
#[must_use]
pub fn attach_planning(service: AccountsService, db: &Database) -> AccountsService {
    let eraser = Arc::new(planning::PlanningEraser::new(planning::PlanningStore::new(
        db.clone(),
    )));
    service.also_workspace_modules(vec![], vec![eraser])
}

/// The consoles the Today page reads and the web pages show, collected after every module is
/// built. A module that is switched off is simply absent: its page answers 404 and Today omits
/// it. Snoozes are stored even when no source is on (the eraser must still exist).
pub struct TodayParts<'a> {
    pub colonies: &'a ColoniesServices,
    pub contracts: &'a ContractsServices,
    pub logistics: Option<&'a LogisticsServices>,
    pub industry: Option<&'a IndustryServices>,
    pub planning: Option<&'a PlanningServices>,
    pub grants: Option<&'a GrantServices>,
}

/// Builds the Today service over the sources of the modules that are on.
#[must_use]
pub fn today_service(
    config: &AppConfig,
    db: &Database,
    parts: &TodayParts<'_>,
    clock: Arc<dyn Clock>,
) -> Arc<today::TodayService> {
    let mut sources: Vec<Arc<dyn kernel::AttentionSource>> = Vec::new();
    if config.colonies.enabled {
        sources.push(Arc::new(colonies::ColoniesAttention::new(
            parts.colonies.service.clone(),
            clock.clone(),
        )));
    }
    if config.contracts.enabled {
        sources.push(Arc::new(contracts::ContractsAttention::new(
            parts.contracts.console.clone(),
            clock.clone(),
        )));
    }
    if let Some(l) = parts.logistics {
        sources.push(Arc::new(logistics::TripsAttention::new(l.console.clone())));
    }
    if let Some(i) = parts.industry {
        sources.push(Arc::new(industry::IndustryAttention::new(
            i.console.clone(),
        )));
    }
    if let Some(p) = parts.planning {
        sources.push(Arc::new(planning::PlanningAttention::new(
            p.console.clone(),
        )));
    }
    if let Some(g) = parts.grants {
        sources.push(Arc::new(grants::GrantsAttention::new(g.service.clone())));
    }
    Arc::new(today::TodayService::new(
        sources,
        Arc::new(today::PgSnoozeStore::new(db.clone())),
        clock,
    ))
}

/// Connects the accounts service to the Today routes and the industry, colonies and planning
/// pages. The snooze eraser is always registered.
#[must_use]
pub fn attach_today(
    service: AccountsService,
    db: &Database,
    today: Arc<today::TodayService>,
    parts: &TodayParts<'_>,
    config: &AppConfig,
) -> AccountsService {
    let eraser = Arc::new(today::TodayEraser::new(db.clone()));
    let mut service = service
        .also_workspace_modules(vec![], vec![eraser])
        .with_today(today);
    if let Some(i) = parts.industry {
        service = service.with_industry(i.console.clone());
    }
    if config.colonies.enabled {
        service = service.with_colonies(parts.colonies.service.clone());
    }
    if let Some(p) = parts.planning {
        service = service.with_planning(p.console.clone());
    }
    service
}

/// The market data module and the ports other modules use: demand, prices and the catalog.
pub struct MarketServices {
    pub module: MarketDataModule,
    pub subscriptions: Arc<SubscriptionService>,
    pub reader: Arc<MarketReader>,
    pub catalog: Arc<CatalogSearch>,
    pub esi_stats: Arc<platform_eve::EsiStats>,
    /// The shared ESI client: one rate budget for market data and character assets.
    pub esi: Arc<EsiClient>,
    /// Evidence for monitoring: collection state, demand holds and baseline revisions.
    pub monitor: Arc<market_data::MarketMonitor>,
}

/// Builds the market data module. Collectors publish `MarketSnapshotUpdated` and
/// `MarketBaselineUpdated`: the market alerts module consumes `jobs:alerts:evaluate`.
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
    let esi_stats = esi.stats();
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
        true,
    ));
    let history = Arc::new(HistoryCollector::new(
        db.clone(),
        clock.clone(),
        Arc::new(EsiHistorySource(esi.clone())),
        periods,
        true,
    ));
    let reader = Arc::new(MarketReader::new(
        db.clone(),
        clock.clone(),
        config.market.freshness_limit,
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
        reader,
        catalog: Arc::new(CatalogSearch::new(db.clone())),
        esi_stats,
        esi,
        monitor: Arc::new(market_data::MarketMonitor::new(
            db.clone(),
            config.market.orders_refresh,
        )),
    })
}

/// The market alerts module, its management service and its demand bookkeeping.
pub struct AlertServices {
    pub module: MarketAlertsModule,
    pub service: Arc<AlertService>,
    pub demand: Arc<DemandSync>,
    pub evaluator: Arc<Evaluator>,
    pub delivery: Arc<market_alerts::NotificationWorker>,
    pub evaluation_monitor: Arc<market_alerts::EvaluationMonitor>,
    pub delivery_monitor: Arc<market_alerts::DeliveryMonitor>,
}

pub fn alert_services(
    config: &AppConfig,
    db: &Database,
    market: &MarketServices,
    accounts: &Arc<AccountsService>,
    sink: Arc<dyn NotificationSink>,
    clock: Arc<dyn Clock>,
) -> AlertServices {
    let clock_now = clock.now();
    let demand = Arc::new(DemandSync::new(
        db.clone(),
        Arc::new(DemandPort(market.subscriptions.clone())),
    ));
    let evaluator = Arc::new(Evaluator::new(
        db.clone(),
        market.reader.clone(),
        accounts.clone(),
        demand.clone(),
        clock.clone(),
    ));
    let service = Arc::new(AlertService::new(
        db.clone(),
        AlertPorts {
            demand: demand.clone(),
            catalog: market.catalog.clone(),
            view: market.reader.clone(),
            admission: accounts.clone(),
            policy: accounts.clone(),
        },
        clock,
        AlertSettings {
            cooldown: config.market.alert_cooldown,
            max_alerts_per_user: config.market.max_alerts_per_user,
            periods_days: config.market.supported_periods_days.clone(),
            default_region: RegionId::new(config.market.default_region_id),
        },
    ));
    let delivery = Arc::new(market_alerts::NotificationWorker::new(
        db.clone(),
        market.catalog.clone(),
        accounts.clone(),
        sink,
    ));
    // Alerts evaluated before migration 0015 have no baseline proof; do not blame the evaluator
    // for time before this process started watching.
    let evaluation_monitor = Arc::new(market_alerts::EvaluationMonitor::new(
        db.clone(),
        market.monitor.clone(),
        market.monitor.clone(),
        config.market.freshness_limit,
        clock_now,
    ));
    AlertServices {
        module: MarketAlertsModule::new(evaluator.clone(), delivery.clone()),
        evaluation_monitor,
        delivery_monitor: Arc::new(market_alerts::DeliveryMonitor::new(db.clone())),
        service,
        demand,
        evaluator,
        delivery,
    }
}

/// Rebuilds the market schedules from the stored subscriptions and makes sure the catalog
/// refresh is scheduled. Safe to run at every start.
pub async fn prepare_market_schedules(
    config: &AppConfig,
    db: &Database,
    clock: &dyn Clock,
    services: &MarketServices,
    alerts: &AlertServices,
) -> Result<(), RunError> {
    market_alerts::backfill(db, clock.now())
        .await
        .map_err(|e| RunError::Market(e.to_string()))?;
    // Repairs alert holds left inconsistent by a crash between an alert commit and its demand
    // call (ADR 0021), before the schedules are rebuilt from the demand.
    let skipped = alerts
        .demand
        .reconcile()
        .await
        .map_err(|e| RunError::Market(e.to_string()))?;
    if !skipped.is_empty() {
        tracing::warn!(
            alerts = skipped.len(),
            "active alerts reference markets no longer in the catalog; they are not collected"
        );
    }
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

/// Makes sure the periodic retention run is scheduled. Safe to run at every start.
pub async fn prepare_retention_schedule(db: &Database, clock: &dyn Clock) -> Result<(), RunError> {
    use crate::retention::{RunRetention, INTERVAL, SCHEDULE_KEY};
    let payload =
        serde_json::to_value(RunRetention::default()).map_err(|e| RunError::Task(e.to_string()))?;
    let spec = ScheduleSpec {
        schedule_key: SCHEDULE_KEY.to_owned(),
        queue: <RunRetention as Job>::QUEUE,
        job_type: <RunRetention as Job>::JOB_TYPE.to_owned(),
        schema_version: <RunRetention as Job>::SCHEMA_VERSION,
        payload,
        interval: Some(INTERVAL),
        first_run_at: clock.now(),
    };
    schedule::upsert(db, &spec, clock.now()).await?;
    Ok(())
}

/// Every evidence provider, read once per sample by the sampler job.
pub fn monitoring(
    db: &Database,
    redis: &RedisPool,
    market: &MarketServices,
    alerts: &AlertServices,
    gateway: Arc<platform_discord::GatewayHealth>,
) -> Arc<crate::monitoring::Monitoring> {
    use crate::monitoring::{Monitoring, PlatformMonitor, PROVIDER_TIMEOUT};
    let redis = redis.clone();
    let platform = PlatformMonitor::new(
        db.clone(),
        move || {
            let redis = redis.clone();
            async move { redis.ping().await.is_ok() }
        },
        gateway,
        market.esi_stats.clone(),
        PROVIDER_TIMEOUT,
    );
    Arc::new(Monitoring::new(
        vec![
            market.monitor.clone(),
            alerts.evaluation_monitor.clone(),
            alerts.delivery_monitor.clone(),
        ],
        Arc::new(platform),
        PROVIDER_TIMEOUT,
    ))
}

/// The thresholds the assessment uses, from the market configuration (ADR 0026).
#[must_use]
pub fn monitoring_thresholds(config: &AppConfig) -> kernel::Thresholds {
    kernel::Thresholds::new(config.market.orders_refresh, config.market.freshness_limit)
}
