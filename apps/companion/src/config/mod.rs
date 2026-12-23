//! Strongly typed configuration, loaded from `EVE_COMPANION__<SECTION>__<KEY>` variables.
//!
//! Loading fails fast: missing or invalid values, empty values for required keys and unknown
//! keys with the prefix are all errors. Error messages name keys, never values.

mod app;
mod colonies;
mod contracts;
mod database;
mod discord;
mod error;
mod eve;
mod finance;
mod grants;
mod industry;
mod inventory;
mod logistics;
mod market;
mod planning;
mod redis;
mod security;
mod web;
mod workers;

use std::collections::HashMap;
use std::str::FromStr;
use std::time::Duration;

use secrecy::SecretString;

pub use app::{AppSection, Environment};
pub use colonies::ColoniesSection;
pub use contracts::ContractsSection;
pub use database::DatabaseSection;
pub use discord::DiscordSection;
pub use error::ConfigError;
pub use eve::EveSection;
pub use finance::FinanceSection;
pub use grants::GrantsSection;
pub use industry::IndustrySection;
pub use inventory::InventorySection;
pub use logistics::LogisticsSection;
pub use market::MarketSection;
pub use planning::PlanningSection;
pub use redis::RedisSection;
pub use security::{EncryptionKey, SecuritySection};
pub use web::WebSection;
pub use workers::WorkersSection;

const PREFIX: &str = "EVE_COMPANION__";

/// Every key the application understands. `.env.example` and `docs/operations/configuration.md`
/// must document each one (enforced by tests).
pub const KNOWN_KEYS: &[&str] = &[
    "EVE_COMPANION__APP__ENVIRONMENT",
    "EVE_COMPANION__APP__BIND_ADDR",
    "EVE_COMPANION__APP__PUBLIC_BASE_URL",
    "EVE_COMPANION__APP__LOG_FORMAT",
    "EVE_COMPANION__APP__LOG_LEVEL",
    "EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS",
    "EVE_COMPANION__DISCORD__APPLICATION_ID",
    "EVE_COMPANION__DISCORD__BOT_TOKEN",
    "EVE_COMPANION__DISCORD__DEV_GUILD_ID",
    "EVE_COMPANION__EVE__CLIENT_ID",
    "EVE_COMPANION__EVE__CLIENT_SECRET",
    "EVE_COMPANION__EVE__REDIRECT_URI",
    "EVE_COMPANION__EVE__SCOPES",
    "EVE_COMPANION__EVE__ESI_BASE_URL",
    "EVE_COMPANION__EVE__USER_AGENT",
    "EVE_COMPANION__EVE__COMPATIBILITY_DATE",
    "EVE_COMPANION__EVE__REQUEST_TIMEOUT_SECS",
    "EVE_COMPANION__DATABASE__URL",
    "EVE_COMPANION__DATABASE__MAX_CONNECTIONS",
    "EVE_COMPANION__DATABASE__ACQUIRE_TIMEOUT_MS",
    "EVE_COMPANION__DATABASE__STATEMENT_TIMEOUT_MS",
    "EVE_COMPANION__DATABASE__LOCK_TIMEOUT_MS",
    "EVE_COMPANION__DATABASE__IDLE_IN_TRANSACTION_TIMEOUT_MS",
    "EVE_COMPANION__DATABASE__SNAPSHOT_RETENTION_DAYS",
    "EVE_COMPANION__DATABASE__HISTORY_RETENTION_DAYS",
    "EVE_COMPANION__DATABASE__JOB_RETENTION_DAYS",
    "EVE_COMPANION__DATABASE__EVENT_RETENTION_DAYS",
    "EVE_COMPANION__REDIS__URL",
    "EVE_COMPANION__REDIS__KEY_NAMESPACE",
    "EVE_COMPANION__REDIS__STREAM_MAX_LEN",
    "EVE_COMPANION__REDIS__RETRY_MAX_ATTEMPTS",
    "EVE_COMPANION__REDIS__LEASE_TTL_SECS",
    "EVE_COMPANION__WORKERS__GLOBAL_CONCURRENCY",
    "EVE_COMPANION__WORKERS__EXECUTION_TIMEOUT_SECS",
    "EVE_COMPANION__WORKERS__MAX_ATTEMPTS",
    "EVE_COMPANION__WORKERS__SCHEDULER_INTERVAL_SECS",
    "EVE_COMPANION__WORKERS__RETRY_BASE_SECS",
    "EVE_COMPANION__WORKERS__RETRY_MAX_SECS",
    "EVE_COMPANION__WORKERS__RECLAIM_IDLE_SECS",
    "EVE_COMPANION__WORKERS__OUTBOX_BATCH_SIZE",
    "EVE_COMPANION__WORKERS__OUTBOX_POLL_INTERVAL_MS",
    "EVE_COMPANION__WORKERS__BACKPRESSURE_LIMIT",
    "EVE_COMPANION__MARKET__DEFAULT_REGION_ID",
    "EVE_COMPANION__MARKET__SUPPORTED_PERIODS_DAYS",
    "EVE_COMPANION__MARKET__FRESHNESS_LIMIT_SECS",
    "EVE_COMPANION__MARKET__ALERT_COOLDOWN_SECS",
    "EVE_COMPANION__MARKET__MAX_ALERTS_PER_USER",
    "EVE_COMPANION__MARKET__ORDERS_REFRESH_SECS",
    "EVE_COMPANION__MARKET__TOKEN_RESERVE",
    "EVE_COMPANION__MARKET__SDE_SYNC_INTERVAL_SECS",
    "EVE_COMPANION__SECURITY__ENCRYPTION_KEY",
    "EVE_COMPANION__SECURITY__ENCRYPTION_KEY_PREVIOUS",
    "EVE_COMPANION__SECURITY__OAUTH_STATE_TTL_SECS",
    "EVE_COMPANION__SECURITY__COMMAND_RATE_LIMIT_PER_MINUTE",
    "EVE_COMPANION__WEB__ENABLED",
    "EVE_COMPANION__WEB__SESSION_TTL_SECS",
    "EVE_COMPANION__WEB__ASSETS_DIR",
    "EVE_COMPANION__GRANTS__ENABLED",
    "EVE_COMPANION__INVENTORY__ENABLED",
    "EVE_COMPANION__INVENTORY__RESERVATIONS_ENABLED",
    "EVE_COMPANION__CONTRACTS__ENABLED",
    "EVE_COMPANION__CONTRACTS__IMPORTS_ENABLED",
    "EVE_COMPANION__CONTRACTS__REMINDERS_ENABLED",
    "EVE_COMPANION__FINANCE__ENABLED",
    "EVE_COMPANION__FINANCE__IMPORTS_ENABLED",
    "EVE_COMPANION__LOGISTICS__ENABLED",
    "EVE_COMPANION__LOGISTICS__DISPATCH_ENABLED",
    "EVE_COMPANION__LOGISTICS__EXIT_STALE_AFTER_MINUTES",
    "EVE_COMPANION__PLANNING__ENABLED",
    "EVE_COMPANION__PLANNING__SUGGESTIONS_ENABLED",
    "EVE_COMPANION__INDUSTRY__ENABLED",
    "EVE_COMPANION__INDUSTRY__PLANS_ENABLED",
    "EVE_COMPANION__INDUSTRY__SDE_RECIPES_ENABLED",
    "EVE_COMPANION__INDUSTRY__COST_DATA_ENABLED",
    "EVE_COMPANION__INDUSTRY__ESI_SYNC_ENABLED",
    "EVE_COMPANION__INDUSTRY__SKILLS_ENABLED",
    "EVE_COMPANION__INDUSTRY__FORMULA_CHECKED_VERSION",
    "EVE_COMPANION__COLONIES__ENABLED",
    "EVE_COMPANION__COLONIES__REMINDERS_ENABLED",
    "EVE_COMPANION__COLONIES__SCHEMATICS_FILE",
    "EVE_COMPANION__COLONIES__STALE_AFTER_HOURS",
    "EVE_COMPANION__WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE",
    "EVE_COMPANION__WEB__TRUSTED_PROXIES",
];

/// Complete application configuration.
#[derive(Debug)]
pub struct AppConfig {
    /// HTTP server, logging and shutdown.
    pub app: AppSection,
    /// Discord application settings.
    pub discord: DiscordSection,
    /// EVE SSO and ESI settings.
    pub eve: EveSection,
    /// PostgreSQL settings and retention.
    pub database: DatabaseSection,
    /// Redis settings.
    pub redis: RedisSection,
    /// Worker runtime limits.
    pub workers: WorkersSection,
    /// Market data and alert defaults.
    pub market: MarketSection,
    /// Encryption key and authentication limits.
    pub security: SecuritySection,
    /// Browser sign-in and the web API.
    pub web: WebSection,
    /// Retained EVE permissions.
    pub grants: GrantsSection,
    pub inventory: InventorySection,
    /// Obligations from contracts and manual entries.
    pub contracts: ContractsSection,
    /// Financial review from manual records and an optional wallet import.
    pub finance: FinanceSection,
    /// Trips and custody.
    pub logistics: LogisticsSection,
    /// Manufacturing plans.
    pub industry: IndustrySection,
    /// Planetary Industry colonies, forecasts and extractor reminders.
    pub colonies: ColoniesSection,
    /// Production planner over industry, colonies, inventory and trips.
    pub planning: PlanningSection,
}

impl AppConfig {
    /// Loads configuration from the process environment and `.env` in the working directory, if
    /// one exists. Variables already set in the environment win over `.env`.
    pub fn load() -> Result<Self, ConfigError> {
        Self::load_with(std::path::Path::new(".env"), prefixed_environment()?)
    }

    /// Loads configuration from `dotenv` (skipped when absent; parent directories are not
    /// searched) overlaid by `process`. A malformed file is rejected as a whole, naming the line
    /// but never its content. The process environment is not modified.
    pub fn load_with(
        dotenv: &std::path::Path,
        process: Vec<(String, String)>,
    ) -> Result<Self, ConfigError> {
        let mut pairs = read_dotenv(dotenv)?;
        pairs.extend(process);
        Self::from_pairs(pairs)
    }

    /// Builds configuration from explicit key/value pairs. Keys without the
    /// `EVE_COMPANION__` prefix are ignored. Used by tests and by [`AppConfig::load`].
    pub fn from_pairs<I>(pairs: I) -> Result<Self, ConfigError>
    where
        I: IntoIterator<Item = (String, String)>,
    {
        let env = Env::new(pairs)?;
        let app = AppSection::load(&env)?;
        let discord = DiscordSection::load(&env)?;
        let eve = EveSection::load(&env, app.environment)?;
        let database = DatabaseSection::load(&env)?;
        let redis = RedisSection::load(&env)?;
        let workers = WorkersSection::load(&env)?;
        let market = MarketSection::load(&env)?;
        let security = SecuritySection::load(&env)?;
        let web = WebSection::load(&env)?;
        let grants = GrantsSection::load(&env)?;
        if grants.enabled && !web.enabled {
            return Err(ConfigError::invalid(
                Env::key("GRANTS", "ENABLED"),
                "requires WEB__ENABLED=true: a permission is granted by a signed-in browser",
            ));
        }
        let inventory = InventorySection::load(&env)?;
        if inventory.enabled && !web.enabled {
            return Err(ConfigError::invalid(
                Env::key("INVENTORY", "ENABLED"),
                "requires WEB__ENABLED=true: stock is managed from a signed-in browser",
            ));
        }
        let contracts = ContractsSection::load(&env)?;
        if contracts.enabled && !web.enabled {
            return Err(ConfigError::invalid(
                Env::key("CONTRACTS", "ENABLED"),
                "requires WEB__ENABLED=true: obligations are managed from a signed-in browser",
            ));
        }
        let finance = FinanceSection::load(&env)?;
        if finance.enabled && !web.enabled {
            return Err(ConfigError::invalid(
                Env::key("FINANCE", "ENABLED"),
                "requires WEB__ENABLED=true: finance records are managed from a signed-in browser",
            ));
        }
        let logistics = LogisticsSection::load(&env)?;
        if logistics.enabled && !web.enabled {
            return Err(ConfigError::invalid(
                Env::key("LOGISTICS", "ENABLED"),
                "requires WEB__ENABLED=true: trips are managed from a signed-in browser",
            ));
        }
        if logistics.enabled && !inventory.enabled {
            return Err(ConfigError::invalid(
                Env::key("LOGISTICS", "ENABLED"),
                "requires INVENTORY__ENABLED=true: an outbound line reserves stock",
            ));
        }
        let industry = IndustrySection::load(&env)?;
        if industry.enabled && !inventory.enabled {
            return Err(ConfigError::invalid(
                Env::key("INDUSTRY", "ENABLED"),
                "requires INVENTORY__ENABLED=true: a plan reserves its inputs",
            ));
        }
        for (key, on) in [
            ("SDE_RECIPES_ENABLED", industry.sde_recipes_enabled),
            ("COST_DATA_ENABLED", industry.cost_data_enabled),
            ("ESI_SYNC_ENABLED", industry.esi_sync_enabled),
            ("SKILLS_ENABLED", industry.skills_enabled),
        ] {
            if on && !industry.enabled {
                return Err(ConfigError::invalid(
                    Env::key("INDUSTRY", key),
                    "requires INDUSTRY__ENABLED=true: the data feeds the industry module",
                ));
            }
        }
        for (key, on) in [
            ("ESI_SYNC_ENABLED", industry.esi_sync_enabled),
            ("SKILLS_ENABLED", industry.skills_enabled),
        ] {
            if on && !grants.enabled {
                return Err(ConfigError::invalid(
                    Env::key("INDUSTRY", key),
                    "requires GRANTS__ENABLED=true: it is read from ESI with the player's consent",
                ));
            }
        }
        let colonies = ColoniesSection::load(&env)?;
        if colonies.enabled && !grants.enabled {
            return Err(ConfigError::invalid(
                Env::key("COLONIES", "ENABLED"),
                "requires GRANTS__ENABLED=true: colonies are read from ESI with the player's consent",
            ));
        }
        let planning = PlanningSection::load(&env)?;
        if planning.enabled && !industry.enabled {
            return Err(ConfigError::invalid(
                Env::key("PLANNING", "ENABLED"),
                "requires INDUSTRY__ENABLED=true: a goal is linked to an industry plan",
            ));
        }
        if planning.enabled && !colonies.enabled {
            return Err(ConfigError::invalid(
                Env::key("PLANNING", "ENABLED"),
                "requires COLONIES__ENABLED=true: pickups are planned from colony forecasts",
            ));
        }
        if web.enabled {
            // The login cookie is set when the browser starts a sign-in and must come back with
            // EVE's redirect, so both happen on one origin; the API prefix stays free of it.
            if eve.redirect_uri.origin() != app.public_base_url.origin() {
                return Err(ConfigError::invalid(
                    Env::key("WEB", "ENABLED"),
                    "requires EVE__REDIRECT_URI on the same origin as APP__PUBLIC_BASE_URL",
                ));
            }
            let path = eve.redirect_uri.path();
            if path == "/app" || path.starts_with("/app/") {
                return Err(ConfigError::invalid(
                    Env::key("EVE", "REDIRECT_URI"),
                    "the path must not be /app or under /app/ when web is enabled",
                ));
            }
            if path.starts_with("/api/") {
                return Err(ConfigError::invalid(
                    Env::key("EVE", "REDIRECT_URI"),
                    "the path must not be under /api/ when web is enabled",
                ));
            }
        }
        if redis.lease_ttl > workers.reclaim_idle {
            // A lease that outlives the reclaim delay would turn every reclaim after a crash into
            // a bounce that still counts toward the redelivery limit.
            return Err(ConfigError::invalid(
                Env::key("REDIS", "LEASE_TTL_SECS"),
                "must not exceed WORKERS RECLAIM_IDLE_SECS",
            ));
        }
        Ok(Self {
            app,
            discord,
            eve,
            database,
            redis,
            workers,
            market,
            security,
            web,
            grants,
            inventory,
            contracts,
            finance,
            logistics,
            industry,
            colonies,
            planning,
        })
    }
}

/// Collects `EVE_COMPANION__` variables from the process environment. Variables with other
/// names are ignored even when they are not valid UTF-8; a prefixed variable whose value is not
/// valid UTF-8 is an error that names the key and never shows the value.
/// Every pair of a `.env` file, or none when it does not exist.
fn read_dotenv(path: &std::path::Path) -> Result<Vec<(String, String)>, ConfigError> {
    let iter = match dotenvy::from_path_iter(path) {
        Ok(iter) => iter,
        Err(dotenvy::Error::Io(e)) if e.kind() == std::io::ErrorKind::NotFound => {
            return Ok(Vec::new())
        }
        Err(_) => return Err(ConfigError::invalid(".env", "file cannot be read")),
    };
    let mut pairs = Vec::new();
    for item in iter {
        match item {
            Ok(pair) => pairs.push(pair),
            Err(dotenvy::Error::LineParse(line, _)) => {
                let reason = match line_number(path, &line) {
                    Some(n) => format!("line {n} cannot be parsed"),
                    None => "a line cannot be parsed".to_owned(),
                };
                return Err(ConfigError::invalid(".env", reason));
            }
            Err(_) => return Err(ConfigError::invalid(".env", "file cannot be read")),
        }
    }
    Ok(pairs)
}

/// The 1-based number of the first line equal to `bad`. Only the number is reported, because
/// the line itself may hold a secret.
fn line_number(path: &std::path::Path, bad: &str) -> Option<usize> {
    let text = std::fs::read_to_string(path).ok()?;
    let bad = bad.trim();
    text.lines().position(|l| l.trim() == bad).map(|i| i + 1)
}

fn prefixed_environment() -> Result<Vec<(String, String)>, ConfigError> {
    let mut pairs = Vec::new();
    for (key, value) in std::env::vars_os() {
        let Some(key) = key.to_str().filter(|k| k.starts_with(PREFIX)) else {
            continue;
        };
        let value = value
            .into_string()
            .map_err(|_| ConfigError::invalid(key, "value is not valid UTF-8"))?;
        pairs.push((key.to_owned(), value));
    }
    Ok(pairs)
}

/// Validated key/value source. Empty and whitespace-only values count as absent.
pub(crate) struct Env {
    vars: HashMap<String, String>,
}

impl Env {
    fn new<I: IntoIterator<Item = (String, String)>>(pairs: I) -> Result<Self, ConfigError> {
        let mut vars = HashMap::new();
        for (key, value) in pairs {
            if !key.starts_with(PREFIX) {
                continue;
            }
            if !KNOWN_KEYS.contains(&key.as_str()) {
                return Err(ConfigError::invalid(key, "unknown configuration key"));
            }
            vars.insert(key, value.trim().to_owned());
        }
        Ok(Self { vars })
    }

    pub(crate) fn key(section: &str, name: &str) -> String {
        format!("{PREFIX}{section}__{name}")
    }

    fn declared(key: &str) -> Result<(), ConfigError> {
        if KNOWN_KEYS.contains(&key) {
            Ok(())
        } else {
            Err(ConfigError::invalid(
                key,
                "internal error: key is not declared in KNOWN_KEYS",
            ))
        }
    }

    /// The trimmed value, or `None` when absent or empty.
    pub(crate) fn opt(&self, section: &str, name: &str) -> Result<Option<&str>, ConfigError> {
        let key = Self::key(section, name);
        Self::declared(&key)?;
        Ok(self
            .vars
            .get(&key)
            .map(String::as_str)
            .filter(|v| !v.is_empty()))
    }

    pub(crate) fn required(&self, section: &str, name: &str) -> Result<&str, ConfigError> {
        self.opt(section, name)?
            .ok_or_else(|| ConfigError::Missing {
                key: Self::key(section, name),
            })
    }

    pub(crate) fn secret(&self, section: &str, name: &str) -> Result<SecretString, ConfigError> {
        Ok(SecretString::from(self.required(section, name)?.to_owned()))
    }

    /// Parses the value with `FromStr`, or returns `default` when absent.
    pub(crate) fn parse_or<T: FromStr>(
        &self,
        section: &str,
        name: &str,
        expected: &str,
        default: T,
    ) -> Result<T, ConfigError> {
        match self.opt(section, name)? {
            None => Ok(default),
            Some(raw) => raw.parse().map_err(|_| {
                ConfigError::invalid(Self::key(section, name), format!("expected {expected}"))
            }),
        }
    }

    /// A positive integer, or `default` when absent.
    pub(crate) fn positive_or(
        &self,
        section: &str,
        name: &str,
        default: u64,
    ) -> Result<u64, ConfigError> {
        let value: u64 = self.parse_or(section, name, "a positive integer", default)?;
        if value == 0 {
            return Err(ConfigError::invalid(
                Self::key(section, name),
                "expected a positive integer",
            ));
        }
        Ok(value)
    }

    pub(crate) fn positive_u32_or(
        &self,
        section: &str,
        name: &str,
        default: u32,
    ) -> Result<u32, ConfigError> {
        let value = self.positive_or(section, name, u64::from(default))?;
        u32::try_from(value)
            .map_err(|_| ConfigError::invalid(Self::key(section, name), "value is too large"))
    }

    pub(crate) fn secs_or(
        &self,
        section: &str,
        name: &str,
        default: u64,
    ) -> Result<Duration, ConfigError> {
        Ok(Duration::from_secs(
            self.positive_or(section, name, default)?,
        ))
    }
}
