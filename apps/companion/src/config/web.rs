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
    /// Browser sign-in starts allowed per minute from one client address.
    pub sign_in_per_address_per_minute: u32,
    /// Proxies whose `X-Forwarded-For` is believed when naming the client of a sign-in start.
    /// Empty by default: the address of the connection is used and the header is ignored.
    pub trusted_proxies: ::accounts::TrustedProxies,
}

/// Most proxy entries accepted; a deployment has one or two.
const MAX_TRUSTED_PROXIES: usize = 16;

fn parse_trusted_proxies(raw: Option<&str>) -> Result<::accounts::TrustedProxies, ConfigError> {
    let key = Env::key("WEB", "TRUSTED_PROXIES");
    let Some(raw) = raw.map(str::trim).filter(|raw| !raw.is_empty()) else {
        return Ok(::accounts::TrustedProxies::default());
    };
    let entries: Vec<&str> = raw.split(',').map(str::trim).collect();
    if entries.len() > MAX_TRUSTED_PROXIES {
        return Err(ConfigError::invalid(key, "expected at most 16 entries"));
    }
    let mut cidrs = Vec::with_capacity(entries.len());
    for entry in entries {
        let cidr: ::accounts::Cidr = entry.parse().map_err(|_| {
            ConfigError::invalid(
                key.clone(),
                "expected comma-separated IP addresses or CIDR ranges such as 10.0.0.0/8",
            )
        })?;
        if cidr.is_catch_all() {
            return Err(ConfigError::invalid(
                key,
                "must not trust every address: a client could then choose its own",
            ));
        }
        cidrs.push(cidr);
    }
    Ok(cidrs.into_iter().collect())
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
        let sign_in_per_address_per_minute =
            env.positive_u32_or("WEB", "SIGN_IN_PER_ADDRESS_PER_MINUTE", 20)?;
        let trusted_proxies = parse_trusted_proxies(env.opt("WEB", "TRUSTED_PROXIES")?)?;
        Ok(Self {
            enabled,
            session_ttl,
            assets_dir,
            sign_in_per_address_per_minute,
            trusted_proxies,
        })
    }
}
