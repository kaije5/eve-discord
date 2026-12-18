//! Grants module (ADR 0029): the only place that holds EVE credentials. It owns scoped consent,
//! the encrypted vault, token refresh, grant generations and the synchronization runner. Other
//! modules reach it through kernel ports.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod error;
mod vault;

pub use error::VaultError;
pub use vault::{Aad, KeyRing, Sealed};
