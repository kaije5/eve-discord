use futures_util::future::BoxFuture;
use kernel::{DiscordUserId, EveCharacterId, UnixMillis};
use secrecy::SecretString;
use url::Url;

use crate::{AccountsError, DeliveryState, LinkedCharacter, UserRecord};

#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum AccountsStoreError {
    /// The character is already linked to a different Discord user.
    #[error("character is linked to another user")]
    Conflict,
    #[error("storage failure: {0}")]
    Storage(String),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LinkResult {
    Linked,
    AlreadyLinked,
}

type Reply<'a, T> = BoxFuture<'a, Result<T, AccountsStoreError>>;

/// Persistence for accounts. Implemented by the SQLite adapter.
pub trait AccountStore: Send + Sync {
    /// Links `character` to `user`. Idempotent for the same user; `Conflict` for another owner.
    fn link_character(
        &self,
        user: DiscordUserId,
        character: EveCharacterId,
        name: &str,
        now: UnixMillis,
    ) -> Reply<'_, LinkResult>;
    /// Removes every character link of `user`; returns how many. Consent and delivery state stay.
    fn unlink_all(&self, user: DiscordUserId) -> Reply<'_, u32>;
    fn characters(&self, user: DiscordUserId) -> Reply<'_, Vec<LinkedCharacter>>;
    fn user(&self, user: DiscordUserId) -> Reply<'_, Option<UserRecord>>;
    fn record_consent(&self, user: DiscordUserId, now: UnixMillis) -> Reply<'_, ()>;
    fn record_delivery(
        &self,
        user: DiscordUserId,
        state: DeliveryState,
        now: UnixMillis,
    ) -> Reply<'_, ()>;
    fn set_last_test(&self, user: DiscordUserId, now: UnixMillis) -> Reply<'_, ()>;
}

/// An identity proven by EVE SSO.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IdentityClaim {
    pub character_id: EveCharacterId,
    pub name: String,
}

/// EVE SSO as the accounts module sees it. Implemented over `platform-eve`.
pub trait IdentityProvider: Send + Sync {
    fn authorize_url(
        &self,
        state: &str,
        challenge: &str,
    ) -> BoxFuture<'_, Result<Url, AccountsError>>;
    fn exchange(
        &self,
        code: &str,
        verifier: &SecretString,
    ) -> BoxFuture<'_, Result<IdentityClaim, AccountsError>>;
}

/// Source of fresh, unpredictable login values. Injected so tests are deterministic.
pub trait LoginSecrets: Send + Sync {
    fn state(&self) -> Result<String, AccountsError>;
    /// A PKCE verifier and its S256 challenge.
    fn pkce(&self) -> Result<(SecretString, String), AccountsError>;
}
