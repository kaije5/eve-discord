//! Industry module (P07): manufacturing plans, blueprint run limits, exact material rounding and
//! job state. Stock is reached through the `kernel` inventory port only; this crate never imports
//! another module. `rules` is pure and knows no PostgreSQL, Discord or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

pub mod rules;

mod attention;
mod eraser;
mod service;
mod store;

pub use attention::IndustryAttention;
pub use eraser::IndustryEraser;
pub use service::{IndustryService, IndustrySettings};
pub use store::IndustryStore;

#[cfg(test)]
mod eraser_tests;
#[cfg(test)]
mod service_tests;
#[cfg(test)]
mod testkit;
