//! Tells the obligations module when a character's assets were last observed (kernel port
//! `AssetObservations`), so a settled contract is reviewed only against a fresh asset read.

use futures_util::future::BoxFuture;
use kernel::{
    AssetObservations, ErrorCategory, EveCharacterId, PortError, UnixMillis, WorkspaceId,
};

use crate::InventoryStore;

impl AssetObservations for InventoryStore {
    fn latest<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<Option<UnixMillis>, PortError>> {
        Box::pin(async move {
            let meta = self.current_meta(w, c).await.map_err(|error| {
                tracing::warn!(%error, "could not read the asset snapshot time");
                PortError::new(
                    ErrorCategory::TransientInfra,
                    "asset snapshot lookup failed",
                )
            })?;
            // ESI's own generation time when it sent one, else when the list was committed.
            Ok(meta.map(|m| m.observed_at.unwrap_or(m.committed_at)))
        })
    }
}

#[cfg(test)]
mod tests {
    use kernel::AssetObservations;

    use super::*;
    use crate::testkit::{character, group, test_db, ws, JITA, OTHER_WS, WS};
    use crate::SnapshotCommit;

    fn commit(observed: Option<i64>, now: i64) -> SnapshotCommit {
        SnapshotCommit {
            workspace: ws(WS),
            character: character(),
            observed_at: observed.map(UnixMillis),
            now: UnixMillis(now),
            skipped_invalid: 0,
            groups: vec![group(JITA, 34, 10)],
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_latest_observation_is_esi_time_else_commit_time_and_never_another_workspace() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        assert_eq!(store.latest(&ws(WS), character()).await.unwrap(), None);
        store
            .commit_snapshot(&commit(Some(900), 1_000))
            .await
            .unwrap();
        assert_eq!(
            store.latest(&ws(WS), character()).await.unwrap(),
            Some(UnixMillis(900))
        );
        store.commit_snapshot(&commit(None, 2_000)).await.unwrap();
        assert_eq!(
            store.latest(&ws(WS), character()).await.unwrap(),
            Some(UnixMillis(2_000))
        );
        assert_eq!(
            store.latest(&ws(OTHER_WS), character()).await.unwrap(),
            None
        );
    }
}
