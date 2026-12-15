use kernel::{ErrorCategory, PortError};
use platform_storage::StorageError;

/// A market-alerts failure. `user_message` is safe to show in Discord; `Display` and `Debug` are
/// for logs and hold no secrets.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum AlertError {
    /// Input the user can correct. The text is shown to the user as is.
    #[error("invalid input: {0}")]
    Validation(String),
    /// No alert with this id belongs to the caller (also for other users' alerts).
    #[error("alert not found for this user")]
    NotFound,
    #[error("alert limit of {0} reached")]
    LimitReached(u32),
    /// The alert exists but is not in a state the action applies to.
    #[error("alert is {0}")]
    WrongState(&'static str),
    #[error("too many commands")]
    RateLimited,
    #[error("storage failure: {0}")]
    Storage(String),
    #[error("dependency failure: {0}")]
    Port(PortError),
    /// Concurrent evaluations kept changing the alert; the job retries.
    #[error("alert changed concurrently too often")]
    Contended,
}

impl AlertError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::Validation(_) | Self::LimitReached(_) | Self::WrongState(_) => {
                ErrorCategory::Validation
            }
            Self::NotFound => ErrorCategory::Authorization,
            Self::RateLimited => ErrorCategory::RateLimited,
            Self::Storage(_) | Self::Contended => ErrorCategory::TransientInfra,
            Self::Port(e) => e.category,
        }
    }

    /// An actionable message that exposes no internals.
    #[must_use]
    pub fn user_message(&self) -> String {
        match self {
            Self::Validation(text) => text.clone(),
            Self::NotFound => {
                "You have no alert with that number. Run /eve-list-alerts to see yours.".into()
            }
            Self::LimitReached(max) => format!(
                "You already have {max} alerts, the most allowed. Delete one with /eve-delete-alert first."
            ),
            Self::WrongState(state) => format!("That alert is {state}, so nothing changed."),
            Self::RateLimited => {
                "You are sending commands too quickly. Wait a minute and try again.".into()
            }
            Self::Port(e) if e.category == ErrorCategory::Validation => {
                "That item or region cannot be watched. Pick both from the suggestions.".into()
            }
            Self::Storage(_) | Self::Port(_) | Self::Contended => {
                "Something went wrong on our side. Please try again in a moment.".into()
            }
        }
    }

    /// The job-system error for this failure.
    #[must_use]
    pub fn into_job_error(self) -> kernel::JobError {
        kernel::JobError::new(self.category(), self.to_string())
    }
}

impl From<StorageError> for AlertError {
    fn from(error: StorageError) -> Self {
        Self::Storage(error.to_string())
    }
}

impl From<sqlx::Error> for AlertError {
    fn from(error: sqlx::Error) -> Self {
        Self::Storage(StorageError::from(error).to_string())
    }
}

impl From<PortError> for AlertError {
    fn from(error: PortError) -> Self {
        Self::Port(error)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn categories_and_messages_hide_internals() {
        let storage = AlertError::Storage("disk I/O at /var/lib/x".into());
        assert_eq!(storage.category(), ErrorCategory::TransientInfra);
        assert!(!storage.user_message().contains("/var"));
        assert_eq!(
            AlertError::NotFound.category(),
            ErrorCategory::Authorization
        );
        let invalid = AlertError::Port(PortError::new(ErrorCategory::Validation, "unknown region"));
        assert!(!invalid.user_message().contains("unknown region"));
        assert_eq!(invalid.category(), ErrorCategory::Validation);
        assert!(AlertError::LimitReached(25).user_message().contains("25"));
    }
}
