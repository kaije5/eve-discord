//! Logistics module (P05): trips, holds, manual exit reports, manifests and custody history.
//! Stock is reached through the `kernel` inventory ports only; this crate never imports
//! another module. Domain rules (`rules`) know no PostgreSQL, Discord or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod allocate;
mod attention;
mod cancel;
mod confirm;
mod console;
pub mod discord;
mod eraser;
mod lines;
mod releases;
pub mod rules;
mod service;
mod store;
mod suggest;

pub use attention::TripsAttention;
pub use discord::{commands, Card, TripActions, ACTION_PREFIX};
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
mod discord_tests;
#[cfg(test)]
mod eraser_tests;
#[cfg(test)]
mod lines_tests;
#[cfg(test)]
mod service_tests;
#[cfg(test)]
mod testkit;
