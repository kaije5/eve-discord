use super::{ConfigError, Env};

/// Financial review (P09, ADR 0036). Off by default: no finance routes, no wallet source.
#[derive(Debug)]
pub struct FinanceSection {
    /// Serves the finance routes and erases finance records with their workspace. Needs web
    /// sign-in, because records are managed from a signed-in browser. Importing the wallet
    /// additionally needs grants.
    pub enabled: bool,
    /// Registers the wallet sync source. Turning it off stops new imports and new consent while
    /// manual records stay fully usable; imported rows stay readable until the grant is
    /// disconnected, the character is removed or the workspace is deleted.
    pub imports_enabled: bool,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("FINANCE", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("FINANCE", key),
            "expected true or false",
        )),
    }
}

impl FinanceSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            imports_enabled: flag(env, "IMPORTS_ENABLED", true)?,
        })
    }
}
