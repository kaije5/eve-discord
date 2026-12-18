use kernel::ErrorCategory;
use thiserror::Error;

/// A storage failure. Messages never include SQL parameters, row values, hosts or credentials.
#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum StorageError {
    #[error("cannot open database: {0}")]
    Open(String),
    #[error("migration failed: {0}")]
    Migrate(String),
    #[error("database query failed: {0}")]
    Query(String),
    /// A unique constraint rejected the write.
    #[error("record conflicts with an existing record")]
    Conflict,
    #[error("record not found")]
    NotFound,
    /// The transaction lost to a concurrent one (serialization failure or deadlock) or gave up
    /// waiting for a lock. Nothing was committed. A caller may run the whole transaction again
    /// when it has no external effect; see [`crate::retry_transaction`].
    #[error("database transaction was rolled back by a concurrent change: {0}")]
    Retryable(RetryReason),
}

/// Why a transaction may be run again.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RetryReason {
    SerializationFailure,
    Deadlock,
    LockTimeout,
}

impl std::fmt::Display for RetryReason {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::SerializationFailure => "serialization failure",
            Self::Deadlock => "deadlock detected",
            Self::LockTimeout => "lock wait timed out",
        })
    }
}

impl StorageError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::Retryable(_) => ErrorCategory::TransientInfra,
            Self::Query(m) | Self::Open(m)
                if m.contains("connection")
                    || m.contains("timed out")
                    || m.contains("unavailable")
                    || m.contains("too many") =>
            {
                ErrorCategory::TransientInfra
            }
            _ => ErrorCategory::PermanentInfra,
        }
    }

    /// Whether the same transaction may succeed when it runs again.
    #[must_use]
    pub fn is_retryable(&self) -> bool {
        matches!(self, Self::Retryable(_))
    }

    /// Classifies a failure to connect or migrate. Never echoes the server's text, which can
    /// name hosts, users or databases.
    pub(crate) fn from_connect(error: &sqlx::Error) -> Self {
        let text = match error {
            sqlx::Error::Configuration(_) => "database configuration is invalid",
            sqlx::Error::Tls(_) => "TLS negotiation with the database failed",
            sqlx::Error::Io(_) | sqlx::Error::PoolTimedOut => {
                "database connection failed or timed out"
            }
            sqlx::Error::Database(db) => match db.code().as_deref() {
                Some("28P01" | "28000") => "database authentication failed",
                Some("3D000") => "database not found",
                Some("53300") => "database has too many connections",
                Some("57P03") => "database is unavailable (starting up)",
                _ => "database refused the connection",
            },
            _ => "database connection failed",
        };
        Self::Open(text.to_owned())
    }
}

impl From<sqlx::Error> for StorageError {
    fn from(error: sqlx::Error) -> Self {
        match &error {
            sqlx::Error::RowNotFound => Self::NotFound,
            sqlx::Error::Database(db) => match db.code().as_deref() {
                Some("23505") => Self::Conflict,
                Some("40001") => Self::Retryable(RetryReason::SerializationFailure),
                Some("40P01") => Self::Retryable(RetryReason::Deadlock),
                Some("55P03") => Self::Retryable(RetryReason::LockTimeout),
                Some("57014") => Self::Query("statement timed out".into()),
                Some("53300") => Self::Query("database has too many connections".into()),
                Some("57P01" | "57P02" | "57P03") => Self::Query("database is unavailable".into()),
                // The message names the violated constraint, never the offending values: the
                // row detail is a separate field this crate does not read.
                _ => Self::Query(db.message().to_owned()),
            },
            sqlx::Error::Io(_) => Self::Query("database connection lost".into()),
            sqlx::Error::PoolTimedOut => {
                Self::Query("timed out waiting for a database connection".into())
            }
            sqlx::Error::Tls(_) => Self::Query("database TLS failure".into()),
            _ => Self::Query(error.to_string()),
        }
    }
}
