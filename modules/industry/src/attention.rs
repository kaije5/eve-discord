//! What the industry module tells the Today page (L02, ADR 0038): jobs whose end time passed and
//! whose output was not delivered. That output is not stock until the pilot records it.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, IndustryConsole, JobStatus, PlanView,
    UnixMillis, WorkspaceId,
};

/// Industry's [`AttentionSource`], over the module's own console.
pub struct IndustryAttention {
    console: Arc<dyn IndustryConsole>,
}

impl IndustryAttention {
    #[must_use]
    pub fn new(console: Arc<dyn IndustryConsole>) -> Self {
        Self { console }
    }
}

impl AttentionSource for IndustryAttention {
    fn module(&self) -> &'static str {
        "industry"
    }

    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            self.console
                .overview(w)
                .await
                .map(|o| attention_items(&o.plans))
                .map_err(|_| AttentionError::Unavailable)
        })
    }
}

pub(crate) fn attention_items(plans: &[PlanView]) -> Vec<AttentionItem> {
    plans
        .iter()
        .filter(|p| p.status == JobStatus::Finished)
        .map(|p| AttentionItem {
            key: format!("industry:finished:{}", p.id),
            source: "industry",
            band: Band::NeedsNow,
            rank: 0,
            due: p.ends_at,
            title: p.name.clone(),
            detail: Some(
                "The job has finished. Collect the output in game, then record the delivery. Until then it is not stock."
                    .to_owned(),
            ),
            link: "/app/industry".to_owned(),
            observed_at: None,
            evidence: format!("finished;end={:?}", p.ends_at.map(UnixMillis::as_i64)),
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::{PlanView, TypeId};

    fn plan(id: &str, status: JobStatus, ends: Option<i64>) -> PlanView {
        PlanView {
            id: id.to_owned(),
            name: "Hulk hull".to_owned(),
            blueprint_id: "b".to_owned(),
            product_type_id: TypeId::new(1),
            runs: 1,
            facility_modifiers_bp: vec![],
            inputs: vec![],
            status,
            ends_at: ends.map(UnixMillis),
            install_fee: None,
            expected_output: 1,
            delivered_output: None,
            version: 1,
        }
    }

    #[test]
    fn a_finished_job_without_delivery_needs_you_now_due_at_its_end() {
        let items = attention_items(&[plan("p1", JobStatus::Finished, Some(900))]);
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].band, Band::NeedsNow);
        assert_eq!(items[0].due, Some(UnixMillis(900)));
        assert_eq!(items[0].key, "industry:finished:p1");
        assert_eq!(items[0].link, "/app/industry");
        assert_eq!(items[0].title, "Hulk hull");
    }

    #[test]
    fn running_delivered_reserved_and_cancelled_jobs_have_no_item() {
        let items = attention_items(&[
            plan("a", JobStatus::Running, Some(5)),
            plan("b", JobStatus::Delivered, Some(5)),
            plan("c", JobStatus::Reserved, None),
            plan("d", JobStatus::Cancelled, None),
        ]);
        assert!(items.is_empty());
    }

    #[test]
    fn delivery_removes_the_item() {
        let before = attention_items(&[plan("p1", JobStatus::Finished, Some(900))]);
        let after = attention_items(&[plan("p1", JobStatus::Delivered, Some(900))]);
        assert_eq!(before.len(), 1);
        assert!(after.is_empty());
    }
}
