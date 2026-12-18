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

/// Decodes base64 of exactly 32 bytes. The error names the key and never the value.
fn decode_key(name: &str, raw: &str) -> Result<[u8; 32], ConfigError> {
    let invalid = || {
        ConfigError::invalid(
            Env::key("SECURITY", name),
            "expected base64 of exactly 32 bytes",
        )
    };
    let decoded = STANDARD.decode(raw).map_err(|_| invalid())?;
    decoded.try_into().map_err(|_| invalid())
}

/// Encryption and authentication limits.
#[derive(Debug)]
pub struct SecuritySection {
    /// Key for encrypting stored credentials; supplied as base64 of exactly 32 bytes.
    pub encryption_key: EncryptionKey,
    /// The key before a rotation, used only to read what it sealed (ADR 0029). Absent outside a
    /// rotation. Never equal to `encryption_key`.
    pub previous_encryption_key: Option<EncryptionKey>,
    /// How long an OAuth state value stays valid.
    pub oauth_state_ttl: Duration,
    /// Maximum commands one user may run per minute.
    pub command_rate_limit_per_minute: u32,
}

impl SecuritySection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let bytes = decode_key(
            "ENCRYPTION_KEY",
            env.required("SECURITY", "ENCRYPTION_KEY")?,
        )?;
        let previous = match env.opt("SECURITY", "ENCRYPTION_KEY_PREVIOUS")? {
            None => None,
            Some(raw) => {
                let previous = decode_key("ENCRYPTION_KEY_PREVIOUS", raw)?;
                if previous == bytes {
                    return Err(ConfigError::invalid(
                        Env::key("SECURITY", "ENCRYPTION_KEY_PREVIOUS"),
                        "must differ from ENCRYPTION_KEY",
                    ));
                }
                Some(EncryptionKey(SecretBox::new(Box::new(previous))))
            }
        };
        Ok(Self {
            encryption_key: EncryptionKey(SecretBox::new(Box::new(bytes))),
            previous_encryption_key: previous,
            oauth_state_ttl: env.secs_or("SECURITY", "OAUTH_STATE_TTL_SECS", 10 * 60)?,
            command_rate_limit_per_minute: env.positive_u32_or(
                "SECURITY",
                "COMMAND_RATE_LIMIT_PER_MINUTE",
                30,
            )?,
        })
    }
}
