//! Colonies module (P06): observed Planetary Industry layouts, labeled forecasts, extractor
//! reminders and confirmed pickups. Stock is reached through nothing: a forecast is never stock,
//! and this crate imports no other module (ADR 0035). Domain rules (`rules`) know no PostgreSQL,
//! ESI or Discord types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

pub mod model;
pub mod rules;

pub use model::{BookError, Layout, SchematicBook};

mod store;

pub use store::{ColoniesStore, StoredLayout};

mod reminders;
#[cfg(test)]
mod store_tests;
#[cfg(test)]
mod testkit;

pub use reminders::{ReminderReport, ReminderRunner};

mod attention;
#[cfg(test)]
mod reminders_tests;
mod service;

pub use attention::ColoniesAttention;
pub use service::ColoniesService;

mod eraser;
#[cfg(test)]
mod service_tests;
mod source;

pub use eraser::ColoniesEraser;
pub use source::{
    ColoniesApi, ColoniesSource, EsiColoniesApi, FetchedColonies, COLONIES_FEATURE, COLONIES_SCOPE,
};
