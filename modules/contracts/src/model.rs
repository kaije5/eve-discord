//! What the store holds and returns. No ESI, PostgreSQL or HTTP types.

use kernel::{EveCharacterId, TypeId, UnixMillis, WorkspaceId};

use crate::{ContractKind, ItemKind, Role, Side, Status};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Origin {
    Esi,
    Manual,
}

/// What is known about the items of an obligation.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ItemsState {
    /// A manual courier: nothing to list.
    None,
    /// An exchange whose items have not been read yet.
    Pending,
    Known,
    /// ESI would not say what the exchange contains.
    Hidden,
    /// A courier: the contents are a sealed package, never listed and never stock.
    Sealed,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct NewItem {
    pub type_id: TypeId,
    pub quantity: u64,
    pub side: Side,
    pub kind: ItemKind,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EvidenceKind {
    Accepted,
    Completed,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Evidence {
    pub kind: EvidenceKind,
    pub actor_id: u64,
    pub at: UnixMillis,
    pub first_seen_at: UnixMillis,
}

/// One ESI contract, converted to the character's point of view.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Imported {
    pub contract_id: u64,
    pub kind: ContractKind,
    pub role: Role,
    pub status: Status,
    pub title: String,
    pub start_location_id: Option<u64>,
    pub end_location_id: Option<u64>,
    pub isk_in: i64,
    pub isk_out: i64,
    pub collateral: i64,
    pub volume_micro_m3: Option<u64>,
    pub issued_at: UnixMillis,
    pub expires_at: UnixMillis,
    pub accepted_at: Option<UnixMillis>,
    pub completed_at: Option<UnixMillis>,
    pub days_to_complete: Option<u32>,
    pub acceptor_id: u64,
    pub items_state: ItemsState,
    /// Present only with `ItemsState::Known`.
    pub items: Vec<NewItem>,
}

/// A manual obligation, from the character's point of view and already validated.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewManual {
    pub kind: ContractKind,
    pub title: String,
    pub start_location_id: Option<u64>,
    pub end_location_id: Option<u64>,
    pub isk_in: i64,
    pub isk_out: i64,
    pub collateral: i64,
    pub volume_micro_m3: Option<u64>,
    pub expires_at: Option<UnixMillis>,
    /// Empty for a courier: its contents stay sealed.
    pub items: Vec<NewItem>,
}

/// A complete read of one character's contract list.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SyncCommit {
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub now: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
    /// Corporation, unrelated and unsupported contracts that were left out.
    pub skipped_other: u32,
    pub contracts: Vec<Imported>,
}

/// What one commit changed, for logs and tests.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct CommitReport {
    pub inserted: u32,
    pub updated: u32,
    pub unchanged: u32,
    pub vanished: u32,
    pub pruned: u32,
}

/// An obligation as stored.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Obligation {
    pub id: String,
    pub workspace: WorkspaceId,
    pub origin: Origin,
    pub character_id: Option<EveCharacterId>,
    pub contract_id: Option<u64>,
    pub kind: ContractKind,
    pub role: Option<Role>,
    pub status: Status,
    pub title: String,
    pub start_location_id: Option<u64>,
    pub end_location_id: Option<u64>,
    pub isk_in: i64,
    pub isk_out: i64,
    pub collateral: i64,
    pub volume_micro_m3: Option<u64>,
    pub issued_at: Option<UnixMillis>,
    pub expires_at: Option<UnixMillis>,
    pub accepted_at: Option<UnixMillis>,
    pub completed_at: Option<UnixMillis>,
    pub days_to_complete: Option<u32>,
    pub deadline_at: Option<UnixMillis>,
    pub items_state: ItemsState,
    pub items: Vec<NewItem>,
    pub evidence: Vec<Evidence>,
    pub evidence_conflict: bool,
    pub vanished: bool,
    pub version: u64,
    pub author: String,
    pub updated_at: UnixMillis,
    pub last_seen_at: Option<UnixMillis>,
    /// The version the player acknowledged, when they did.
    pub acknowledged_version: Option<u64>,
}

/// The last complete import of a character.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SourceInfo {
    pub character_id: EveCharacterId,
    pub committed_at: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
    pub skipped_other: u32,
}

/// A reminder waiting to be sent, with the obligation as it is now.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PendingReminder {
    pub id: String,
    pub workspace: WorkspaceId,
    pub title: String,
    /// The deadline the reminder was made for.
    pub deadline_at: UnixMillis,
    pub threshold_secs: u32,
    /// The current deadline when the obligation is still eligible for reminders.
    pub current_deadline_at: Option<UnixMillis>,
    pub status: Status,
}

// ---- text forms stored in PostgreSQL ------------------------------------------------------------

macro_rules! text_enum {
    ($ty:ty { $($variant:path => $text:literal),+ $(,)? }) => {
        impl $ty {
            // Not every text form is written by name (some SQL spells its literals).
            #[allow(dead_code)]
            pub(crate) fn as_str(self) -> &'static str {
                match self { $($variant => $text),+ }
            }
            pub(crate) fn parse(text: &str) -> Option<Self> {
                match text { $($text => Some($variant),)+ _ => None }
            }
        }
    };
}

text_enum!(Origin { Origin::Esi => "esi", Origin::Manual => "manual" });
text_enum!(ItemsState {
    ItemsState::None => "none",
    ItemsState::Pending => "pending",
    ItemsState::Known => "known",
    ItemsState::Hidden => "hidden",
    ItemsState::Sealed => "sealed",
});
text_enum!(EvidenceKind { EvidenceKind::Accepted => "accepted", EvidenceKind::Completed => "completed" });
text_enum!(ContractKind {
    ContractKind::ItemExchange => "item_exchange",
    ContractKind::Courier => "courier",
});
text_enum!(Role {
    Role::Issuer => "issuer",
    Role::Assignee => "assignee",
    Role::Acceptor => "acceptor",
});
text_enum!(Status {
    Status::Outstanding => "outstanding",
    Status::InProgress => "in_progress",
    Status::Finished => "finished",
    Status::Closed => "closed",
});
text_enum!(Side { Side::Give => "give", Side::Receive => "receive" });
text_enum!(ItemKind {
    ItemKind::Stack => "stack",
    ItemKind::Singleton => "singleton",
    ItemKind::BlueprintCopy => "blueprint_copy",
});
