//! What the logistics module tells the Today page (L02, ADR 0038): trips whose goods are still in
//! the pilot's custody (collected, not yet delivered, returned or lost).

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, TripConsole, TripSummary, WorkspaceId,
};

/// Logistics' [`AttentionSource`], over the module's own console.
pub struct TripsAttention {
    console: Arc<dyn TripConsole>,
}

impl TripsAttention {
    #[must_use]
    pub fn new(console: Arc<dyn TripConsole>) -> Self {
        Self { console }
    }
}

impl AttentionSource for TripsAttention {
    fn module(&self) -> &'static str {
        "logistics"
    }

    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            self.console
                .list(w)
                .await
                .map(|trips| attention_items(&trips))
                .map_err(|_| AttentionError::Unavailable)
        })
    }
}

pub(crate) fn attention_items(trips: &[TripSummary]) -> Vec<AttentionItem> {
    trips
        .iter()
        .filter(|t| t.custody_open && t.in_custody > 0)
        .map(|t| AttentionItem {
            key: format!("logistics:custody:{}", t.id),
            source: "logistics",
            band: Band::NeedsNow,
            rank: 1,
            due: None,
            title: t.name.clone(),
            detail: Some(format!(
                "{} units are in your custody. Deliver them, return them to stock or mark them lost.",
                t.in_custody
            )),
            link: "/app/logistics/trips".to_owned(),
            observed_at: Some(t.updated_at),
            evidence: format!("{:?};custody={}", t.phase, t.in_custody),
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::UnixMillis;
    use kernel::{TripPhase, TripSummary};

    fn trip(id: &str, phase: TripPhase, in_custody: u64) -> TripSummary {
        TripSummary {
            id: id.to_owned(),
            name: "Jita run".to_owned(),
            version: 1,
            phase,
            custody_open: in_custody > 0,
            updated_at: UnixMillis(5),
            to_collect: 0,
            in_custody,
        }
    }

    #[test]
    fn goods_in_custody_need_you_now() {
        let items = attention_items(&[trip("t1", TripPhase::InTransit, 40)]);
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].band, Band::NeedsNow);
        assert_eq!(items[0].key, "logistics:custody:t1");
        assert_eq!(items[0].link, "/app/logistics/trips");
        assert_eq!(items[0].title, "Jita run");
    }

    #[test]
    fn evidence_changes_when_the_custody_changes() {
        let a = attention_items(&[trip("t1", TripPhase::InTransit, 40)]);
        let b = attention_items(&[trip("t1", TripPhase::PartiallyDelivered, 10)]);
        assert_ne!(a[0].evidence, b[0].evidence);
    }

    #[test]
    fn nothing_in_custody_means_no_item() {
        let items = attention_items(&[
            trip("t1", TripPhase::Reconciled, 0),
            trip("t2", TripPhase::Allocated, 0),
        ]);
        assert!(items.is_empty());
    }

    #[test]
    fn a_cancelled_trip_still_holding_goods_is_listed() {
        assert_eq!(
            attention_items(&[trip("t1", TripPhase::Cancelled, 3)]).len(),
            1
        );
    }
}
