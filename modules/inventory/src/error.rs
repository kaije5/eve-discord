//! Inventory failures. Messages hold no stock data.

use platform_storage::StorageError;

#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum InventoryError {
    #[error("storage failure: {0}")]
    Storage(String),
    #[error("value out of range: {0}")]
    Range(&'static str),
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
