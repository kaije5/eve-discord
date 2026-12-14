//! Shared primitives for every module and platform crate: ids, time, error categories.
//! Depends on no platform crate and knows nothing about Discord, Redis or SQLite.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod clock;
mod error;
mod ids;

pub use clock::{Clock, ManualClock, SystemClock, UnixMillis};
pub use error::{ErrorCategory, RetryClass};
pub use ids::{DiscordUserId, EveCharacterId, IdError, RegionId, TypeId};
