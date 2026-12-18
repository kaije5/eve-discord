//! Logistics module (P05): trips, holds, manual exit reports, manifests and custody history.
//! Stock is reached through the `kernel` inventory ports only; this crate never imports
//! another module. Domain rules (`rules`) know no SQLite, Discord or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod allocate;
mod cancel;
mod confirm;
mod console;
mod eraser;
mod lines;
pub mod rules;
mod service;
mod store;
mod suggest;

pub use eraser::TripEraser;
pub use service::{TripService, TripSettings};
pub use store::TripStore;

#[cfg(test)]
mod allocate_tests;
#[cfg(test)]
mod confirm_tests;
#[cfg(test)]
mod console_tests;
#[cfg(test)]
mod eraser_tests;
#[cfg(test)]
mod lines_tests;
#[cfg(test)]
mod service_tests;
#[cfg(test)]
mod testkit;
