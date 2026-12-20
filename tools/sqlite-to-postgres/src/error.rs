//! Typed errors. Messages name tables, columns and counts, never row values: the data is
//! private and the tool's output may be pasted into a ticket.

#[derive(Debug, thiserror::Error)]
pub enum ImportError {
    #[error("not implemented")]
    NotImplemented,
    /// The source file cannot be used at all (missing, not SQLite, damaged, live WAL).
    #[error("source rejected: {0}")]
    Source(String),
    /// The applied migration history is not a prefix of the one this build ships.
    #[error("source migration history rejected: {0}")]
    History(String),
    /// A row-level or structural invariant of the upgraded source does not hold.
    #[error("source data check failed: {0}")]
    SourceData(String),
    /// The retained work copy was made from a different source file.
    #[error("work copy belongs to another source: {0}")]
    WorkCopy(String),
    /// The target is not an empty database at the expected migration version.
    #[error("target rejected: {0}")]
    Target(String),
    /// SQLite and PostgreSQL disagree about structure.
    #[error("schema parity failed: {0}")]
    Schema(String),
    /// A value cannot be stored in the PostgreSQL column type.
    #[error("type mismatch in {table}.{column}: {detail}")]
    Type {
        table: String,
        column: String,
        detail: String,
    },
    /// Row counts or content digests differ after loading.
    #[error("verification failed for {table}: {detail}")]
    Verify { table: String, detail: String },
    #[error("database error: {0}")]
    Database(String),
    #[error("filesystem error: {0}")]
    Io(String),
}

impl From<sqlx::Error> for ImportError {
    fn from(e: sqlx::Error) -> Self {
        // Database errors can echo statement parameters and constraint detail. Keep the
        // SQLSTATE and the constraint name, drop the rest.
        match &e {
            sqlx::Error::Database(db) => {
                let code = db.code().map(|c| c.to_string()).unwrap_or_default();
                let constraint = db.constraint().unwrap_or("-");
                ImportError::Database(format!("sqlstate {code}, constraint {constraint}"))
            }
            sqlx::Error::Io(_) | sqlx::Error::Tls(_) | sqlx::Error::Configuration(_) => {
                ImportError::Database("connection failed".into())
            }
            other => ImportError::Database(other.to_string()),
        }
    }
}

impl From<sqlx::migrate::MigrateError> for ImportError {
    fn from(e: sqlx::migrate::MigrateError) -> Self {
        ImportError::History(e.to_string())
    }
}

impl From<std::io::Error> for ImportError {
    fn from(e: std::io::Error) -> Self {
        ImportError::Io(e.kind().to_string())
    }
}
