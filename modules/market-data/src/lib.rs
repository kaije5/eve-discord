//! Market data module: the SDE catalog and autocomplete, shared market subscriptions, order
//! snapshots, history and baselines (ADR 0020). Other modules use it only through the `kernel`
//! market ports. Domain and application code know no HTTP or PostgreSQL types; adapters live in
//! `postgres` and `sde_source`.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

pub mod catalog;
mod depth;
pub mod domain;
mod error;
mod history;
mod jobs;
mod monitor;
mod orders;
mod postgres;
mod reader;
pub mod retention;
mod sde_source;
mod subscriptions;
#[cfg(test)]
mod testkit;

pub use error::MarketError;
pub use history::{
    EsiHistorySource, HistoryCollectOutcome, HistoryCollector, HistoryOutcome, HistorySource,
};
pub use jobs::{FetchMarketHistory, FetchMarketOrders, MarketDataModule, SyncStaticData};
pub use monitor::MarketMonitor;
pub use orders::{CollectOutcome, EsiOrdersSource, OrdersCollector, OrdersOutcome, OrdersSource};
pub use postgres::read::StoredSnapshot;
pub use reader::{DataAge, MarketReader};
pub use sde_source::SdeCatalogSource;
pub use subscriptions::{
    DemandPort, MarketSettings, ReconcileReport, SubscriptionId, SubscriptionService,
};
