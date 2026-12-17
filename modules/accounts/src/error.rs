use std::time::Duration;

use kernel::ErrorCategory;

/// An accounts failure. `user_message` is safe to show in Discord or on the callback page;
/// `Display` and `Debug` are for logs and hold no secrets.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum AccountsError {
    #[error("rate limited")]
    RateLimited,
    #[error("login state is unknown, expired or already used")]
    InvalidOrExpiredLogin,
    #[error("character is linked to another user")]
    CharacterOwnedByAnotherUser,
    #[error("character belongs to a web workspace that cannot be joined automatically")]
    WorkspaceMergeRefused,
    #[error("character must be confirmed through Discord before it can sign in on the web")]
    NeedsDiscordConfirmation,
    #[error("no valid web session")]
    Unauthenticated,
    #[error("notification consent was not confirmed")]
    ConsentRequired,
    #[error("test notification requested too soon")]
    TestTooSoon { retry_in: Duration },
    #[error("identity provider failed ({0:?})")]
    Identity(ErrorCategory),
    /// The resource does not exist or belongs to another workspace. The two are deliberately
    /// indistinguishable.
    #[error("not found")]
    NotFound,
    #[error("storage failure: {0}")]
    Store(String),
}

impl AccountsError {
    #[must_use]
    pub fn category(&self) -> ErrorCategory {
        match self {
            Self::RateLimited | Self::TestTooSoon { .. } => ErrorCategory::RateLimited,
            Self::InvalidOrExpiredLogin => ErrorCategory::Authentication,
            Self::CharacterOwnedByAnotherUser
            | Self::WorkspaceMergeRefused
            | Self::NeedsDiscordConfirmation => ErrorCategory::Authorization,
            Self::Unauthenticated => ErrorCategory::Authentication,
            Self::ConsentRequired => ErrorCategory::Validation,
            Self::Identity(category) => *category,
            Self::NotFound => ErrorCategory::MissingData,
            Self::Store(_) => ErrorCategory::TransientInfra,
        }
    }

    /// An actionable message that exposes no internals.
    #[must_use]
    pub fn user_message(&self) -> String {
        match self {
            Self::RateLimited => {
                "You are sending commands too quickly. Wait a minute and try again.".into()
            }
            Self::InvalidOrExpiredLogin => {
                "This login link has expired or was already used. Run /eve-login again to get a new one.".into()
            }
            Self::CharacterOwnedByAnotherUser => {
                "That EVE character is already linked to another Discord account. Ask its owner to run /eve-logout first, then try again.".into()
            }
            Self::WorkspaceMergeRefused => {
                "This character already has a web workspace, and your Discord account has its own data. They cannot be joined automatically. Sign in on the web with this character instead.".into()
            }
            Self::NeedsDiscordConfirmation => {
                "This character was linked before web sign-in existed. Run /eve-login in Discord once with it, then sign in on the web again.".into()
            }
            Self::Unauthenticated => "Sign in to continue.".into(),
            Self::ConsentRequired => {
                "Confirm that you want private notifications before a test message is sent.".into()
            }
            Self::TestTooSoon { retry_in } => format!(
                "A test message was sent a moment ago. Try again in {} seconds.",
                retry_in.as_secs().max(1)
            ),
            Self::Identity(ErrorCategory::Authentication) => {
                "EVE did not accept this login. Run /eve-login again to start over.".into()
            }
            Self::Identity(_) => {
                "EVE login is not available right now. Try /eve-login again in a few minutes."
                    .into()
            }
            Self::NotFound => "Nothing was found at this address.".into(),
            Self::Store(_) => {
                "Something went wrong on our side. Please try again in a moment.".into()
            }
        }
    }
}
