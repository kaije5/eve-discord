//! Inventory module (P03): what a workspace owns and where, from manual entries and synced ESI
//! assets, plus atomic reservations for later modules. Other modules reach it through the
//! `kernel` inventory ports only. Domain code knows no ESI, SQLite or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod availability;
mod console;
mod eraser;
mod error;
mod manual;
mod observations;
mod reservations;
mod source;
mod sqlite;
#[cfg(test)]
mod testkit;
mod tree;

pub use availability::{compute, GroupState};
pub use console::StockService;
pub use eraser::InventoryEraser;
pub use error::InventoryError;
pub use manual::{Alias, Floor, ManualEntry, MAX_QUANTITY};
pub use reservations::ReservationService;
pub use source::{
    AssetsApi, AssetsSource, EsiAssetsApi, FetchedAssets, ASSETS_FEATURE, ASSETS_SCOPE,
};
pub use sqlite::{AllGroups, SnapshotCommit, SnapshotMeta, SqliteInventoryStore};

pub use tree::{
    group, resolve, AssetRow, Category, LocationKind, ResolvedAsset, RootKind, StockGroup,
    UnresolvedReason, MAX_DEPTH,
};
