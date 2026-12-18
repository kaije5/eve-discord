//! Taking a grant away: the player disconnects, a character leaves its workspace, or the whole
//! workspace is erased. The credential is deleted first and in one transaction with the rest of
//! the grant; revoking at EVE and purging fetched data come after and never undo that.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, GrantConsole, GrantError, GrantId,
    PortError, WorkspaceDataEraser, WorkspaceId,
};

use crate::consent::storage_error;
use crate::{Aad, GrantRecord, GrantsService};

impl GrantsService {
    /// Deletes the grant, then revokes its refresh token at EVE when it can still be read, then
    /// purges what the grant's sources stored. Only the purge result is reported.
    async fn remove_grant(&self, record: &GrantRecord) -> Result<(), PortError> {
        let aad = Aad {
            grant_id: record.grant_id.clone(),
            workspace: record.workspace.clone(),
            character: record.character,
        };
        let opened = self.keys.open(&record.sealed, &aad);
        self.store
            .delete(&record.grant_id)
            .await
            .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))?;
        match opened {
            Ok(refresh_token) => {
                if let Err(error) = self.tokens.revoke(&refresh_token).await {
                    tracing::warn!(%error, "revoking a deleted grant at EVE failed");
                }
            }
            Err(error) => {
                tracing::warn!(%error, "a deleted credential could not be read, so it was not revoked");
            }
        }
        self.purge(&record.workspace, record.character, &record.features)
            .await
    }

    async fn purge(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
        features: &[String],
    ) -> Result<(), PortError> {
        let mut failed = None;
        for source in self.registry.sources_for(features) {
            let purged = source.purge(workspace, character).await;
            self.stats
                .purge(if purged.is_ok() { "ok" } else { "error" });
            if let Err(error) = purged {
                tracing::warn!(%error, source = source.spec().source, "purging a source failed");
                failed = Some(error);
            }
        }
        failed.map_or(Ok(()), Err)
    }

    /// Disconnects one grant of `workspace`. A grant of another workspace is `NotFound`.
    pub async fn disconnect(
        &self,
        workspace: &WorkspaceId,
        grant: &GrantId,
    ) -> Result<(), GrantError> {
        let record = self
            .store
            .get(grant)
            .await
            .map_err(|e| storage_error(&e))?
            .filter(|r| &r.workspace == workspace)
            .ok_or(GrantError::NotFound)?;
        // The credentials are gone once this returns; a failed purge is retried by the
        // runner's post-job purge and by character removal, so it is logged, not shown.
        if let Err(error) = self.remove_grant(&record).await {
            tracing::warn!(%error, "grant removed but a purge failed");
        }
        Ok(())
    }
}

impl GrantConsole for GrantsService {
    fn offers(&self) -> Vec<kernel::FeatureOffer> {
        Self::offers(self)
    }

    fn list<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<kernel::GrantView>, GrantError>> {
        Box::pin(Self::list(self, w))
    }

    fn start_consent<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
        features: Vec<String>,
    ) -> BoxFuture<'a, Result<url::Url, GrantError>> {
        Box::pin(Self::start_consent(self, w, c, features))
    }

    fn disconnect<'a>(
        &'a self,
        w: &'a WorkspaceId,
        g: &'a GrantId,
    ) -> BoxFuture<'a, Result<(), GrantError>> {
        Box::pin(Self::disconnect(self, w, g))
    }
}

impl CharacterRemovalListener for GrantsService {
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            let found = self
                .store
                .find(w, c)
                .await
                .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))?;
            if let Some(record) = found {
                return self.remove_grant(&record).await;
            }
            // No grant left (an earlier attempt deleted it): purge every source again.
            let all: Vec<String> = self
                .registry
                .all()
                .iter()
                .map(|s| s.spec().feature.id.to_owned())
                .collect();
            self.purge(w, c, &all).await
        })
    }
}

impl WorkspaceDataEraser for GrantsService {
    fn module(&self) -> &'static str {
        "grants"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            let records = self
                .store
                .for_workspace(w)
                .await
                .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))?;
            let mut failed = None;
            let mut removed = 0_u64;
            for record in &records {
                removed += 1;
                if let Err(error) = self.remove_grant(record).await {
                    failed = Some(error);
                }
            }
            failed.map_or(Ok(removed), Err)
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::Ordering;
    use std::time::Duration;

    use kernel::{
        CharacterRemovalListener, EveCharacterId, GrantCallback, GrantError, GrantId, UnixMillis,
        WorkspaceDataEraser,
    };
    use platform_storage::schedule::{self, ScheduleSpec};

    use crate::testkit::*;

    fn character() -> EveCharacterId {
        EveCharacterId::new(CHARACTER)
    }

    /// Gives the grant a sync-state row and a scheduled sync, as the runner will.
    async fn with_sync_rows(h: &Harness, id: &GrantId) {
        sqlx::query("INSERT INTO grants_sync_state (grant_id, source) VALUES (?, 'assets')")
            .bind(id.as_str())
            .execute(h.db.pool())
            .await
            .unwrap();
        schedule::upsert(
            &h.db,
            &ScheduleSpec {
                schedule_key: format!("grants-sync:{id}:assets"),
                queue: kernel::Queue::AuthRefresh,
                job_type: "grants.sync".to_owned(),
                schema_version: 1,
                payload: serde_json::json!({}),
                interval: Some(Duration::from_secs(3600)),
                first_run_at: UnixMillis(START_MS),
            },
            UnixMillis(START_MS),
        )
        .await
        .unwrap();
    }

    async fn count(h: &Harness, sql: &'static str) -> i64 {
        sqlx::query_scalar(sql)
            .fetch_one(h.db.pool())
            .await
            .unwrap()
    }

    async fn rows(h: &Harness) -> (i64, i64, i64, i64) {
        (
            count(h, "SELECT COUNT(*) FROM grants_grants").await,
            count(h, "SELECT COUNT(*) FROM grants_features").await,
            count(h, "SELECT COUNT(*) FROM grants_sync_state").await,
            count(
                h,
                "SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'",
            )
            .await,
        )
    }

    #[tokio::test]
    async fn disconnect_removes_everything_of_the_grant() {
        let h = harness().await;
        let id = connect(&h).await;
        with_sync_rows(&h, &id).await;
        assert_eq!(rows(&h).await, (1, 1, 1, 1));
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(rows(&h).await, (0, 0, 0, 0));
    }

    #[tokio::test]
    async fn disconnect_of_other_workspace_grant_is_not_found_and_changes_nothing() {
        let h = harness().await;
        let id = connect(&h).await;
        let err = h.svc.disconnect(&ws(OTHER_WS), &id).await.unwrap_err();
        assert_eq!(err, GrantError::NotFound);
        assert_eq!(rows(&h).await.0, 1);
        assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 0);
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn disconnect_of_unknown_grant_is_not_found() {
        let h = harness().await;
        let unknown: GrantId = "0123456789abcdef0123456789abcdef".parse().unwrap();
        assert_eq!(
            h.svc.disconnect(&ws(WS), &unknown).await.unwrap_err(),
            GrantError::NotFound
        );
    }

    #[tokio::test]
    async fn disconnect_revokes_upstream_when_possible() {
        let h = harness().await;
        let id = connect(&h).await;
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(
            h.sso.revoked.lock().unwrap().clone(),
            vec!["refresh-token-1"]
        );
    }

    #[tokio::test]
    async fn disconnect_still_deletes_when_revoke_fails() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.revoke_fails.store(true, Ordering::SeqCst);
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 1);
        assert_eq!(rows(&h).await.0, 0);
    }

    #[tokio::test]
    async fn unreadable_ciphertext_is_still_deleted_without_revoke() {
        let h = harness().await;
        let id = connect(&h).await;
        sqlx::query("UPDATE grants_grants SET key_id = 'ffffffff'")
            .execute(h.db.pool())
            .await
            .unwrap();
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 0);
        assert_eq!(rows(&h).await.0, 0);
    }

    #[tokio::test]
    async fn disconnect_purges_every_source_of_its_features() {
        let h = harness().await;
        let id = connect(&h).await;
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn disconnect_succeeds_when_a_purge_fails_because_credentials_are_gone() {
        let h = harness().await;
        let id = connect(&h).await;
        h.source.fail_purge.store(true, Ordering::SeqCst);
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(rows(&h).await.0, 0);
    }

    #[tokio::test]
    async fn character_removed_deletes_its_grant_only() {
        let h = harness().await;
        let first = connect(&h).await;
        h.characters.set(WS, 99, Some(OWNER));
        {
            let mut id = h.sso.identity.lock().unwrap();
            id.character = 99;
        }
        let url = h
            .svc
            .start_consent(&ws(WS), EveCharacterId::new(99), vec!["assets".into()])
            .await
            .unwrap();
        let state = url
            .query_pairs()
            .find(|(k, _)| k == "state")
            .unwrap()
            .1
            .into_owned();
        let second = GrantCallback::complete(&*h.svc, &state, "c", Some(&ws(WS)))
            .await
            .unwrap();
        assert_ne!(first, second);
        h.svc.character_removed(&ws(WS), character()).await.unwrap();
        assert!(h.store.get(&first).await.unwrap().is_none());
        assert!(h.store.get(&second).await.unwrap().is_some());
    }

    #[tokio::test]
    async fn character_removed_without_a_grant_still_purges_every_source() {
        let h = harness().await;
        h.svc.character_removed(&ws(WS), character()).await.unwrap();
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn character_removed_reports_a_failed_purge_but_credentials_are_gone() {
        let h = harness().await;
        let id = connect(&h).await;
        h.source.fail_purge.store(true, Ordering::SeqCst);
        let err = h.svc.character_removed(&ws(WS), character()).await;
        assert!(err.is_err());
        assert!(h.store.get(&id).await.unwrap().is_none());
        // A retry purges again even though the grant is gone.
        h.source.fail_purge.store(false, Ordering::SeqCst);
        h.svc.character_removed(&ws(WS), character()).await.unwrap();
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 2);
    }

    #[tokio::test]
    async fn erase_workspace_is_idempotent_and_returns_rows() {
        let h = harness().await;
        connect(&h).await;
        assert_eq!(h.svc.erase_workspace(&ws(WS)).await.unwrap(), 1);
        assert_eq!(h.svc.erase_workspace(&ws(WS)).await.unwrap(), 0);
        assert_eq!(rows(&h).await.0, 0);
        assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn erase_workspace_leaves_other_workspaces_alone() {
        let h = harness().await;
        connect(&h).await;
        assert_eq!(h.svc.erase_workspace(&ws(OTHER_WS)).await.unwrap(), 0);
        assert_eq!(rows(&h).await.0, 1);
    }
}
