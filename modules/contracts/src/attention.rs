//! What the contracts module tells the Today page (L02, ADR 0039): accepted obligations whose
//! deadline is within a day or past, and contracts whose records need a look.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, Clock, ObligationsConsole,
    ObligationsOverview, UnixMillis, WorkspaceId,
};

const HORIZON_MS: i64 = 24 * 3_600_000;
const LINK: &str = "/app/logistics/obligations";

/// Contracts' [`AttentionSource`], over the module's own console.
pub struct ContractsAttention {
    console: Arc<dyn ObligationsConsole>,
    clock: Arc<dyn Clock>,
}

impl ContractsAttention {
    #[must_use]
    pub fn new(console: Arc<dyn ObligationsConsole>, clock: Arc<dyn Clock>) -> Self {
        Self { console, clock }
    }
}

impl AttentionSource for ContractsAttention {
    fn module(&self) -> &'static str {
        "contracts"
    }

    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            self.console
                .overview(w)
                .await
                .map(|o| attention_items(&o, self.clock.now()))
                .map_err(|_| AttentionError::Unavailable)
        })
    }
}

pub(crate) fn attention_items(
    overview: &ObligationsOverview,
    now: UnixMillis,
) -> Vec<AttentionItem> {
    let mut items = Vec::new();
    for o in &overview.obligations {
        let live = matches!(o.phase, "open" | "expired" | "in_progress" | "overdue");
        let late = matches!(o.phase, "overdue" | "expired");
        if let (true, Some(deadline)) = (live, o.deadline_at) {
            if late || deadline.as_i64() <= now.as_i64().saturating_add(HORIZON_MS) {
                items.push(AttentionItem {
                    key: format!("contracts:deadline:{}", o.id),
                    source: "contracts",
                    band: Band::NeedsNow,
                    rank: 0,
                    due: Some(deadline),
                    title: o.title.clone(),
                    detail: Some(if late {
                        "The deadline has passed.".to_owned()
                    } else {
                        "The deadline is close.".to_owned()
                    }),
                    link: LINK.to_owned(),
                    observed_at: Some(o.updated_at),
                    evidence: format!("deadline={};{}", deadline.as_i64(), o.phase),
                });
            }
        }
        let mut reasons = Vec::new();
        let finished = matches!(o.phase, "closed");
        if o.vanished && !finished {
            reasons.push("EVE no longer lists this contract.");
        }
        if o.evidence_conflict {
            reasons.push("The acceptance records disagree.");
        }
        if o.reconciliation == "needs_review" {
            reasons.push("The goods have not been reconciled; review it.");
        }
        if !reasons.is_empty() {
            items.push(AttentionItem {
                key: format!("contracts:review:{}", o.id),
                source: "contracts",
                band: Band::WorthALook,
                rank: 5,
                due: None,
                title: o.title.clone(),
                detail: Some(reasons.join(" ")),
                link: LINK.to_owned(),
                observed_at: Some(o.updated_at),
                evidence: reasons.join("|"),
            });
        }
    }
    items
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::{ObligationView, ObligationsOverview};

    const NOW: UnixMillis = UnixMillis(1_800_000_000_000);
    const HOUR: i64 = 3_600_000;

    fn obligation(id: &str, phase: &'static str, deadline: Option<i64>) -> ObligationView {
        ObligationView {
            id: id.to_owned(),
            origin: "esi",
            kind: "courier",
            role: Some("acceptor"),
            phase,
            title: "Courier to Jita".to_owned(),
            character_id: None,
            contract_id: None,
            start: None,
            end: None,
            isk_in: 0,
            isk_out: 0,
            collateral: 0,
            volume_micro_m3: None,
            deadline_at: deadline.map(|d| UnixMillis(NOW.0 + d)),
            issued_at: None,
            accepted_at: None,
            completed_at: None,
            items_state: "none",
            items: vec![],
            appraisal: None,
            appraisal_note: None,
            stock: vec![],
            evidence: vec![],
            evidence_conflict: false,
            vanished: false,
            reconciliation: "not_required",
            version: 1,
            updated_at: UnixMillis(NOW.0 - HOUR),
        }
    }

    fn overview(o: Vec<ObligationView>) -> ObligationsOverview {
        ObligationsOverview {
            obligations: o,
            sources: vec![],
            imports_enabled: true,
            reminders_enabled: true,
            committed_volume_micro_m3: 0,
        }
    }

    #[test]
    fn deadline_within_a_day_needs_you_now_with_its_due_time() {
        let items = attention_items(
            &overview(vec![obligation("a", "in_progress", Some(3 * HOUR))]),
            NOW,
        );
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].band, Band::NeedsNow);
        assert_eq!(items[0].due, Some(UnixMillis(NOW.0 + 3 * HOUR)));
        assert_eq!(items[0].link, "/app/logistics/obligations");
        assert_eq!(items[0].key, "contracts:deadline:a");
    }

    #[test]
    fn deadline_in_three_days_and_settled_contracts_have_no_item() {
        let far = obligation("a", "in_progress", Some(72 * HOUR));
        let settled = obligation("b", "settled", Some(-HOUR));
        let closed = obligation("c", "closed", Some(HOUR));
        assert!(attention_items(&overview(vec![far, settled, closed]), NOW).is_empty());
    }

    #[test]
    fn overdue_is_listed_and_its_evidence_differs_from_in_progress() {
        let soon = attention_items(
            &overview(vec![obligation("a", "in_progress", Some(HOUR))]),
            NOW,
        );
        let late = attention_items(
            &overview(vec![obligation("a", "overdue", Some(-HOUR))]),
            NOW,
        );
        assert_eq!(late.len(), 1);
        assert_ne!(soon[0].evidence, late[0].evidence);
    }

    #[test]
    fn vanished_conflicting_or_unreconciled_contracts_are_worth_a_look() {
        let mut vanished = obligation("v", "open", None);
        vanished.vanished = true;
        let mut conflict = obligation("c", "in_progress", None);
        conflict.evidence_conflict = true;
        let mut review = obligation("r", "settled", None);
        review.reconciliation = "needs_review";
        let items = attention_items(&overview(vec![vanished, conflict, review]), NOW);
        assert_eq!(items.len(), 3);
        assert!(items.iter().all(|i| i.band == Band::WorthALook));
        assert!(items.iter().all(|i| i.key.starts_with("contracts:review:")));
    }

    #[test]
    fn open_and_expired_contracts_with_a_deadline_are_listed() {
        let soon = attention_items(&overview(vec![obligation("o", "open", Some(HOUR))]), NOW);
        assert_eq!(soon.len(), 1);
        assert_eq!(soon[0].band, Band::NeedsNow);
        let gone = attention_items(
            &overview(vec![obligation("e", "expired", Some(-HOUR))]),
            NOW,
        );
        assert_eq!(gone.len(), 1);
        assert_eq!(gone[0].detail.as_deref(), Some("The deadline has passed."));
        let far = attention_items(
            &overview(vec![obligation("f", "open", Some(HORIZON_MS * 3))]),
            NOW,
        );
        assert!(far.is_empty());
    }
}
