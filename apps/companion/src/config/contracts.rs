use super::{ConfigError, Env};

/// Obligations (P04, ADR 0031). Off by default: no obligation routes, no contract source, no
/// reminders.
#[derive(Debug)]
pub struct ContractsSection {
    /// Serves the obligation routes and erases obligations with their workspace. Needs web
    /// sign-in, because obligations are managed from a signed-in browser. Importing ESI
    /// contracts additionally needs grants.
    pub enabled: bool,
    /// Registers the contracts sync source. Turning it off keeps stored obligations readable
    /// and stops new imports.
    pub imports_enabled: bool,
    /// Sends deadline reminders. Independent of imports.
    pub reminders_enabled: bool,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("CONTRACTS", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("CONTRACTS", key),
            "expected true or false",
        )),
    }
}

impl ContractsSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            imports_enabled: flag(env, "IMPORTS_ENABLED", true)?,
            reminders_enabled: flag(env, "REMINDERS_ENABLED", true)?,
        })
    }
}
