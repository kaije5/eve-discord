use std::time::Duration;

use super::{ConfigError, Env};

/// Market data and alert defaults.
#[derive(Debug)]
pub struct MarketSection {
    /// Region used when a command omits one (10000002 is The Forge).
    pub default_region_id: u32,
    /// Historical averaging windows users may choose, in days.
    pub supported_periods_days: Vec<u32>,
    /// Observations older than this are stale and never trigger alerts.
    pub freshness_limit: Duration,
    /// Minimum time between notifications for one alert.
    pub alert_cooldown: Duration,
    /// Maximum alerts one user may hold.
    pub max_alerts_per_user: u32,
}

const MAX_PERIOD_DAYS: u32 = 365;

fn parse_periods(raw: &str, key: &str) -> Result<Vec<u32>, ConfigError> {
    let bad = || ConfigError::invalid(key, "expected comma-separated day counts between 1 and 365");
    let mut periods = Vec::new();
    for part in raw.split(',') {
        let days: u32 = part.trim().parse().map_err(|_| bad())?;
        if days == 0 || days > MAX_PERIOD_DAYS {
            return Err(bad());
        }
        periods.push(days);
    }
    Ok(periods)
}

impl MarketSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let supported_periods_days = match env.opt("MARKET", "SUPPORTED_PERIODS_DAYS")? {
            None => vec![7, 14, 30, 90],
            Some(raw) => parse_periods(raw, &Env::key("MARKET", "SUPPORTED_PERIODS_DAYS"))?,
        };
        Ok(Self {
            default_region_id: env.positive_u32_or("MARKET", "DEFAULT_REGION_ID", 10_000_002)?,
            supported_periods_days,
            freshness_limit: env.secs_or("MARKET", "FRESHNESS_LIMIT_SECS", 15 * 60)?,
            alert_cooldown: env.secs_or("MARKET", "ALERT_COOLDOWN_SECS", 30 * 60)?,
            max_alerts_per_user: env.positive_u32_or("MARKET", "MAX_ALERTS_PER_USER", 25)?,
        })
    }
}
