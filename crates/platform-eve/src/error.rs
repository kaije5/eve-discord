use kernel::ErrorCategory;

/// An SSO failure. `Display` and `Debug` never contain response bodies, codes, tokens or secrets.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum SsoError {
    /// The network call failed or timed out.
    #[error("EVE SSO is unreachable: {0}")]
    Transport(&'static str),
    /// The metadata document is missing, malformed or untrustworthy.
    #[error("EVE SSO metadata rejected: {0}")]
    Metadata(&'static str),
    /// The token endpoint answered with an error status.
    #[error("EVE SSO token endpoint returned status {status}")]
    TokenRejected { status: u16 },
    /// EVE refused a refresh token (`invalid_grant`): the player must grant access again.
    #[error("EVE SSO rejected the stored grant")]
    GrantRejected,
    /// The token failed validation; the reason is a fixed phrase.
    #[error("EVE SSO token is not valid: {0}")]
    InvalidToken(&'static str),
    /// The signing keys could not be fetched or used.
    #[error("EVE SSO signing keys unavailable: {0}")]
    Jwks(&'static str),
    /// A response had an unexpected shape.
    #[error("EVE SSO returned an unexpected response: {0}")]
    UpstreamProtocol(&'static str),
    /// The operating system could not supply random bytes.
    #[error("no secure randomness available")]
    Randomness,
}

impl SsoError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::Transport(_) | Self::Randomness => ErrorCategory::TransientInfra,
            Self::Metadata(_) | Self::UpstreamProtocol(_) | Self::Jwks(_) => {
                ErrorCategory::UpstreamProtocol
            }
            Self::TokenRejected { status } if *status == 429 => ErrorCategory::RateLimited,
            Self::TokenRejected { status } if *status >= 500 => ErrorCategory::TransientInfra,
            Self::TokenRejected { .. } | Self::InvalidToken(_) | Self::GrantRejected => {
                ErrorCategory::Authentication
            }
        }
    }

    /// Text safe to show a Discord user or a callback page.
    #[must_use]
    pub fn user_message(&self) -> &'static str {
        match self.category() {
            ErrorCategory::Authentication => {
                "EVE did not accept this login. Run /eve-login again to start over."
            }
            _ => "EVE login is not available right now. Please try /eve-login again in a few minutes.",
        }
    }
}
