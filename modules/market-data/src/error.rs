use std::time::Duration;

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
        retry_after: Option<Duration>,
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

impl MarketError {
    /// The job-system error for this failure, keeping any `retry_after`.
    #[must_use]
    pub fn into_job_error(self) -> kernel::JobError {
        let retry_after = match &self {
            Self::Upstream { retry_after, .. } => *retry_after,
            _ => None,
        };
        let error = kernel::JobError::new(self.category(), self.to_string());
        match retry_after {
            Some(after) => error.with_retry_after(after),
            None => error,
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
            retry_after: None,
        }
    }
}

impl From<MarketError> for PortError {
    fn from(error: MarketError) -> Self {
        PortError::new(error.category(), error.to_string())
    }
}
