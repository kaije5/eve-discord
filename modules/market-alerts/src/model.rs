//! Application-level alert records: what is stored, independent of PostgreSQL types.

use kernel::{DiscordUserId, MarketId, PriceSide, Scope, UnixMillis};
use rust_decimal::Decimal;

use crate::domain::{EvalState, Threshold};

/// The number users see and type. Unique across users; ownership is checked on every use.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct AlertId(pub i64);

/// Lifecycle, independent of the evaluation phase (master prompt 10.1).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Status {
    Active,
    Paused,
    /// A one-time alert after its first durable event.
    Completed,
    /// Soft-deleted: kept for its event history until retention, invisible to the user.
    Deleted,
}

impl Status {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Active => "active",
            Self::Paused => "paused",
            Self::Completed => "completed",
            Self::Deleted => "deleted",
        }
    }

    #[must_use]
    pub fn parse(text: &str) -> Option<Self> {
        Some(match text {
            "active" => Self::Active,
            "paused" => Self::Paused,
            "completed" => Self::Completed,
            "deleted" => Self::Deleted,
            _ => return None,
        })
    }
}

/// What a user asks for when creating an alert.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AlertSpec {
    pub market: MarketId,
    pub scope: Scope,
    pub side: PriceSide,
    pub threshold: Threshold,
    pub repeat: bool,
}

/// A stored alert with its evaluation state.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredAlert {
    pub id: AlertId,
    pub owner: DiscordUserId,
    pub demand_key: String,
    pub spec: AlertSpec,
    pub cooldown_ms: u64,
    pub hysteresis: Decimal,
    pub status: Status,
    pub state: EvalState,
    pub version: i64,
    pub last_observed_at: Option<UnixMillis>,
    pub last_evaluated_at: Option<UnixMillis>,
    pub created_at: UnixMillis,
}

/// Holder keys of this module in the shared market demand (ADR 0021).
pub const HOLDER_PREFIX: &str = "market-alerts:";

impl StoredAlert {
    #[must_use]
    pub fn holder(&self) -> String {
        holder_key(&self.demand_key)
    }
}

#[must_use]
pub fn holder_key(demand_key: &str) -> String {
    format!("{HOLDER_PREFIX}{demand_key}")
}

/// What happened to a crossing's notification, decided when the event is recorded.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Delivery {
    /// To be sent (Phase 6 delivers these).
    Pending,
    Sent,
    Failed,
    Cancelled,
    Sending,
    SuppressedCooldown,
    SuppressedNoConsent,
    SuppressedBlocked,
}

impl Delivery {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Pending => "pending",
            Self::Sent => "sent",
            Self::Failed => "failed",
            Self::Cancelled => "cancelled",
            Self::Sending => "sending",
            Self::SuppressedCooldown => "suppressed_cooldown",
            Self::SuppressedNoConsent => "suppressed_no_consent",
            Self::SuppressedBlocked => "suppressed_blocked",
        }
    }

    #[must_use]
    pub fn parse(text: &str) -> Option<Self> {
        Some(match text {
            "pending" => Self::Pending,
            "sent" => Self::Sent,
            "failed" | "blocking" => Self::Failed,
            "cancelled" => Self::Cancelled,
            "sending" => Self::Sending,
            "suppressed_cooldown" => Self::SuppressedCooldown,
            "suppressed_no_consent" => Self::SuppressedNoConsent,
            "suppressed_blocked" => Self::SuppressedBlocked,
            _ => return None,
        })
    }
}

/// A durable alert event, one per crossing.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AlertEvent {
    pub alert: AlertId,
    pub owner: DiscordUserId,
    pub triggered: bool,
    pub price: kernel::Isk,
    pub baseline: Option<kernel::Isk>,
    pub deviation: Option<Decimal>,
    pub observed_at: UnixMillis,
    pub delivery: Delivery,
    pub created_at: UnixMillis,
}
