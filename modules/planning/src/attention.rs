//! What the planning module tells the Today page (L02, ADR 0038): the exceptions of active goals.
//! Reading goals refreshes them first (ADR 0037), so the exceptions are current.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, ExceptionKind, GoalState, GoalView,
    PlanningConsole, WorkspaceId,
};

/// Planning's [`AttentionSource`], over the module's own console.
pub struct PlanningAttention {
    console: Arc<dyn PlanningConsole>,
}

impl PlanningAttention {
    #[must_use]
    pub fn new(console: Arc<dyn PlanningConsole>) -> Self {
        Self { console }
    }
}

impl AttentionSource for PlanningAttention {
    fn module(&self) -> &'static str {
        "planning"
    }

    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            self.console
                .overview(w)
                .await
                .map(|o| attention_items(&o.goals))
                .map_err(|_| AttentionError::Unavailable)
        })
    }
}

pub(crate) fn attention_items(goals: &[GoalView]) -> Vec<AttentionItem> {
    let mut items = Vec::new();
    for goal in goals.iter().filter(|g| g.state == GoalState::Active) {
        for e in &goal.exceptions {
            let revision = goal
                .lines
                .iter()
                .find(|l| l.line_no == e.line_no)
                .map_or(0, |l| l.revision);
            let (kind, detail) = match e.kind {
                ExceptionKind::MissedPickup => (
                    "missed",
                    "A pickup you committed to was missed. Replan the line to wait again or to buy.",
                ),
                ExceptionKind::CommittedOutdated => (
                    "outdated",
                    "A suggestion you committed to no longer matches the goal. Check it before relying on it.",
                ),
            };
            items.push(AttentionItem {
                key: format!("planning:{}:{}:{kind}", goal.id, e.line_no),
                source: "planning",
                band: Band::Blocked,
                rank: 0,
                due: None,
                title: goal.name.clone(),
                detail: Some(detail.to_owned()),
                link: "/app/planning".to_owned(),
                observed_at: None,
                evidence: format!("{kind};rev={revision}"),
            });
        }
    }
    items
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::{ExceptionView, LinePolicy, LinePosition, StockSource, TypeId};

    fn goal(state: GoalState, exceptions: Vec<ExceptionView>, revision: u32) -> GoalView {
        GoalView {
            id: "g1".to_owned(),
            name: "Two Hulks".to_owned(),
            product_type_id: TypeId::new(1),
            units: 2,
            source: StockSource::Manual,
            location_id: 1,
            state,
            version: 1,
            plan_id: None,
            inputs_consumed: false,
            delivered_output: None,
            surplus_exportable: 0,
            exported: 0,
            lines: vec![LinePosition {
                line_no: 1,
                revision,
                type_id: TypeId::new(34),
                quantity: 10,
                policy: LinePolicy::Wait,
                received: 0,
                needed_now: 0,
                expected_locally: 0,
                still_to_buy: 10,
                blocked: true,
            }],
            suggestions: vec![],
            exceptions,
        }
    }

    fn missed() -> ExceptionView {
        ExceptionView {
            goal_id: "g1".to_owned(),
            line_no: 1,
            kind: ExceptionKind::MissedPickup,
        }
    }

    #[test]
    fn each_exception_is_a_blocked_goal_item_with_a_stable_key() {
        let g = goal(GoalState::Active, vec![missed()], 1);
        let a = attention_items(std::slice::from_ref(&g));
        let b = attention_items(&[g]);
        assert_eq!(a.len(), 1);
        assert_eq!(a[0].band, Band::Blocked);
        assert_eq!(a[0].link, "/app/planning");
        assert_eq!(a[0].title, "Two Hulks");
        assert_eq!(a[0].key, b[0].key);
        assert!(a[0].key.starts_with("planning:g1:1:"));
    }

    #[test]
    fn both_exception_kinds_get_different_keys_and_wording() {
        let outdated = ExceptionView {
            kind: ExceptionKind::CommittedOutdated,
            ..missed()
        };
        let items = attention_items(&[goal(GoalState::Active, vec![missed(), outdated], 1)]);
        assert_eq!(items.len(), 2);
        assert_ne!(items[0].key, items[1].key);
        assert_ne!(items[0].detail, items[1].detail);
    }

    #[test]
    fn replanning_raises_the_revision_and_so_the_evidence() {
        let before = attention_items(&[goal(GoalState::Active, vec![missed()], 1)]);
        let after = attention_items(&[goal(GoalState::Active, vec![missed()], 2)]);
        assert_ne!(before[0].evidence, after[0].evidence);
    }

    #[test]
    fn goals_without_exceptions_or_not_active_have_no_item() {
        assert!(attention_items(&[goal(GoalState::Active, vec![], 1)]).is_empty());
        assert!(attention_items(&[goal(GoalState::Cancelled, vec![missed()], 1)]).is_empty());
    }
}
