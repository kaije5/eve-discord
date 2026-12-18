use std::time::Duration;

use kernel::ErrorCategory;

/// An ESI failure. Messages hold no response bodies.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum EsiError {
    /// ESI answered 429 or 420; wait `retry_after` when known.
    #[error("ESI rate limit hit")]
    RateLimited { retry_after: Option<Duration> },
    /// The local budget forbids a request now; nothing was sent.
    #[error("ESI request deferred by the local rate budget")]
    Throttled { retry_after: Duration },
    #[error("ESI server error {0}")]
    Server(u16),
    /// 401 or 403: the access token is refused or lacks the scope; the player must reconnect.
    #[error("ESI refused the access token (status {0})")]
    Unauthorized(u16),
    #[error("ESI rejected the request with status {0}")]
    Client(u16),
    #[error("ESI request timed out")]
    Timeout,
    #[error("ESI is unreachable")]
    Transport,
    #[error("ESI response is larger than allowed")]
    TooLarge,
    #[error("ESI response is not usable: {0}")]
    Protocol(String),
    /// The pages of one result did not belong together (the data changed while they were read).
    /// Nothing is kept; a later fetch gets a consistent set.
    #[error("ESI data changed while it was being fetched: {0}")]
    Inconsistent(String),
}

impl EsiError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::RateLimited { .. } | Self::Throttled { .. } => ErrorCategory::RateLimited,
            Self::Server(_) | Self::Timeout | Self::Transport | Self::Inconsistent(_) => {
                ErrorCategory::TransientInfra
            }
            Self::Unauthorized(_) => ErrorCategory::Authentication,
            Self::Client(_) => ErrorCategory::PermanentInfra,
            Self::TooLarge | Self::Protocol(_) => ErrorCategory::UpstreamProtocol,
        }
    }

    /// How long to wait before retrying, when the error says.
    #[must_use]
    pub fn retry_after(&self) -> Option<Duration> {
        match self {
            Self::RateLimited { retry_after } => *retry_after,
            Self::Throttled { retry_after } => Some(*retry_after),
            _ => None,
        }
    }
}
