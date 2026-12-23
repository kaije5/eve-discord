//! Grants module (ADR 0029): the only place that holds EVE credentials. It owns scoped consent,
//! the encrypted vault, token refresh, grant generations and the synchronization runner. Other
//! modules reach it through kernel ports.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod attention;

mod consent;
mod error;
mod eve_adapter;
mod lifecycle;
mod pg;
#[cfg(test)]
mod pg_tests;
mod purge;
mod registry;
#[cfg(test)]
mod review_tests;
mod rotation;
mod runner;
mod stats;
#[cfg(test)]
mod testkit;
mod tokens;
mod vault;

pub use attention::GrantsAttention;
pub use consent::{ConsentSecrets, GrantsDeps, GrantsService};
pub use error::VaultError;
pub use eve_adapter::{EveTokenSource, OsConsentSecrets, RedisCharacterLeases};
pub use pg::{GrantRecord, PendingPurge, PgGrantStore};
pub use registry::FeatureRegistry;
pub use rotation::{
    rotation_schedule, KeyCheckError, KeyRotation, RotateKeysJob, RotationReport, ROTATION_BATCH,
};
pub use runner::{GrantSyncJob, GrantsModule, RunnerDeps, SyncRunner};
pub use stats::GrantStats;
pub use tokens::{CharacterLeases, LeaseGuard, TokenDeps, TokenService, TokenSource};
pub use vault::{Aad, KeyRing, Sealed};
