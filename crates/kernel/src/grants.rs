//! Ports and shared types for retained EVE permissions (ADR 0029). The `grants` module owns the
//! credentials; every other module sees only these types, never a refresh token.

use std::any::Any;
use std::time::Duration;

use futures_util::future::BoxFuture;
use secrecy::SecretString;
use url::Url;

use crate::{EveCharacterId, IdError, PortError, UnixMillis, WorkspaceId};

/// The random identifier of one grant: 128 bits as 32 lowercase hex characters. It names a row,
/// it grants nothing; every use is authorized against the actor's workspace.
#[derive(Debug, Clone, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct GrantId(String);

impl GrantId {
    const LEN: usize = 32;

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl std::str::FromStr for GrantId {
    type Err = IdError;

    fn from_str(raw: &str) -> Result<Self, Self::Err> {
        let valid = raw.len() == Self::LEN
            && raw
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b));
        if valid {
            Ok(Self(raw.to_owned()))
        } else {
            Err(IdError::InvalidGrant)
        }
    }
}

impl std::fmt::Display for GrantId {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.0)
    }
}

/// Changes on every connect, disconnect and reauthorization of a grant. Work scheduled for an
/// older generation does nothing.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct GrantGeneration(pub u64);

/// A short-lived ESI access token. `Debug` never prints the token.
#[derive(Debug, Clone)]
pub struct AccessToken {
    pub token: SecretString,
    pub expires_at: UnixMillis,
}

/// A permission a module can ask for: its identifier and the EVE scopes it needs.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct FeatureSpec {
    pub id: &'static str,
    pub scopes: &'static [&'static str],
}

/// One synchronization a module registers.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SyncSourceSpec {
    pub source: &'static str,
    pub feature: FeatureSpec,
    pub interval: Duration,
}

/// What a source receives for one run.
#[derive(Debug, Clone)]
pub struct SyncRun {
    pub grant_id: GrantId,
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub generation: GrantGeneration,
    pub access: AccessToken,
}

/// A fetched, validated, not yet committed result. Opaque to the runner.
pub struct StagedSync(pub Box<dyn Any + Send>);

impl std::fmt::Debug for StagedSync {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("StagedSync(..)")
    }
}

/// A source failure. Messages are for logs and hold no secrets.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SyncError {
    RateLimited {
        retry_after: Duration,
    },
    /// ESI refused the token: the grant needs the player to reconnect.
    Unauthorized,
    Transient(String),
    Permanent(String),
}

/// What a successful commit tells the runner.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct SyncReport {
    /// ESI cache expiry or the like: do not run again before this.
    pub next_eligible_in: Option<Duration>,
}

/// A module's synchronization with ESI. `run` fetches and stages; the runner rechecks the grant
/// generation; `commit` then publishes atomically. `commit` and `purge` are idempotent.
pub trait SyncSource: Send + Sync {
    fn spec(&self) -> SyncSourceSpec;
    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>>;
    fn commit<'a>(
        &'a self,
        run: &'a SyncRun,
        staged: StagedSync,
    ) -> BoxFuture<'a, Result<SyncReport, SyncError>>;
    /// Removes everything the source stored for the character.
    fn purge<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>>;
}

/// A grant failure shown to the player or mapped to an HTTP status. `Rejected` text is safe to
/// show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum GrantError {
    #[error("not found")]
    NotFound,
    #[error("{0}")]
    Rejected(&'static str),
    #[error("grants are unavailable")]
    Unavailable,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GrantStatus {
    Active,
    NeedsReauth,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SyncState {
    Ok,
    Stale,
    RateLimited,
    ReauthRequired,
    UpstreamError,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SourceStatusView {
    pub source: String,
    pub last_complete_at: Option<UnixMillis>,
    pub next_eligible_at: Option<UnixMillis>,
    pub state: SyncState,
}

/// A grant as shown to its owner. Never holds a token or ciphertext.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GrantView {
    pub grant_id: GrantId,
    pub character_id: EveCharacterId,
    pub scopes: Vec<String>,
    pub features: Vec<String>,
    pub status: GrantStatus,
    pub sources: Vec<SourceStatusView>,
}

/// A feature a player may enable, from the registered sources.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FeatureOffer {
    pub id: String,
    pub scopes: Vec<String>,
}

/// What the web layer calls. Every method takes the workspace of the signed-in session.
pub trait GrantConsole: Send + Sync {
    fn offers(&self) -> Vec<FeatureOffer>;
    fn list<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<Vec<GrantView>, GrantError>>;
    /// The EVE URL that asks for exactly the scopes of `features`.
    fn start_consent<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
        features: Vec<String>,
    ) -> BoxFuture<'a, Result<Url, GrantError>>;
    fn disconnect<'a>(
        &'a self,
        w: &'a WorkspaceId,
        g: &'a GrantId,
    ) -> BoxFuture<'a, Result<(), GrantError>>;
}

/// The grants half of the shared OAuth callback. Accounts resolves the browser session and
/// hands over the state, the code and the session's workspace (`None` when signed out).
pub trait GrantCallback: Send + Sync {
    /// Whether `state` was issued by a grant consent.
    fn owns_state(&self, state: &str) -> bool;
    fn complete<'a>(
        &'a self,
        state: &'a str,
        code: &'a str,
        session: Option<&'a WorkspaceId>,
    ) -> BoxFuture<'a, Result<GrantId, GrantError>>;
    /// The player cancelled at EVE: burns the state.
    fn cancel<'a>(&'a self, state: &'a str) -> BoxFuture<'a, ()>;
}

/// What feature modules call to read ESI as the player. The refresh token never leaves grants.
pub trait AccessTokens: Send + Sync {
    fn access_token<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
        feature: &'a str,
    ) -> BoxFuture<'a, Result<AccessToken, GrantError>>;
}

/// Implemented by accounts: who owns a character right now.
pub trait WorkspaceCharacters: Send + Sync {
    /// Outer `None`: the character is not in the workspace. Inner: the stored `owner` hash,
    /// `None` for links made before it was recorded.
    fn owner_of<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<Option<Option<String>>, PortError>>;
}

/// Removes everything a module stores about a workspace. Idempotent; returns rows removed.
pub trait WorkspaceDataEraser: Send + Sync {
    fn module(&self) -> &'static str;
    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>>;
}

/// Told after a character left a workspace (unlinked, transferred, or its owner changed).
pub trait CharacterRemovalListener: Send + Sync {
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>>;
}

#[cfg(test)]
mod tests {
    use super::*;
    use secrecy::SecretString;
    use std::time::Duration;

    #[test]
    fn grant_id_accepts_32_lowercase_hex_only() {
        let ok = "0123456789abcdef0123456789abcdef";
        assert_eq!(ok.parse::<GrantId>().unwrap().as_str(), ok);
        assert!("0123456789ABCDEF0123456789abcdef"
            .parse::<GrantId>()
            .is_err());
        assert!("0123456789abcdef".parse::<GrantId>().is_err());
        assert!("0123456789abcdef0123456789abcdeg"
            .parse::<GrantId>()
            .is_err());
    }

    #[test]
    fn access_token_debug_hides_the_token() {
        let t = AccessToken {
            token: SecretString::from("secret-value".to_owned()),
            expires_at: crate::UnixMillis(1),
        };
        assert!(!format!("{t:?}").contains("secret-value"));
    }

    #[test]
    fn sync_error_rate_limited_keeps_retry_after() {
        let e = SyncError::RateLimited {
            retry_after: Duration::from_secs(30),
        };
        assert!(
            matches!(e, SyncError::RateLimited { retry_after } if retry_after == Duration::from_secs(30))
        );
    }
}
