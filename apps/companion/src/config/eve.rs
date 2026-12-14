use std::time::Duration;

use secrecy::SecretString;
use url::Url;

use super::app::parse_public_url;
use super::{ConfigError, Env, Environment};

/// EVE SSO and ESI settings.
#[derive(Debug)]
pub struct EveSection {
    /// EVE developer application client ID.
    pub client_id: String,
    /// EVE developer application client secret. Redacted in `Debug`.
    pub client_secret: SecretString,
    /// OAuth redirect URI registered with the EVE application.
    pub redirect_uri: Url,
    /// ESI base URL.
    pub esi_base_url: Url,
    /// `User-Agent` sent on ESI requests; add contact details in deployment.
    pub user_agent: String,
    /// Value of the `X-Compatibility-Date` header (`YYYY-MM-DD`).
    pub compatibility_date: String,
    /// Timeout for ESI and SSO requests.
    pub request_timeout: Duration,
}

fn is_calendar_shaped(date: &str) -> bool {
    let bytes = date.as_bytes();
    if bytes.len() != 10 || bytes[4] != b'-' || bytes[7] != b'-' {
        return false;
    }
    let digits_ok = bytes
        .iter()
        .enumerate()
        .all(|(i, b)| i == 4 || i == 7 || b.is_ascii_digit());
    let month: u32 = date[5..7].parse().unwrap_or(0);
    let day: u32 = date[8..10].parse().unwrap_or(0);
    digits_ok && (1..=12).contains(&month) && (1..=31).contains(&day)
}

impl EveSection {
    pub(super) fn load(env: &Env, environment: Environment) -> Result<Self, ConfigError> {
        let client_id = env.required("EVE", "CLIENT_ID")?.to_owned();
        let client_secret = env.secret("EVE", "CLIENT_SECRET")?;
        let redirect_uri = parse_public_url(
            Env::key("EVE", "REDIRECT_URI"),
            env.required("EVE", "REDIRECT_URI")?,
            environment,
        )?;
        let esi_base_url = parse_public_url(
            Env::key("EVE", "ESI_BASE_URL"),
            env.opt("EVE", "ESI_BASE_URL")?
                .unwrap_or("https://esi.evetech.net"),
            environment,
        )?;
        let user_agent = env
            .opt("EVE", "USER_AGENT")?
            .map(str::to_owned)
            .unwrap_or_else(|| format!("eve-companion/{}", env!("CARGO_PKG_VERSION")));
        let compatibility_date = env
            .opt("EVE", "COMPATIBILITY_DATE")?
            .unwrap_or("2026-12-01")
            .to_owned();
        if !is_calendar_shaped(&compatibility_date) {
            return Err(ConfigError::invalid(
                Env::key("EVE", "COMPATIBILITY_DATE"),
                "expected a date in YYYY-MM-DD form",
            ));
        }
        let request_timeout = env.secs_or("EVE", "REQUEST_TIMEOUT_SECS", 30)?;
        Ok(Self {
            client_id,
            client_secret,
            redirect_uri,
            esi_base_url,
            user_agent,
            compatibility_date,
            request_timeout,
        })
    }
}
