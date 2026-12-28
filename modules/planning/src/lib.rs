//! Planning module (P08): turns a build goal into what is needed now, what is expected locally
//! and what is still to buy, with at most one pickup and one shopping suggestion per input. It
//! never reserves stock, never cancels a committed trip and never buys (ADR 0037). Other modules
//! are reached only through `kernel` ports. `rules` is pure.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

pub mod rules;

mod attention;
mod eraser;
mod service;
mod store;

pub use attention::PlanningAttention;
pub use eraser::PlanningEraser;
pub use service::{PlanningService, PlanningSettings, MAX_QUANTITY};
pub use store::PlanningStore;

#[cfg(test)]
mod service_tests;
#[cfg(test)]
mod testkit;
