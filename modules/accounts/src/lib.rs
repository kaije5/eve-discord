//! Accounts module: links a Discord user to EVE characters, tracks notification consent and
//! delivery state. Domain and application code here know no Discord, Redis, HTTP or SQLite types
//! (ADR 0018); those live in adapter folders.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod domain;
mod ports;
mod sqlite;

pub use domain::{DeliveryFailureCode, DeliveryState, LinkedCharacter, UserRecord};
pub use ports::{AccountStore, AccountsStoreError, LinkResult};
pub use sqlite::SqliteAccountStore;
