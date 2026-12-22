//! Finance module (P09): what the pilot paid, sold and moved, from manual records and an
//! optional wallet import. A realized result is shown only when the sale's cost basis and fees are
//! both reconciled; anything else is an unresolved balance (ADR 0034). Nothing here moves ISK or
//! goods. Other modules are reached only through `kernel` ports. Domain code knows no ESI,
//! PostgreSQL or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod domain;
mod error;
mod model;
mod pg;
#[cfg(test)]
mod store_tests;
#[cfg(test)]
mod testkit;

pub use domain::{
    settle, LotRow, Reason, SaleRow, SaleStatus, Settlement, SettledSale, UnsoldLot,
};
pub use error::FinanceError;
pub use model::{
    Category, CommitReport, JournalKind, JournalRow, Lot, NewLot, NewSale, NewTransfer, Origin,
    Sale, Snapshot, SourceInfo, Transfer, TransferKind, WalletCommit, WalletJournal,
    WalletTransaction,
};
pub use pg::PgFinanceStore;
