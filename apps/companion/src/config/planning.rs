use super::{ConfigError, Env};

/// Production planner (P08, ADR 0037). Off by default: nothing is planned or suggested.
#[derive(Debug)]
pub struct PlanningSection {
    /// Builds the planning service. Needs industry and colonies. Goals saved earlier are erased
    /// with their workspace even when this is off.
    pub enabled: bool,
    /// Writes pickup and shopping suggestions. Off closes open suggestions and refuses to
    /// commit one; goals, receipts, plan links and exports keep working and committed
    /// suggestions are never touched.
    pub suggestions_enabled: bool,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("PLANNING", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("PLANNING", key),
            "expected true or false",
        )),
    }
}

impl PlanningSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            suggestions_enabled: flag(env, "SUGGESTIONS_ENABLED", true)?,
        })
    }
}
