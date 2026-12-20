use std::time::Duration;

use kernel::{ErrorCategory, PortError};
use platform_storage::{Database, RetryReason, StorageError};
use thiserror::Error;

/// A market-data failure. Messages are for logs; they hold no secrets.
#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum MarketError {
    #[error("invalid request: {0}")]
    Validation(String),
    #[error("storage failure: {0}")]
    Storage(String),
    /// The transaction lost to a concurrent one and rolled back; see [`retrying`].
    #[error("storage transaction rolled back by a concurrent change: {0}")]
    Concurrent(RetryReason),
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
            Self::Storage(_) | Self::Concurrent(_) => ErrorCategory::TransientInfra,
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
        match error {
            StorageError::Retryable(reason) => Self::Concurrent(reason),
            other => Self::Storage(other.to_string()),
        }
    }
}

impl From<sqlx::Error> for MarketError {
    fn from(error: sqlx::Error) -> Self {
        StorageError::from(error).into()
    }
}

/// Attempts for one transaction that lost a deadlock or serialization race.
const TX_ATTEMPTS: u32 = 4;

/// Runs a whole transaction, again from the start when it lost to a concurrent one.
/// `run` must open its own transaction and contain no external effect.
pub(crate) async fn retrying<T, F, Fut>(db: &Database, mut run: F) -> Result<T, MarketError>
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = Result<T, MarketError>>,
{
    let other = std::sync::Mutex::new(None);
    let out = platform_storage::retry_transaction(db, TX_ATTEMPTS, || {
        let attempt = run();
        let other = &other;
        async move {
            match attempt.await {
                Ok(value) => Ok(value),
                Err(MarketError::Concurrent(reason)) => Err(StorageError::Retryable(reason)),
                Err(error) => {
                    // Not retryable: keep the original error and stop the loop.
                    *other
                        .lock()
                        .unwrap_or_else(std::sync::PoisonError::into_inner) = Some(error);
                    Err(StorageError::NotFound)
                }
            }
        }
    })
    .await;
    match out {
        Ok(value) => Ok(value),
        Err(error) => {
            let kept = other
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .take();
            Err(kept.unwrap_or_else(|| error.into()))
        }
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
