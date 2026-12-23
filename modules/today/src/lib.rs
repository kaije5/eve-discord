//! Today module (L02, ADR 0038): merges what every module says needs the pilot into three bands,
//! applies snoozes and ranks. Depends on `kernel` only; modules reach it through
//! [`kernel::AttentionSource`] and the web layer through [`kernel::TodayConsole`].

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod service;
mod store;

pub use service::{TodayService, SNOOZE_LIMIT};
pub use store::{PgSnoozeStore, SnoozeStore, TodayEraser};

#[cfg(test)]
mod pg_tests;
#[cfg(test)]
mod service_tests;
#[cfg(test)]
mod testkit;
