//! What the grants module tells the Today page (L02, ADR 0038): permissions that need the pilot
//! to reconnect, and syncs that are stale or failing. Nothing here shows a token or a scope.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, GrantConsole, GrantStatus, GrantView,
    SyncState, WorkspaceId,
};

/// Grants' [`AttentionSource`], over the module's own console.
pub struct GrantsAttention {
    console: Arc<dyn GrantConsole>,
}

impl GrantsAttention {
    #[must_use]
    pub fn new(console: Arc<dyn GrantConsole>) -> Self {
        Self { console }
    }
}

impl AttentionSource for GrantsAttention {
    fn module(&self) -> &'static str {
        "grants"
    }

    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            self.console
                .list(w)
                .await
                .map(|grants| attention_items(&grants))
                .map_err(|_| AttentionError::Unavailable)
        })
    }
}

pub(crate) fn attention_items(grants: &[GrantView]) -> Vec<AttentionItem> {
    let mut items = Vec::new();
    for g in grants {
        if g.status == GrantStatus::NeedsReauth {
            items.push(AttentionItem {
                key: format!("grants:reauth:{}", g.grant_id),
                source: "grants",
                band: Band::NeedsNow,
                rank: 0,
                due: None,
                title: "A character's EVE permission needs reconnecting".to_owned(),
                detail: Some(
                    "EVE stopped accepting it, so its data is not updating. Reconnect it in Settings."
                        .to_owned(),
                ),
                link: "/app/settings".to_owned(),
                observed_at: None,
                evidence: "reauth".to_owned(),
            });
            continue;
        }
        for s in &g.sources {
            let (state, words) = match s.state {
                SyncState::Ok | SyncState::ReauthRequired => continue,
                SyncState::Stale => ("stale", "is out of date"),
                SyncState::RateLimited => ("rate_limited", "is waiting on EVE's rate limit"),
                SyncState::UpstreamError => ("upstream_error", "hit an error from EVE"),
            };
            items.push(AttentionItem {
                key: format!("grants:sync:{}:{}", g.grant_id, s.source),
                source: "grants",
                band: Band::WorthALook,
                rank: 5,
                due: None,
                title: format!("The {} data {words}", s.source),
                detail: Some("It is retried automatically. If it stays this way, reconnect the permission in Settings.".to_owned()),
                link: "/app/settings".to_owned(),
                observed_at: s.last_complete_at,
                evidence: state.to_owned(),
            });
        }
    }
    items
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::UnixMillis;
    use kernel::{EveCharacterId, GrantStatus, SourceStatusView};

    const GRANT: &str = "0123456789abcdef0123456789abcdef";

    fn grant(status: GrantStatus, sources: Vec<(SyncState, Option<i64>)>) -> GrantView {
        GrantView {
            grant_id: GRANT.parse().unwrap(),
            character_id: EveCharacterId::new(1),
            scopes: vec![],
            features: vec![],
            status,
            sources: sources
                .into_iter()
                .enumerate()
                .map(|(i, (state, last))| SourceStatusView {
                    source: format!("source{i}"),
                    last_complete_at: last.map(UnixMillis),
                    next_eligible_at: None,
                    state,
                })
                .collect(),
        }
    }

    #[test]
    fn a_grant_needing_reauthorization_needs_you_now() {
        let items = attention_items(&[grant(
            GrantStatus::NeedsReauth,
            vec![(SyncState::ReauthRequired, None)],
        )]);
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].band, Band::NeedsNow);
        assert_eq!(items[0].key, format!("grants:reauth:{GRANT}"));
        assert_eq!(items[0].link, "/app/settings");
    }

    #[test]
    fn stale_rate_limited_and_failing_sources_are_worth_a_look() {
        let items = attention_items(&[grant(
            GrantStatus::Active,
            vec![
                (SyncState::Stale, Some(10)),
                (SyncState::RateLimited, Some(10)),
                (SyncState::UpstreamError, None),
                (SyncState::Ok, Some(10)),
            ],
        )]);
        assert_eq!(items.len(), 3);
        assert!(items.iter().all(|i| i.band == Band::WorthALook));
        assert_eq!(items[0].observed_at, Some(UnixMillis(10)));
    }

    #[test]
    fn a_healthy_grant_has_no_item() {
        assert!(
            attention_items(&[grant(GrantStatus::Active, vec![(SyncState::Ok, Some(1))])])
                .is_empty()
        );
    }

    #[test]
    fn recovery_removes_the_item() {
        let down = attention_items(&[grant(
            GrantStatus::Active,
            vec![(SyncState::Stale, Some(1))],
        )]);
        let up = attention_items(&[grant(GrantStatus::Active, vec![(SyncState::Ok, Some(2))])]);
        assert_eq!(down.len(), 1);
        assert!(up.is_empty());
    }
}
