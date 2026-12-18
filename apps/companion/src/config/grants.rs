use super::{ConfigError, Env};

/// Retained EVE permissions (ADR 0029). Off by default: login keeps no token and the app
/// behaves exactly as before.
#[derive(Debug)]
pub struct GrantsSection {
    /// Serves the grant routes and keeps refresh tokens, encrypted. Requires web sign-in,
    /// because a permission is granted by a signed-in browser.
    pub enabled: bool,
}

impl GrantsSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let enabled = match env.opt("GRANTS", "ENABLED")? {
            None | Some("false") => false,
            Some("true") => true,
            Some(_) => {
                return Err(ConfigError::invalid(
                    Env::key("GRANTS", "ENABLED"),
                    "expected true or false",
                ))
            }
        };
        Ok(Self { enabled })
    }
}
