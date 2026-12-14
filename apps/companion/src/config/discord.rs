use secrecy::SecretString;

use super::{ConfigError, Env};

/// Discord application settings.
#[derive(Debug)]
pub struct DiscordSection {
    /// Discord application ID (a snowflake, stored as `u64`).
    pub application_id: u64,
    /// Bot token. Redacted in `Debug`.
    pub bot_token: SecretString,
    /// Optional guild for instant command registration during development.
    pub dev_guild_id: Option<u64>,
}

impl DiscordSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let application_id = parse_snowflake(
            env,
            "APPLICATION_ID",
            env.required("DISCORD", "APPLICATION_ID")?,
        )?;
        let bot_token = env.secret("DISCORD", "BOT_TOKEN")?;
        let dev_guild_id = match env.opt("DISCORD", "DEV_GUILD_ID")? {
            None => None,
            Some(raw) => Some(parse_snowflake(env, "DEV_GUILD_ID", raw)?),
        };
        Ok(Self {
            application_id,
            bot_token,
            dev_guild_id,
        })
    }
}

fn parse_snowflake(_env: &Env, name: &str, raw: &str) -> Result<u64, ConfigError> {
    match raw.parse::<u64>() {
        Ok(id) if id != 0 => Ok(id),
        _ => Err(ConfigError::invalid(
            Env::key("DISCORD", name),
            "expected a non-zero unsigned 64-bit integer",
        )),
    }
}
