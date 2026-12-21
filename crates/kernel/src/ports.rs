//! Ports that modules use to reach platform services without naming Discord, Redis or PostgreSQL.

use std::time::Duration;

use futures_util::future::BoxFuture;

use crate::{DiscordUserId, ErrorCategory, RetryClass, UnixMillis, WorkspaceId};

/// A failure behind a port. `message` is for logs only and holds no secrets.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
#[error("{message}")]
pub struct PortError {
    pub category: ErrorCategory,
    pub message: String,
}

impl PortError {
    pub fn new(category: ErrorCategory, message: impl Into<String>) -> Self {
        Self {
            category,
            message: message.into(),
        }
    }
}

/// Short-lived values that may be read exactly once (OAuth login state).
pub trait OneTimeStore: Send + Sync {
    /// Set-if-absent with a TTL. Returns `false` when the key already exists.
    fn put(&self, key: &str, value: &str, ttl: Duration) -> BoxFuture<'_, Result<bool, PortError>>;
    /// Reads and deletes atomically: of any number of concurrent callers, one gets the value.
    fn take(&self, key: &str) -> BoxFuture<'_, Result<Option<String>, PortError>>;
}

/// Counters that expire on their own, for fixed-window rate limits. Redis in production; losing
/// it resets every count, which only makes limits more lenient for a minute.
pub trait WindowCounter: Send + Sync {
    /// Adds one to the counter `key` and returns the new value. A counter that does not exist is
    /// created with `ttl`; later increments never extend it.
    fn increment(&self, key: &str, ttl: Duration) -> BoxFuture<'_, Result<u64, PortError>>;
}

/// What a browser session stands for. The session token itself is never stored, only its digest.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionRecord {
    pub workspace: WorkspaceId,
    /// Absolute end of the session; sessions are not renewed by use (ADR 0028).
    pub expires_at: UnixMillis,
}

/// Browser sessions, keyed by the digest of the session token. Redis in production; losing it
/// signs everyone out and nothing else. A failing store must make callers deny, never allow.
pub trait SessionStore: Send + Sync {
    /// Stores the session for `ttl`. Returns `false` when the digest already exists.
    fn create(
        &self,
        digest: &str,
        record: &SessionRecord,
        ttl: Duration,
    ) -> BoxFuture<'_, Result<bool, PortError>>;
    fn get(&self, digest: &str) -> BoxFuture<'_, Result<Option<SessionRecord>, PortError>>;
    /// Idempotent.
    fn revoke(&self, digest: &str) -> BoxFuture<'_, Result<(), PortError>>;
    /// Revokes every session of the workspace; returns how many.
    fn revoke_workspace(&self, workspace: &WorkspaceId) -> BoxFuture<'_, Result<u64, PortError>>;
}

/// A private message to one user.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DirectMessage {
    pub title: String,
    pub body: String,
    pub nonce: Option<String>,
    pub actions: Vec<MessageAction>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MessageAction {
    pub id: String,
    pub label: String,
}

/// Why a direct message was not delivered.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum DeliveryFailure {
    /// Discord error 50278: the app is no longer installed for the user.
    AppUninstalled,
    /// Discord error 50007: the user blocked the app or closed DMs.
    Blocked,
    RateLimited {
        retry_after: Option<Duration>,
    },
    Transient(String),
    Permanent(String),
}

impl DeliveryFailure {
    /// Permanent failures must never be retried (they count toward Discord's invalid-request cap).
    #[must_use]
    pub fn is_permanent(&self) -> bool {
        matches!(
            self,
            Self::AppUninstalled | Self::Blocked | Self::Permanent(_)
        )
    }

    #[must_use]
    pub fn retry_class(&self) -> RetryClass {
        match self {
            Self::AppUninstalled | Self::Blocked | Self::Permanent(_) => RetryClass::Permanent,
            Self::RateLimited { retry_after } => RetryClass::RateLimited {
                retry_after: *retry_after,
            },
            Self::Transient(_) => RetryClass::Transient,
        }
    }
}

/// Sends private messages. Makes one attempt and reports; callers decide about retries.
pub trait NotificationSink: Send + Sync {
    fn send_direct(
        &self,
        user: DiscordUserId,
        message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>>;
}

/// Whether a user may be sent notifications now (design section 10: consent and "needs attention").
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum NotificationPermission {
    Allowed,
    /// The user never confirmed notifications with `/eve-test-notification`.
    NoConsent,
    /// A permanent delivery failure is recorded; the user must clear it first.
    Blocked,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DeliveryBlock {
    Uninstalled,
    Blocked,
    Other,
}

/// Answers [`NotificationPermission`] for a user. Implemented by the accounts module.
pub trait NotificationPolicy: Send + Sync {
    /// Record a permanent recipient failure, without overwriting a newer explicit test.
    fn block(
        &self,
        user: DiscordUserId,
        reason: DeliveryBlock,
        at: crate::UnixMillis,
    ) -> BoxFuture<'_, Result<(), PortError>>;
    fn permission(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<NotificationPermission, PortError>>;
}

/// The shared per-user command limit, so every module's commands draw on one budget.
pub trait CommandAdmission: Send + Sync {
    /// Counts one command invocation. `false` means the user is over the limit.
    fn admit(&self, user: DiscordUserId) -> bool;
}

/// How many alerts a workspace has active, for account screens (ADR 0028). A workspace the alert
/// module knows nothing about has none. How a module maps a workspace to its own records is its
/// adapter's business: market alerts are still keyed by Discord user.
pub trait ActiveAlertCount: Send + Sync {
    fn active_alerts<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<u32, PortError>>;
}

/// Removes everything one module stores about a Discord user, for account deletion (ADR 0025).
/// Idempotent: erasing an unknown or already erased user returns 0. Implemented by every module
/// that stores per-user data; the accounts module runs them all.
pub trait UserDataEraser: Send + Sync {
    /// The module's name, for logs.
    fn module(&self) -> &'static str;
    /// Returns how many rows the module removed.
    fn erase_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, PortError>>;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{ErrorCategory, RetryClass};
    use std::time::Duration;

    #[test]
    fn permanent_codes_are_never_retryable() {
        for f in [
            DeliveryFailure::AppUninstalled,
            DeliveryFailure::Blocked,
            DeliveryFailure::Permanent("x".into()),
        ] {
            assert!(f.is_permanent());
            assert_eq!(f.retry_class(), RetryClass::Permanent);
        }
        let t = DeliveryFailure::Transient("x".into());
        assert!(!t.is_permanent());
        assert_eq!(t.retry_class(), RetryClass::Transient);
        let wait = Some(Duration::from_secs(4));
        let r = DeliveryFailure::RateLimited { retry_after: wait };
        assert!(!r.is_permanent());
        assert_eq!(
            r.retry_class(),
            RetryClass::RateLimited { retry_after: wait }
        );
    }

    struct CountingEraser;

    impl UserDataEraser for CountingEraser {
        fn module(&self) -> &'static str {
            "test"
        }
        fn erase_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, PortError>> {
            Box::pin(async move { Ok(user.get()) })
        }
    }

    #[tokio::test]
    async fn user_data_eraser_is_object_safe_and_callable() {
        let erasers: Vec<std::sync::Arc<dyn UserDataEraser>> =
            vec![std::sync::Arc::new(CountingEraser)];
        assert_eq!(erasers[0].module(), "test");
        assert_eq!(
            erasers[0].erase_user(DiscordUserId::new(3)).await.unwrap(),
            3
        );
    }

    #[test]
    fn port_error_displays_message_only() {
        let e = PortError::new(ErrorCategory::TransientInfra, "redis down");
        assert_eq!(e.to_string(), "redis down");
        assert_eq!(e.category, ErrorCategory::TransientInfra);
    }
}
