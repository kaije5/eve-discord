//! Inventory failures. Messages hold no stock data.

use platform_storage::StorageError;

#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum InventoryError {
    #[error("storage failure: {0}")]
    Storage(String),
    #[error("value out of range: {0}")]
    Range(&'static str),
    /// A request the caller can fix; the text is safe to show.
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    /// The row changed since the caller read it, or the entry already exists.
    #[error("the entry changed or already exists")]
    Conflict,
}

impl From<sqlx::Error> for InventoryError {
    fn from(e: sqlx::Error) -> Self {
        Self::Storage(e.to_string())
    }
}

impl From<StorageError> for InventoryError {
    fn from(e: StorageError) -> Self {
        Self::Storage(e.to_string())
    }
}
