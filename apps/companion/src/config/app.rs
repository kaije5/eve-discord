use std::net::SocketAddr;
use std::time::Duration;

use observability::LogFormat;
use url::Url;

use super::{ConfigError, Env};

/// Deployment environment.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Environment {
    /// Local development; plain `http` URLs are allowed.
    Development,
    /// Automated tests.
    Test,
    /// Production; public URLs must use `https`.
    Production,
}

/// HTTP server, logging and shutdown settings.
#[derive(Debug)]
pub struct AppSection {
    /// Deployment environment.
    pub environment: Environment,
    /// Address the HTTP server binds to.
    pub bind_addr: SocketAddr,
    /// Externally reachable base URL (used to build the OAuth callback).
    pub public_base_url: Url,
    /// Log output format.
    pub log_format: LogFormat,
    /// Lowercase log level name.
    pub log_level: String,
    /// How long shutdown waits for in-flight work.
    pub shutdown_timeout: Duration,
}

/// Parses an absolute `http` or `https` URL. In production only `https` is accepted.
pub(super) fn parse_public_url(
    key: String,
    raw: &str,
    environment: Environment,
) -> Result<Url, ConfigError> {
    let url = Url::parse(raw)
        .map_err(|_| ConfigError::invalid(key.clone(), "expected an absolute URL"))?;
    if url.host_str().is_none() {
        return Err(ConfigError::invalid(
            key,
            "expected an absolute URL with a host",
        ));
    }
    match (url.scheme(), environment) {
        ("https", _) | ("http", Environment::Development | Environment::Test) => Ok(url),
        ("http", Environment::Production) => Err(ConfigError::invalid(
            key,
            "production requires an https URL",
        )),
        _ => Err(ConfigError::invalid(key, "expected an http or https URL")),
    }
}

impl AppSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        // Required on purpose: a forgotten value must not silently relax the https rules.
        let environment = match env.required("APP", "ENVIRONMENT")? {
            "development" => Environment::Development,
            "test" => Environment::Test,
            "production" => Environment::Production,
            _ => {
                return Err(ConfigError::invalid(
                    Env::key("APP", "ENVIRONMENT"),
                    "expected development, test or production",
                ))
            }
        };
        let bind_addr = env.parse_or(
            "APP",
            "BIND_ADDR",
            "an address such as 127.0.0.1:8080",
            SocketAddr::from(([127, 0, 0, 1], 8080)),
        )?;
        let public_base_url = parse_public_url(
            Env::key("APP", "PUBLIC_BASE_URL"),
            env.required("APP", "PUBLIC_BASE_URL")?,
            environment,
        )?;
        let log_format = match env.opt("APP", "LOG_FORMAT")? {
            None | Some("json") => LogFormat::Json,
            Some("pretty") => LogFormat::Pretty,
            Some(_) => {
                return Err(ConfigError::invalid(
                    Env::key("APP", "LOG_FORMAT"),
                    "expected json or pretty",
                ))
            }
        };
        let log_level = match env.opt("APP", "LOG_LEVEL")? {
            None => "info".to_owned(),
            Some(raw) => {
                observability::parse_level(raw).map_err(|_| {
                    ConfigError::invalid(
                        Env::key("APP", "LOG_LEVEL"),
                        "expected trace, debug, info, warn or error",
                    )
                })?;
                raw.to_ascii_lowercase()
            }
        };
        let shutdown_timeout = env.secs_or("APP", "SHUTDOWN_TIMEOUT_SECS", 30)?;
        Ok(Self {
            environment,
            bind_addr,
            public_base_url,
            log_format,
            log_level,
            shutdown_timeout,
        })
    }
}
