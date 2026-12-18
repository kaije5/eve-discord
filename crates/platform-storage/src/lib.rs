//! SQLite persistence: pool, shared migrations and platform repositories.

pub mod backup;
pub mod due;
mod error;
pub mod executions;
pub mod monitoring;
pub mod outbox;
mod pool;
pub mod retention;
pub mod schedule;

pub use error::StorageError;
pub use pool::{Database, StorageConfig};

/// A SQLite connection, as seen through a transaction. Producers pass `&mut *tx` to repositories.
pub type Connection = sqlx::SqliteConnection;
/// An open SQLite transaction.
pub type Tx<'a> = sqlx::Transaction<'a, sqlx::Sqlite>;
