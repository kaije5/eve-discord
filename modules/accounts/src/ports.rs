use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{DiscordUserId, EveCharacterId, UnixMillis, WorkspaceId};
use secrecy::SecretString;
use url::Url;

use crate::{
    AccountsError, DeliveryState, LinkedCharacter, UserRecord, WebSignIn, WorkspaceRecord,
};

#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum AccountsStoreError {
    /// The character is already linked to a different Discord user.
    #[error("character is linked to another user")]
    Conflict,
    /// The character belongs to a web workspace, and the Discord user already has data of
    /// their own: the two are never merged automatically.
    #[error("character belongs to a workspace that cannot be joined automatically")]
    WorkspaceMergeRefused,
    /// The character was linked before the account owner was recorded; it must be confirmed
    /// once through Discord before it can sign in on the web.
    #[error("character link has no recorded owner")]
    OwnerUnconfirmed,
    /// The identity token carried no owner claim, so a web sign-in cannot be verified.
    #[error("identity token has no owner claim")]
    OwnerMissing,
    #[error("storage failure: {0}")]
    Storage(String),
    /// A concurrent change rolled the transaction back (deadlock, serialization failure or lock
    /// timeout). Nothing was written; the whole operation may be run again.
    #[error("the record was busy: {0}")]
    Contended(platform_storage::RetryReason),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LinkResult {
    Linked,
    AlreadyLinked,
}

/// The result of [`AccountStore::claim_test_slot`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TestClaim {
    Claimed,
    /// The last test was too recent; try again after `retry_in`.
    TooSoon {
        retry_in: Duration,
    },
}

type Reply<'a, T> = BoxFuture<'a, Result<T, AccountsStoreError>>;

/// Persistence for accounts. Implemented by the PostgreSQL adapter.
pub trait AccountStore: Send + Sync {
    /// Links the verified character to `user` (ADR 0028). Idempotent for the same user. A
    /// character in a workspace without Discord attaches the user to it when the user has no
    /// workspace yet, and is refused with `WorkspaceMergeRefused` otherwise. A character
    /// owned by another Discord user is `Conflict`, unless both owner claims are known and
    /// differ: the character changed accounts and moves to this user.
    fn link_character(
        &self,
        user: DiscordUserId,
        claim: &IdentityClaim,
        now: UnixMillis,
    ) -> Reply<'_, LinkResult>;
    /// Resolves a browser sign-in to a workspace (ADR 0028): a new character creates a
    /// workspace, a matching owner opens the existing one, a changed owner moves the character
    /// to a new workspace, and a link without a recorded owner is `OwnerUnconfirmed`.
    fn web_sign_in(&self, claim: &IdentityClaim, now: UnixMillis) -> Reply<'_, WebSignIn>;
    /// Removes every character link of `user`; returns how many. Consent and delivery state stay.
    fn unlink_all(&self, user: DiscordUserId) -> Reply<'_, u32>;
    /// Deletes the user's characters and user row in one transaction; returns how many rows.
    /// Idempotent. Other modules' data is removed through `kernel::UserDataEraser` (ADR 0025).
    fn delete_user(&self, user: DiscordUserId) -> Reply<'_, u64>;
    fn characters(&self, user: DiscordUserId) -> Reply<'_, Vec<LinkedCharacter>>;
    fn user(&self, user: DiscordUserId) -> Reply<'_, Option<UserRecord>>;
    fn record_consent(&self, user: DiscordUserId, now: UnixMillis) -> Reply<'_, ()>;
    fn record_delivery(
        &self,
        user: DiscordUserId,
        state: DeliveryState,
        now: UnixMillis,
    ) -> Reply<'_, ()>;
    /// The workspace the Discord user is attached to, if they have one.
    fn discord_workspace(&self, user: DiscordUserId) -> Reply<'_, Option<WorkspaceId>>;
    /// The Discord user's workspace, created on first use. Two concurrent first uses resolve to
    /// the same workspace.
    fn ensure_discord_workspace(
        &self,
        user: DiscordUserId,
        now: UnixMillis,
    ) -> Reply<'_, WorkspaceId>;
    fn workspace(&self, workspace: &WorkspaceId) -> Reply<'_, Option<WorkspaceRecord>>;
    fn workspace_characters(&self, workspace: &WorkspaceId) -> Reply<'_, Vec<LinkedCharacter>>;
    /// The `owner` hash recorded for `character` in `workspace`. The outer `None` means the
    /// character is not linked in that workspace; the inner one, a link made before owners were
    /// recorded.
    /// Characters that left a workspace whose removal listeners have not all run yet. Written
    /// in the transaction that removes the character (logout, a sale), so a crash between the
    /// removal and the notification loses nothing.
    fn pending_removals(
        &self,
    ) -> BoxFuture<'_, Result<Vec<(WorkspaceId, EveCharacterId)>, AccountsStoreError>>;
    /// Marks one pending removal as fully handled.
    fn clear_removal(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'_, Result<(), AccountsStoreError>>;
    fn character_owner(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
    ) -> Reply<'_, Option<Option<String>>>;
    /// Checks the cooldown and stamps `last_test_at` in one transaction, so two concurrent
    /// callers cannot both pass. A refused claim changes nothing.
    fn claim_test_slot(
        &self,
        user: DiscordUserId,
        now: UnixMillis,
        cooldown: Duration,
    ) -> Reply<'_, TestClaim>;
}

/// An identity proven by EVE SSO.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IdentityClaim {
    pub character_id: EveCharacterId,
    pub name: String,
    /// The EVE SSO `owner` claim; changes when the character moves to another account.
    pub owner_hash: Option<String>,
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
