use std::time::Duration;

use super::{ConfigError, Env};

/// Longest browser session accepted: a week. The default is half a day, and use never extends it.
const MAX_SESSION_SECS: u64 = 7 * 24 * 3600;

/// Browser sign-in and the `/api/v1` routes (ADR 0028). Off by default: the Discord bot works
/// without them.
#[derive(Debug)]
pub struct WebSection {
    /// Serves the browser sign-in routes. Requires the EVE callback on the public origin.
    pub enabled: bool,
    /// Absolute lifetime of a browser session.
    pub session_ttl: Duration,
}

impl WebSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let enabled = match env.opt("WEB", "ENABLED")? {
            None | Some("false") => false,
            Some("true") => true,
            Some(_) => {
                return Err(ConfigError::invalid(
                    Env::key("WEB", "ENABLED"),
                    "expected true or false",
                ))
            }
        };
        let session_ttl = env.secs_or("WEB", "SESSION_TTL_SECS", 12 * 3600)?;
        if session_ttl.as_secs() > MAX_SESSION_SECS {
            return Err(ConfigError::invalid(
                Env::key("WEB", "SESSION_TTL_SECS"),
                "must not exceed 604800 (seven days)",
            ));
        }
        Ok(Self {
            enabled,
            session_ttl,
        })
    }
}
