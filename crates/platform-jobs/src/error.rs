use kernel::ErrorCategory;
use platform_storage::StorageError;
use thiserror::Error;

/// A job-system failure. Messages never contain the Redis URL or any secret.
#[derive(Debug, Error)]
pub enum JobsError {
    #[error("redis error: {0}")]
    Redis(String),
    /// The stream or its consumer group is gone: Redis lost its data while running.
    #[error("redis consumer group missing")]
    NoGroup,
    #[error("job codec error: {0}")]
    Codec(String),
    #[error(transparent)]
    Storage(#[from] StorageError),
    #[error("invalid jobs configuration: {0}")]
    Config(String),
}

impl JobsError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::Redis(_) | Self::NoGroup => ErrorCategory::TransientInfra,
            Self::Storage(e) => e.category(),
            Self::Codec(_) => ErrorCategory::UpstreamProtocol,
            Self::Config(_) => ErrorCategory::Configuration,
        }
    }
}

impl From<redis::RedisError> for JobsError {
    fn from(error: redis::RedisError) -> Self {
        if error.code() == Some("NOGROUP") {
            return Self::NoGroup;
        }
        // Only the error kind: the full text may echo connection details.
        Self::Redis(format!("{:?}", error.kind()))
    }
}
