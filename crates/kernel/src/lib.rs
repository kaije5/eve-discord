//! Shared primitives for every module and platform crate: ids, time, error categories.
//! Depends on no platform crate and knows nothing about Discord, Redis or SQLite.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod clock;
mod error;
mod event;
mod ids;
mod job;
mod module;
mod ports;
mod queue;

pub use clock::{Clock, ManualClock, SystemClock, UnixMillis};
pub use error::{ErrorCategory, RetryClass};
pub use event::DomainEvent;
pub use ids::{DiscordUserId, EveCharacterId, IdError, RegionId, TypeId};
pub use job::{DecodeError, Job, JobEnvelope};
pub use module::{
    register, BoxedJobRegistration, JobContext, JobError, JobRegistrar, Module, WorkerOptions,
};
pub use ports::{
    ActiveAlertCount, DeliveryFailure, DirectMessage, NotificationSink, OneTimeStore, PortError,
};
pub use queue::Queue;
