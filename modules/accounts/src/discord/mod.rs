//! Discord adapter: slash commands and button handling for the accounts module. Poise and
//! serenity types stay in this folder (ADR 0018).

mod commands;
mod custom_id;
mod render;

use url::Url;

pub use commands::{commands, dashboard_command, Error};

/// The address of the web dashboard, `<public origin>/app/`. It carries no token: opening it
/// signs nobody in, so a forwarded link shares nothing (ADR 0028).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DashboardLink(String);

impl DashboardLink {
    /// Built from the public address of the app; only its origin is used, because the web shell
    /// is always served at `/app/` of that origin.
    #[must_use]
    pub fn from_public_url(public_base_url: &Url) -> Self {
        Self(format!(
            "{}/app/",
            public_base_url.origin().ascii_serialization()
        ))
    }

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}
