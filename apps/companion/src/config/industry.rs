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
    /// L01 (ADR 0038): keeps the SDE manufacturing recipe snapshot current. Public data.
    pub sde_recipes_enabled: bool,
    /// L01: refreshes system cost indices and adjusted prices hourly. Public data.
    pub cost_data_enabled: bool,
    /// L01: registers the `industry` sync source (blueprints and jobs). Needs grants.
    pub esi_sync_enabled: bool,
    /// L01: registers the `industry_skills` sync source (skills and standings). Needs grants.
    pub skills_enabled: bool,
    /// The formula version the owner has checked against the in-game install dialog. Empty until
    /// then, which keeps the "formula not yet checked in game" label on every figure.
    pub formula_checked_version: String,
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

/// A version label: up to 32 letters, digits, `-` and `.`. Empty means "not checked".
fn version(env: &Env) -> Result<String, ConfigError> {
    let text = env
        .opt("INDUSTRY", "FORMULA_CHECKED_VERSION")?
        .unwrap_or("");
    let ok = text.len() <= 32
        && text
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '.');
    if ok {
        Ok(text.to_owned())
    } else {
        Err(ConfigError::invalid(
            Env::key("INDUSTRY", "FORMULA_CHECKED_VERSION"),
            "expected up to 32 letters, digits, '-' or '.'",
        ))
    }
}

impl IndustrySection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            enabled: flag(env, "ENABLED", false)?,
            plans_enabled: flag(env, "PLANS_ENABLED", true)?,
            sde_recipes_enabled: flag(env, "SDE_RECIPES_ENABLED", false)?,
            cost_data_enabled: flag(env, "COST_DATA_ENABLED", false)?,
            esi_sync_enabled: flag(env, "ESI_SYNC_ENABLED", false)?,
            skills_enabled: flag(env, "SKILLS_ENABLED", false)?,
            formula_checked_version: version(env)?,
        })
    }
}
