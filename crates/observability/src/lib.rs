//! Logging and, later, metrics for EVE Companion.

mod logging;

pub use logging::{init_tracing, parse_level, subscriber_with_writer, InitError, LogFormat};
