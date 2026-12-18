use kernel::{DiscordUserId, EveCharacterId, UnixMillis, WorkspaceId};

/// An EVE character linked to a Discord user.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LinkedCharacter {
    pub character_id: EveCharacterId,
    pub name: String,
    pub is_primary: bool,
    pub linked_at: UnixMillis,
}

/// Why direct messages to a user stopped.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DeliveryFailureCode {
    /// The app was uninstalled (Discord 50278).
    AppUninstalled,
    /// The user blocked the app or closed DMs (Discord 50007).
    Blocked,
    Other,
}

/// What the last delivery check found.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DeliveryState {
    Unknown,
    Ok,
    NeedsAttention(DeliveryFailureCode),
}

/// A Discord user known to the app.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UserRecord {
    pub user: DiscordUserId,
    pub created_at: UnixMillis,
    pub consent_at: Option<UnixMillis>,
    pub delivery: DeliveryState,
    pub last_test_at: Option<UnixMillis>,
}

/// A personal workspace: the owner of a player's private data (ADR 0028).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WorkspaceRecord {
    pub id: WorkspaceId,
    pub created_at: UnixMillis,
    /// The attached Discord user, if Discord is connected.
    pub discord_user: Option<DiscordUserId>,
}

/// How a browser sign-in resolved its workspace.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WebSignInOutcome {
    /// The character was unknown: a new workspace was created for it.
    NewWorkspace,
    /// The character and its owner matched: the existing workspace.
    Existing,
    /// The character changed accounts: it left its old workspace and starts a new one.
    Transferred,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WebSignIn {
    pub workspace: WorkspaceId,
    pub outcome: WebSignInOutcome,
    /// The workspace the character just left, when `outcome` is `Transferred`.
    pub previous_workspace: Option<WorkspaceId>,
}
