use super::{ConfigError, Env};

/// Stock (P03, ADR 0030). Off by default: no stock routes, no asset source, no reservations.
#[derive(Debug)]
pub struct InventorySection {
    /// Serves the stock routes and erases stock with its workspace. Needs web sign-in, because
    /// stock is managed from a signed-in browser. ESI asset sync additionally needs grants.
    pub enabled: bool,
    /// Accepts new reservations. Turning it off refuses new ones and keeps existing ones.
    pub reservations_enabled: bool,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("INVENTORY", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("INVENTORY", key),
            "expected true or false",
        )),
    }
}

impl InventorySection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            reservations_enabled: flag(env, "RESERVATIONS_ENABLED", true)?,
        })
    }
}
