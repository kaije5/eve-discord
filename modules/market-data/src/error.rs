use kernel::{ErrorCategory, PortError};
use platform_storage::StorageError;
use thiserror::Error;

/// A market-data failure. Messages are for logs; they hold no secrets.
#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum MarketError {
    #[error("invalid request: {0}")]
    Validation(String),
    #[error("storage failure: {0}")]
    Storage(String),
    #[error("upstream failure: {message}")]
    Upstream {
        category: ErrorCategory,
        message: String,
    },
}

impl MarketError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::Validation(_) => ErrorCategory::Validation,
            Self::Storage(_) => ErrorCategory::TransientInfra,
            Self::Upstream { category, .. } => *category,
        }
    }
}

impl From<StorageError> for MarketError {
    fn from(error: StorageError) -> Self {
        Self::Storage(error.to_string())
    }
}

impl From<sqlx::Error> for MarketError {
    fn from(error: sqlx::Error) -> Self {
        Self::Storage(StorageError::from(error).to_string())
    }
}

impl From<PortError> for MarketError {
    fn from(error: PortError) -> Self {
        Self::Upstream {
            category: error.category,
            message: error.message,
        }
    }
}

impl From<MarketError> for PortError {
    fn from(error: MarketError) -> Self {
        PortError::new(error.category(), error.to_string())
    }
}
