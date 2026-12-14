use std::time::Duration;

use base64::{engine::general_purpose::STANDARD, Engine};
use secrecy::{ExposeSecret, SecretBox};

use super::{ConfigError, Env};

/// 32-byte key for authenticated encryption of stored credentials. Redacted in `Debug`.
#[derive(Debug)]
pub struct EncryptionKey(SecretBox<[u8; 32]>);

impl EncryptionKey {
    /// The raw key bytes. Call only where the key is used.
    pub fn expose(&self) -> &[u8; 32] {
        self.0.expose_secret()
    }
}

/// Encryption and authentication limits.
#[derive(Debug)]
pub struct SecuritySection {
    /// Key for encrypting stored credentials; supplied as base64 of exactly 32 bytes.
    pub encryption_key: EncryptionKey,
    /// How long an OAuth state value stays valid.
    pub oauth_state_ttl: Duration,
    /// Maximum commands one user may run per minute.
    pub command_rate_limit_per_minute: u32,
}

impl SecuritySection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let key = Env::key("SECURITY", "ENCRYPTION_KEY");
        let invalid = || ConfigError::invalid(key.clone(), "expected base64 of exactly 32 bytes");
        let decoded = STANDARD
            .decode(env.required("SECURITY", "ENCRYPTION_KEY")?)
            .map_err(|_| invalid())?;
        let bytes: [u8; 32] = decoded.try_into().map_err(|_| invalid())?;
        Ok(Self {
            encryption_key: EncryptionKey(SecretBox::new(Box::new(bytes))),
            oauth_state_ttl: env.secs_or("SECURITY", "OAUTH_STATE_TTL_SECS", 10 * 60)?,
            command_rate_limit_per_minute: env.positive_u32_or(
                "SECURITY",
                "COMMAND_RATE_LIMIT_PER_MINUTE",
                30,
            )?,
        })
    }
}
