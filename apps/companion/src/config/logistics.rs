use std::time::Duration;

use super::{ConfigError, Env};

/// Transport (P05, ADR 0031). Off by default: no trip routes and no `/eve-trips` command.
#[derive(Debug)]
pub struct LogisticsSection {
    /// Serves the trip routes and the Discord command. Needs web sign-in and inventory, because
    /// an outbound line reserves stock. Trips saved earlier are erased with their workspace
    /// even when this is off.
    pub enabled: bool,
    /// Accepts new trips, lines and allocations. Off pauses dispatch: the manifest and custody
    /// history stay readable, and collecting, delivering, resolving and cancelling still work.
    pub dispatch_enabled: bool,
    /// How old a manual exit report may be before a route through a wormhole needs a new one.
    pub exit_stale_after: Duration,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("LOGISTICS", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("LOGISTICS", key),
            "expected true or false",
        )),
    }
}

impl LogisticsSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let minutes = env
            .secs_or("LOGISTICS", "EXIT_STALE_AFTER_MINUTES", 240)?
            .as_secs();
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            dispatch_enabled: flag(env, "DISPATCH_ENABLED", true)?,
            exit_stale_after: Duration::from_secs(minutes.saturating_mul(60)),
        })
    }
}
