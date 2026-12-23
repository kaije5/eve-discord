//! Ports and shared types for the Today page (L02, ADR 0038). Each module implements
//! [`AttentionSource`] over its own data; the `today` module merges the answers and the web layer
//! reaches them through [`TodayConsole`]. Items are derived on every read: they leave when the
//! evidence behind them changes, never because someone clicked "done".

use futures_util::future::BoxFuture;

use crate::{UnixMillis, WorkspaceId};

/// Where an item sits on the page, most urgent first (the derived order is the display order).
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum Band {
    /// Something breaks or costs ISK if ignored.
    NeedsNow,
    /// A goal is stuck on something the pilot can fix.
    Blocked,
    /// Optional; never buries the urgent bands.
    WorthALook,
}

/// One thing that needs the pilot. `key` is stable for the same situation and unique inside a
/// workspace; it is never shown. `evidence` fingerprints the facts the item rests on: a snooze
/// holds only while it stays equal.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AttentionItem {
    pub key: String,
    pub source: &'static str,
    pub band: Band,
    /// Order inside a band when due times tie; lower is first.
    pub rank: u8,
    pub due: Option<UnixMillis>,
    pub title: String,
    pub detail: Option<String>,
    /// A path under `/app/`.
    pub link: String,
    /// When the data behind the item was read, if the module knows.
    pub observed_at: Option<UnixMillis>,
    pub evidence: String,
}

/// Why a source gave no items. `Disabled` is not a failure: the module is off.
#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum AttentionError {
    #[error("the module is switched off")]
    Disabled,
    #[error("the module could not be read")]
    Unavailable,
}

/// A module's view of what needs the pilot. Takes only the workspace; authorization is the
/// caller's (the session's workspace).
pub trait AttentionSource: Send + Sync {
    fn module(&self) -> &'static str;
    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>>;
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SourceState {
    Ok,
    Unavailable,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SourceReport {
    pub module: &'static str,
    pub state: SourceState,
}

/// What Today shows: ranked items, snoozed ones apart, and which sources answered.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TodayView {
    pub items: Vec<AttentionItem>,
    pub snoozed: Vec<AttentionItem>,
    pub sources: Vec<SourceReport>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum TodayError {
    /// The key is not a current item of the workspace (or was never one).
    #[error("not found")]
    NotFound,
    #[error("too many snoozed items; show some again first")]
    TooMany,
    #[error("today is unavailable")]
    Unavailable,
}

/// What the web layer calls. Every method takes the workspace of the signed-in session.
pub trait TodayConsole: Send + Sync {
    fn overview<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<TodayView, TodayError>>;
    /// Hides the item until its evidence changes. Repeating it is safe.
    fn snooze<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>>;
    fn unsnooze<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bands_order_most_urgent_first() {
        assert!(Band::NeedsNow < Band::Blocked);
        assert!(Band::Blocked < Band::WorthALook);
    }

    #[test]
    fn error_text_is_safe_to_show() {
        for e in [
            TodayError::NotFound,
            TodayError::TooMany,
            TodayError::Unavailable,
        ] {
            assert!(!e.to_string().is_empty());
        }
    }
}
