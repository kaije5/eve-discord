//! Errors from starting and running the application.

use std::net::SocketAddr;

use crate::config::ConfigError;

/// A failure that stops the application.
#[derive(Debug, thiserror::Error)]
pub enum RunError {
    /// Configuration was missing or invalid.
    #[error(transparent)]
    Config(#[from] ConfigError),
    /// Logging could not be initialized.
    #[error(transparent)]
    Logging(#[from] observability::InitError),
    /// The HTTP listener could not bind its address.
    #[error("cannot bind {addr}: {source}")]
    Bind {
        /// The address that was requested.
        addr: SocketAddr,
        /// The underlying OS error.
        source: std::io::Error,
    },
    /// The HTTP server failed while running.
    #[error("http server failed: {0}")]
    Serve(#[source] std::io::Error),
    /// The database could not be opened, migrated or used.
    #[error("database storage failed: {0}")]
    Storage(#[from] platform_storage::StorageError),
    /// Redis could not be reached or configured.
    #[error("cannot use redis: {0}")]
    Redis(#[source] platform_jobs::JobsError),
    /// A job service was misconfigured or failed.
    #[error("job system failed: {0}")]
    Jobs(#[from] platform_jobs::JobsError),
    /// Discord login or the gateway failed.
    #[error(transparent)]
    Discord(#[from] platform_discord::DiscordError),
    /// The EVE SSO client could not be built.
    #[error("cannot set up EVE login: {0}")]
    Sso(#[from] platform_eve::SsoError),
    /// The market data module could not be set up.
    #[error("cannot set up market data: {0}")]
    Market(String),
    /// The colonies module could not be set up (for example an unreadable recipe file).
    #[error("cannot set up colonies: {0}")]
    Colonies(String),
    /// The built web shell could not be loaded.
    #[error(transparent)]
    Site(#[from] crate::web_assets::SiteError),
    /// A service task panicked or was cancelled unexpectedly.
    #[error("a service task failed: {0}")]
    Task(String),
    /// Signal handlers could not be installed.
    #[error("cannot install signal handlers: {0}")]
    Signals(#[source] std::io::Error),
}
