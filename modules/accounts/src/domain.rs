use kernel::{DiscordUserId, EveCharacterId, UnixMillis};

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
