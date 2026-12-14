//! Configuration errors. Messages name the key and never include the offending value.

/// A configuration problem found at startup.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ConfigError {
    /// A required key is absent or empty.
    #[error("missing required configuration key {key}")]
    Missing {
        /// Full environment variable name.
        key: String,
    },
    /// A key is present but its value is not acceptable.
    #[error("invalid configuration key {key}: {reason}")]
    Invalid {
        /// Full environment variable name.
        key: String,
        /// Why the value was rejected; never contains the value.
        reason: String,
    },
}

impl ConfigError {
    pub(crate) fn invalid(key: impl Into<String>, reason: impl Into<String>) -> Self {
        Self::Invalid {
            key: key.into(),
            reason: reason.into(),
        }
    }
}
