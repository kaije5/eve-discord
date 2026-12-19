//! PostgreSQL persistence: pool, migrations and platform repositories (ADR 0033).
//!
//! Read-modify-write code locks a stable parent row first (`SELECT ... FOR UPDATE`), takes
//! locks in one order, and runs short transactions through [`retry_transaction`] when the whole
//! transaction is free of external effects.

pub mod backup;
pub mod due;
mod error;
pub mod executions;
pub mod monitoring;
pub mod outbox;
mod pool;
pub mod retention;
mod retry;
pub mod schedule;
#[cfg(feature = "testing")]
pub mod testing;

pub use error::{RetryReason, StorageError};
pub use pool::{Database, LockStats, StorageConfig};
pub use retry::retry_transaction;

/// A PostgreSQL connection, as seen through a transaction. Producers pass `&mut *tx` to repositories.
pub type Connection = sqlx::PgConnection;
/// An open PostgreSQL transaction.
pub type Tx<'a> = sqlx::Transaction<'a, sqlx::Postgres>;
