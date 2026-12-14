use kernel::ErrorCategory;
use thiserror::Error;

/// A storage failure. Messages never include SQL parameters.
#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum StorageError {
    #[error("cannot open database: {0}")]
    Open(String),
    #[error("migration failed: {0}")]
    Migrate(String),
    #[error("database query failed: {0}")]
    Query(String),
    #[error("record conflicts with an existing record")]
    Conflict,
    #[error("record not found")]
    NotFound,
}

impl StorageError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::Query(m) | Self::Open(m)
                if m.contains("locked") || m.contains("busy") || m.contains("I/O") =>
            {
                ErrorCategory::TransientInfra
            }
            _ => ErrorCategory::PermanentInfra,
        }
    }
}

impl From<sqlx::Error> for StorageError {
    fn from(error: sqlx::Error) -> Self {
        match &error {
            sqlx::Error::RowNotFound => Self::NotFound,
            sqlx::Error::Database(db) if db.is_unique_violation() => Self::Conflict,
            sqlx::Error::Io(_) | sqlx::Error::PoolTimedOut => {
                Self::Query(format!("I/O or pool timeout: {error}"))
            }
            _ => Self::Query(error.to_string()),
        }
    }
}
