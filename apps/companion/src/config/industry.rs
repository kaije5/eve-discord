use super::{ConfigError, Env};

/// Manufacturing plans (P07, ADR 0034). Off by default: nothing is served and no job is planned.
#[derive(Debug)]
pub struct IndustrySection {
    /// Builds the industry service. Needs inventory, because a plan reserves its inputs. Plans
    /// saved earlier are erased with their workspace even when this is off.
    pub enabled: bool,
    /// Accepts new plans. Off freezes planning: installing, delivering, cancelling and reading
    /// still work and no installed input is ever released.
    pub plans_enabled: bool,
}

fn flag(env: &Env, key: &str, default: bool) -> Result<bool, ConfigError> {
    match env.opt("INDUSTRY", key)? {
        None => Ok(default),
        Some("true") => Ok(true),
        Some("false") => Ok(false),
        Some(_) => Err(ConfigError::invalid(
            Env::key("INDUSTRY", key),
            "expected true or false",
        )),
    }
}

impl IndustrySection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            plans_enabled: flag(env, "PLANS_ENABLED", true)?,
        })
    }
}
