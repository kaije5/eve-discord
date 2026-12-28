//! Starts and stops the platform services: PostgreSQL, Redis jobs, scheduler, dispatcher and HTTP.

use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;

use kernel::{Module, SystemClock};
use platform_jobs::{
    Dispatcher, JobsConfig, Keys, OsJitter, RedisPool, Registry, Scheduler, Streams, Supervisor,
};
use platform_storage::{Database, StorageConfig};
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;

use crate::config::AppConfig;
use crate::discord::{CommandServices, DiscordGateway, SerenityGateway};
use crate::error::RunError;
use crate::{http, wiring};

/// The modules enabled in this build. A new use case is added here and nowhere else.
#[must_use]
pub fn modules() -> Vec<Box<dyn Module>> {
    Vec::new()
}

#[must_use]
pub fn storage_config(config: &AppConfig) -> StorageConfig {
    let d = &config.database;
    StorageConfig {
        url: d.url.clone(),
        max_connections: d.max_connections,
        acquire_timeout: d.acquire_timeout,
        statement_timeout: d.statement_timeout,
        lock_timeout: d.lock_timeout,
        idle_in_transaction_timeout: d.idle_in_transaction_timeout,
    }
}

#[must_use]
pub fn jobs_config(config: &AppConfig) -> JobsConfig {
    let w = &config.workers;
    JobsConfig {
        redis_url: config.redis.url.clone(),
        key_namespace: config.redis.key_namespace.clone(),
        stream_max_len: config.redis.stream_max_len,
        lease_ttl: config.redis.lease_ttl,
        reclaim_idle: w.reclaim_idle,
        global_concurrency: w.global_concurrency,
        default_timeout: w.execution_timeout,
        default_max_attempts: w.max_attempts,
        retry_base: w.retry_base,
        retry_max: w.retry_max,
        outbox_batch: w.outbox_batch_size,
        outbox_poll_interval: w.outbox_poll_interval,
        scheduler_interval: w.scheduler_interval,
        backpressure_limit: w.backpressure_limit,
        job_retention: Duration::from_secs(u64::from(config.database.job_retention_days) * 86_400),
    }
}

/// Runs `service`, then cancels `token` however the service ended, so its siblings stop.
async fn cancel_when_done<T>(
    token: &CancellationToken,
    service: impl std::future::Future<Output = T>,
) -> T {
    let result = service.await;
    token.cancel();
    result
}

/// Handle to the running services.
pub struct Running {
    http_addr: SocketAddr,
    coordinator: JoinHandle<Result<(), RunError>>,
}

impl Running {
    /// The address the HTTP server is listening on.
    #[must_use]
    pub fn http_addr(&self) -> SocketAddr {
        self.http_addr
    }

    /// Returns when every service has stopped.
    pub async fn wait(self) -> Result<(), RunError> {
        self.coordinator
            .await
            .map_err(|e| RunError::Task(e.to_string()))?
    }
}

/// Connects the dependencies and spawns the services. Fails fast, naming the dependency, when
/// PostgreSQL, Redis or Discord cannot be used. Everything stops when `shutdown` is cancelled.
pub async fn start(config: &AppConfig, shutdown: CancellationToken) -> Result<Running, RunError> {
    let gateway = SerenityGateway::new(&config.discord)?;
    start_with(config, shutdown, Arc::new(gateway)).await
}

/// [`start`] with the Discord side supplied by the caller, so tests do not reach the network.
/// No administrator authorization exists, so the monitoring API is not mounted.
pub async fn start_with(
    config: &AppConfig,
    shutdown: CancellationToken,
    gateway: Arc<dyn DiscordGateway>,
) -> Result<Running, RunError> {
    start_with_admin(config, shutdown, gateway, None).await
}

/// [`start_with`] plus an administrator authorizer. With one, the private monitoring API is
/// mounted behind it; without, those paths answer `404`. Production refuses an authorizer until a
/// real administrator identity provider has been reviewed and enabled (ADR 0026).
pub async fn start_with_admin(
    config: &AppConfig,
    shutdown: CancellationToken,
    gateway: Arc<dyn DiscordGateway>,
    admin: Option<Arc<dyn crate::monitoring_api::AdminAuthorizer>>,
) -> Result<Running, RunError> {
    if admin.is_some() && config.app.environment == crate::config::Environment::Production {
        return Err(RunError::Task(
            "the monitoring API cannot be mounted in production without a reviewed administrator identity provider".to_owned(),
        ));
    }
    let db = Database::connect(&storage_config(config)).await?;
    db.migrate().await?;

    let jobs_cfg = jobs_config(config);
    let redis = RedisPool::connect(&jobs_cfg)
        .await
        .map_err(RunError::Redis)?;
    let keys = Keys::new(&jobs_cfg.key_namespace)?;
    Streams::ensure_groups(&redis, &keys)
        .await
        .map_err(RunError::Redis)?;

    let clock = Arc::new(SystemClock);
    let jitter = Arc::new(OsJitter);
    let dispatcher = Dispatcher::new(
        db.clone(),
        redis.clone(),
        keys.clone(),
        jobs_cfg.clone(),
        clock.clone(),
        jitter.clone(),
    );
    let reset = dispatcher
        .reconcile_after_redis_loss()
        .await
        .map_err(RunError::Redis)?;
    if reset > 0 {
        tracing::warn!(
            rows = reset,
            "redis had no epoch marker; republishing unfinished outbox rows"
        );
    }

    let market = wiring::market_services(config, &db, clock.clone())?;
    let inventory = wiring::inventory_services(config, &db, &market, clock.clone());
    let contracts =
        wiring::contracts_services(config, &db, &market, inventory.as_ref(), clock.clone());
    let colonies = wiring::colonies_services(config, &db, &market, clock.clone())?;
    // The sources are offered to players only when grants are on as well.
    let mut sources: Vec<Arc<dyn kernel::SyncSource>> = inventory
        .iter()
        .map(|i| i.source.clone() as Arc<dyn kernel::SyncSource>)
        .collect();
    let colonies_off = !config.colonies.enabled;
    if config.colonies.enabled {
        sources.push(colonies.source.clone());
    }
    let grants_registry = if config.contracts.enabled && config.contracts.imports_enabled {
        sources.push(contracts.source.clone());
        grants::FeatureRegistry::new(sources)
    } else {
        grants::FeatureRegistry::new(sources).with_cleanup_only(contracts.source.clone())
    };
    // A switched-off module still purges its data when a grant is disconnected.
    let grants_registry = if colonies_off {
        grants_registry.with_cleanup_only(colonies.source.clone())
    } else {
        grants_registry
    };
    let finance = wiring::finance_services(config, &db, &market, clock.clone());
    let grants_registry = wiring::register_finance(grants_registry, &finance, config);
    let industry_feeds = wiring::industry_feeds(config, &db, &market, clock.clone())?;
    let grants_registry = wiring::register_industry_feeds(grants_registry, &industry_feeds, config);
    let grants =
        wiring::grant_services(config, &db, &redis, &keys, clock.clone(), grants_registry).await?;
    let accounts = wiring::accounts_service(
        config,
        &db,
        &redis,
        &keys,
        &market,
        gateway.sink(),
        clock.clone(),
    )?;
    let accounts = wiring::attach_inventory(accounts, &db, inventory.as_ref());
    let accounts = wiring::attach_contracts(accounts, &contracts, config.contracts.enabled);
    let accounts = wiring::attach_finance(accounts, &finance, config.finance.enabled);
    let logistics =
        wiring::logistics_services(config, &db, &market, inventory.as_ref(), clock.clone());
    let accounts = wiring::attach_logistics(accounts, &db, logistics.as_ref());
    let industry = wiring::industry_services(config, &db, inventory.as_ref(), clock.clone());
    let accounts = wiring::attach_industry(accounts, &db);
    // The fill service has no route or command yet (ADR 0038); held so it lives as long as the
    // process, like the planner below.
    let _industry_fill =
        wiring::industry_fill_service(config, &db, industry.as_ref(), clock.clone());
    let accounts = wiring::attach_colonies(accounts, &colonies);
    let accounts = wiring::attach_planning(accounts, &db);
    let planning = wiring::planning_services(
        config,
        &db,
        inventory.as_ref(),
        industry.as_ref(),
        &colonies,
        logistics.as_ref(),
        clock.clone(),
    );
    let today_parts = wiring::TodayParts {
        colonies: &colonies,
        contracts: &contracts,
        logistics: logistics.as_ref(),
        industry: industry.as_ref(),
        planning: planning.as_ref(),
        grants: grants.as_ref(),
    };
    let today = wiring::today_service(config, &db, &today_parts, clock.clone());
    let accounts = wiring::attach_today(accounts, &db, today, &today_parts, config);
    let accounts = wiring::attach_grants(accounts, grants.as_ref());
    let reminders =
        wiring::contracts_reminders(config, &db, &accounts, gateway.sink(), clock.clone());
    let colonies_reminders =
        wiring::colonies_reminders(config, &db, &accounts, gateway.sink(), clock.clone());
    // Finish any character-removal cleanup an earlier run left pending (a crash, or a listener
    // that was down). A failure only delays it: sign-ins and logouts retry too.
    if let Err(error) = accounts.run_pending_removals().await {
        tracing::warn!(%error, "pending character-removal cleanup did not finish");
    }
    if let Some(logistics) = &logistics {
        if let Err(error) = logistics.console.recover_pending_releases().await {
            tracing::warn!(%error, "pending trip stock releases did not finish");
        }
    }
    if let Some(industry) = &industry {
        if let Err(error) = industry.console.recover().await {
            tracing::warn!(%error, "pending industry stock settlements did not finish");
        }
    }
    let alerts = wiring::alert_services(
        config,
        &db,
        &market,
        &accounts,
        gateway.sink(),
        clock.clone(),
    );
    wiring::prepare_market_schedules(config, &db, clock.as_ref(), &market, &alerts).await?;
    wiring::prepare_retention_schedule(&db, clock.as_ref()).await?;
    if config.contracts.enabled {
        crate::contracts_job::prepare_schedule(&db, clock.as_ref()).await?;
    }
    if config.colonies.enabled && config.colonies.reminders_enabled {
        crate::colonies_job::prepare_schedule(&db, clock.as_ref()).await?;
    }
    crate::industry_job::prepare_schedules(
        &db,
        clock.as_ref(),
        industry_feeds.recipes.is_some(),
        industry_feeds.costs.is_some(),
    )
    .await?;

    let gateway_health = Arc::new(platform_discord::GatewayHealth::new());
    // Built here so the providers share the live gateway state; the sampler job owns it.
    let monitoring = wiring::monitoring(&db, &redis, &market, &alerts, gateway_health.clone());
    let sampler = Arc::new(crate::sampler::Sampler::new(
        monitoring,
        db.clone(),
        wiring::monitoring_thresholds(config),
        clock.clone(),
    ));
    crate::sampler::prepare_schedule(&db, clock.as_ref()).await?;
    // Logs in and registers the commands now, so a bad Discord token stops start-up here.
    let discord = gateway
        .connect(CommandServices {
            accounts: accounts.clone(),
            alerts: alerts.service.clone(),
            dashboard: config
                .web
                .enabled
                .then(|| ::accounts::DashboardLink::from_public_url(&config.app.public_base_url)),
            gateway: gateway_health.clone(),
            trips: logistics.as_ref().map(|l| l.console.clone()),
            workspaces: Arc::new(::accounts::PgAccountStore::new(db.clone())),
        })
        .await?;
    let callback = wiring::callback_path(config);
    let monitoring_prefix = crate::monitoring_api::PREFIX;
    if callback == monitoring_prefix
        || callback.starts_with(&format!("{monitoring_prefix}/"))
        || http::RESERVED_PATHS.contains(&callback.as_str())
    {
        return Err(RunError::Task(format!(
            "EVE redirect path {callback} collides with an operational route"
        )));
    }
    let web = config.web.enabled.then(|| {
        ::accounts::WebSettings::from_public_url(&config.app.public_base_url)
            .with_trusted_proxies(config.web.trusted_proxies.clone())
    });
    let mut callback_routes = ::accounts::callback_router(accounts, &callback, web);
    if config.web.enabled {
        // Fails start-up when the frontend was not built, instead of serving a broken /app/.
        let site = crate::web_assets::SiteAssets::load(&config.web.assets_dir)?;
        callback_routes = callback_routes.merge(site.router());
    }

    let mut registry = Registry::new();
    market.module.register_jobs(&mut registry);
    alerts.module.register_jobs(&mut registry);
    if let Some(grants) = &grants {
        grants.module.register_jobs(&mut registry);
    }
    for module in modules() {
        module.register_jobs(&mut registry);
    }
    crate::retention::register_job(
        &mut registry,
        db.clone(),
        clock.clone(),
        crate::retention::Settings::from_config(config),
    );
    crate::sampler::register_job(&mut registry, sampler);
    crate::contracts_job::register_job(
        &mut registry,
        reminders,
        config.contracts.enabled.then_some(contracts.demand),
    );
    crate::colonies_job::register_job(&mut registry, colonies_reminders);
    crate::industry_job::register_jobs(
        &mut registry,
        industry_feeds.recipes.clone(),
        industry_feeds.costs.clone(),
    );
    let ready = registry.finish()?;

    let supervisor = Supervisor::new(
        db.clone(),
        redis.clone(),
        keys.clone(),
        jobs_cfg.clone(),
        ready,
        clock.clone(),
        jitter.clone(),
    );
    let scheduler = Scheduler::new(
        db.clone(),
        redis.clone(),
        keys.clone(),
        jobs_cfg,
        clock.clone(),
        jitter,
    );

    let sources = crate::metrics::MetricSources {
        jobs: supervisor.metrics(),
        esi: market.esi_stats.clone(),
        db: db.clone(),
        redis: redis.clone(),
        keys: keys.clone(),
        reader: market.reader.clone(),
        evaluator: alerts.evaluator.clone(),
        delivery: alerts.delivery.clone(),
        grants: grants.as_ref().map(|g| crate::metrics::GrantMetrics {
            store: g.store.clone(),
            stats: g.stats.clone(),
            rotation: g.rotation.clone(),
        }),
        clock: clock.clone(),
    };
    let clock_for_api: Arc<dyn kernel::Clock> = clock;
    let ops = http::Ops::new(std::time::Duration::from_secs(2))
        .probe("postgres", {
            let db = db.clone();
            move || {
                let db = db.clone();
                async move { db.ping().await.is_ok() }
            }
        })
        .probe("redis", {
            let redis = redis.clone();
            move || {
                let redis = redis.clone();
                async move { redis.ping().await.is_ok() }
            }
        })
        .metrics(move || {
            let sources = sources.clone();
            async move { sources.render().await }
        });
    let mut routes = callback_routes.merge(http::ops_router(ops));
    if let Some(auth) = admin {
        routes = routes.merge(crate::monitoring_api::router(
            auth,
            Arc::new(crate::monitoring_api::PgReads::new(db.clone())),
            clock_for_api,
        ));
    }
    let router = http::router_with(routes);

    let listener = http::bind(config.app.bind_addr).await?;
    let http_addr = listener.local_addr().map_err(|source| RunError::Bind {
        addr: config.app.bind_addr,
        source,
    })?;
    let grace = config.app.shutdown_timeout;

    let coordinator = tokio::spawn(async move {
        // The dispatcher and scheduler outlive the front services so work finished during the
        // drain can still be published.
        let tail = CancellationToken::new();
        let dispatcher_task = tokio::spawn(dispatcher.run(tail.clone()));
        let scheduler_task = tokio::spawn(scheduler.run(tail.clone()));

        // Any front service ending, for any reason, stops the others too.
        let (http_result, supervisor_result, discord_result) = tokio::join!(
            cancel_when_done(
                &shutdown,
                http::serve_router(listener, router, shutdown.clone(), grace)
            ),
            cancel_when_done(&shutdown, supervisor.run(shutdown.clone(), grace)),
            cancel_when_done(&shutdown, discord.run(shutdown.clone())),
        );
        tail.cancel();
        let dispatcher_result = dispatcher_task.await;
        let scheduler_result = scheduler_task.await;
        db.close().await;

        http_result?;
        supervisor_result?;
        discord_result?;
        dispatcher_result.map_err(|e| RunError::Task(e.to_string()))??;
        scheduler_result.map_err(|e| RunError::Task(e.to_string()))??;
        Ok(())
    });

    Ok(Running {
        http_addr,
        coordinator,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn a_service_that_ends_cancels_its_siblings() {
        let token = CancellationToken::new();
        let result: Result<(), &str> =
            cancel_when_done(&token, async { Err("service failed") }).await;
        assert_eq!(result, Err("service failed"));
        assert!(
            token.is_cancelled(),
            "sibling services must be told to stop"
        );
    }
}
