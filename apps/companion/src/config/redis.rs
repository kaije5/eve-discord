use std::time::Duration;

use secrecy::{ExposeSecret, SecretString};

use super::{ConfigError, Env};

/// Redis settings.
#[derive(Debug)]
pub struct RedisSection {
    /// Redis URL, which may embed a password. Redacted in `Debug`.
    pub url: SecretString,
    /// Prefix for every key and stream, so environments never collide.
    pub key_namespace: String,
    /// Approximate maximum length of each job stream.
    pub stream_max_len: u64,
    /// Maximum attempts for Redis operations before surfacing an error.
    pub retry_max_attempts: u32,
    /// Lifetime of a lease before it expires if not renewed.
    pub lease_ttl: Duration,
}

impl RedisSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let url = env.secret("REDIS", "URL")?;
        let scheme_ok = {
            let raw = url.expose_secret();
            raw.starts_with("redis://") || raw.starts_with("rediss://")
        };
        if !scheme_ok {
            return Err(ConfigError::invalid(
                Env::key("REDIS", "URL"),
                "expected a redis:// or rediss:// URL",
            ));
        }
        Ok(Self {
            url,
            key_namespace: env
                .opt("REDIS", "KEY_NAMESPACE")?
                .unwrap_or("eve")
                .to_owned(),
            stream_max_len: env.positive_or("REDIS", "STREAM_MAX_LEN", 10_000)?,
            retry_max_attempts: env.positive_u32_or("REDIS", "RETRY_MAX_ATTEMPTS", 5)?,
            lease_ttl: env.secs_or("REDIS", "LEASE_TTL_SECS", 60)?,
        })
    }
}
