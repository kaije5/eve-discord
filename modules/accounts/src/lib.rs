//! Accounts module: links a Discord user to EVE characters, tracks notification consent and
//! delivery state. Domain and application code here know no Discord, Redis, HTTP or SQLite types
//! (ADR 0018); those live in adapter folders.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod characters;
mod client_address;
mod discord;
mod domain;
mod error;
mod eve_adapter;
#[cfg(test)]
mod grants_tests;
mod http;
mod ports;
mod rate_limit;
mod service;
mod sqlite;
#[cfg(test)]
mod testkit;

pub use characters::AccountCharacters;
pub use client_address::{client_address, Cidr, CidrError, TrustedProxies};
pub use discord::{commands, dashboard_command, DashboardLink, Error as CommandError};
pub use domain::{
    DeliveryFailureCode, DeliveryState, LinkedCharacter, UserRecord, WebSignIn, WebSignInOutcome,
    WorkspaceRecord,
};
pub use error::AccountsError;
pub use eve_adapter::{EveIdentityProvider, OsLoginSecrets};
pub use http::{callback_router, WebSettings};
pub use ports::{
    AccountStore, AccountsStoreError, IdentityClaim, IdentityProvider, LinkResult, LoginSecrets,
    TestClaim,
};
pub use rate_limit::RateLimiter;
pub use service::{
    AccountsConfig, AccountsService, CallbackOutcome, DashboardView, DiscordStatus, LinkOutcome,
    Profile, TestOutcome, WebLoginStart, WebSession, WorkspaceView, TEST_COOLDOWN,
};
pub use sqlite::SqliteAccountStore;
