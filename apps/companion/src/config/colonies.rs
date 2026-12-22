use std::path::PathBuf;
use std::time::Duration;

use super::{ConfigError, Env};

/// Colonies (P06, ADR 0035). Off by default: no colony source, no reminders.
#[derive(Debug)]
pub struct ColoniesSection {
    /// Registers the colonies sync source and the console. Needs grants: colonies are read from
    /// ESI with the player's consent. Colony data and confirmed pickups saved earlier are erased
    /// with their workspace even when this is off.
    pub enabled: bool,
    /// Sends extractor reminders. Independent of the source; stopping them never touches pickups.
    pub reminders_enabled: bool,
    /// The operator's versioned recipe data (JSON, see ADR 0035). Without it every factory
    /// recipe is "unknown" and nothing is forecast for factories.
    pub schematics_file: Option<PathBuf>,
    /// How old a layout may be before it is flagged stale.
    pub stale_after: Duration,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("COLONIES", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("COLONIES", key),
            "expected true or false",
        )),
    }
}

impl ColoniesSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let hours = env.secs_or("COLONIES", "STALE_AFTER_HOURS", 6)?.as_secs();
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            reminders_enabled: flag(env, "REMINDERS_ENABLED", true)?,
            schematics_file: env.opt("COLONIES", "SCHEMATICS_FILE")?.map(PathBuf::from),
            stale_after: Duration::from_secs(hours.saturating_mul(3_600)),
        })
    }
}
