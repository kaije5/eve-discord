//! Pure market rules: no HTTP, PostgreSQL or job types.

mod aggregate;
mod baseline;
mod ladder;
mod observation;

pub use aggregate::{aggregate, price_in_scope, LocationBest, OrderInput, STRUCTURE_ID_START};
pub use baseline::{baseline, deviation_percent, HistoryDayInput, UnixDay};
pub use ladder::{ladders, Level, LocationLadder, MAX_LEVELS};
pub use observation::freshness;
