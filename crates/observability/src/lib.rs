//! Logging and, later, metrics for EVE Companion.

mod logging;
mod prom;

pub use logging::{init_tracing, parse_level, subscriber_with_writer, InitError, LogFormat};
pub use prom::PromText;
