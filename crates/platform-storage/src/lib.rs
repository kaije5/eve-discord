//! SQLite persistence: pool, shared migrations and platform repositories.

mod error;
mod pool;

pub use error::StorageError;
pub use pool::{Database, StorageConfig};
