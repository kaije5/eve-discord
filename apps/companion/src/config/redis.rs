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

/// Checks scheme, host and port. The returned reason never contains any part of the URL, which
/// may embed a password.
fn validate_url(raw: &str) -> Result<(), &'static str> {
    const EXPECTED: &str =
        "expected a redis:// or rediss:// URL with a host and an optional numeric port";
    let parsed = url::Url::parse(raw).map_err(|_| EXPECTED)?;
    let scheme_ok = matches!(parsed.scheme(), "redis" | "rediss");
    let host_ok = parsed.host_str().is_some_and(|host| !host.is_empty());
    if scheme_ok && host_ok {
        Ok(())
    } else {
        Err(EXPECTED)
    }
}

impl RedisSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let url = env.secret("REDIS", "URL")?;
        validate_url(url.expose_secret())
            .map_err(|reason| ConfigError::invalid(Env::key("REDIS", "URL"), reason))?;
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
