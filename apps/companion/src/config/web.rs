use std::path::PathBuf;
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
    /// Directory with the built web shell (`apps/web/dist`), read once at start when web is
    /// enabled. Relative paths are relative to the working directory.
    pub assets_dir: PathBuf,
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
        let assets_dir = env
            .opt("WEB", "ASSETS_DIR")?
            .map_or_else(|| PathBuf::from("web"), PathBuf::from);
        Ok(Self {
            enabled,
            session_ttl,
            assets_dir,
        })
    }
}
