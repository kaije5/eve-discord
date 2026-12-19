//! Taking a grant away: the player disconnects, a character leaves its workspace, or the whole
//! workspace is erased. The credential is deleted first and in one transaction with the rest of
//! the grant; revoking at EVE and purging fetched data come after and never undo that.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, GrantConsole, GrantError, GrantId,
    PortError, WorkspaceDataEraser, WorkspaceId,
};

use secrecy::SecretString;

use crate::consent::storage_error;
use crate::{Aad, GrantRecord, GrantsService};

impl GrantsService {
    /// Deletes the grant (and records the purge its sources owe) in one transaction, and
    /// returns the refresh token when it can still be read, for revoking. A failed delete is an
    /// error: the credential is then still stored and still works.
    async fn delete_grant(&self, record: &GrantRecord) -> Result<Option<SecretString>, PortError> {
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
            Ok(token) => Ok(Some(token)),
            Err(error) => {
                tracing::warn!(%error, "a deleted credential could not be read, so it was not revoked");
                Ok(None)
            }
        }
    }

    /// What follows a successful delete: ask EVE to revoke, then purge what the sources stored.
    /// Only the purge result is reported; the purge stays owed until it succeeds.
    async fn finish_removal(
        &self,
        record: &GrantRecord,
        token: Option<SecretString>,
    ) -> Result<(), PortError> {
        if let Some(token) = token {
            if let Err(error) = self.tokens.revoke(&token).await {
                tracing::warn!(%error, "revoking a deleted grant at EVE failed");
            }
        }
        crate::purge::settle(
            &self.store,
            &self.registry,
            &self.stats,
            Some(&record.workspace),
            Some(record.character),
        )
        .await
    }

    pub(crate) async fn remove_grant(&self, record: &GrantRecord) -> Result<(), PortError> {
        let token = self.delete_grant(record).await?;
        self.finish_removal(record, token).await
    }

    /// Retries every purge a removed grant still owes. Run by the periodic job.
    pub async fn sweep_purges(&self) -> Result<(), PortError> {
        crate::purge::settle(&self.store, &self.registry, &self.stats, None, None).await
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
        // A failed delete means the credential and its schedules are still live: say so.
        let token = self.delete_grant(&record).await.map_err(|error| {
            tracing::warn!(category = ?error.category, "disconnect could not delete the grant");
            GrantError::Unavailable
        })?;
        // From here the credential is gone. A failed purge stays owed and is retried by the
        // sweep, workspace erasure and character removal, so it is logged, not shown.
        if let Err(error) = self.finish_removal(&record, token).await {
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
            // No grant left (an earlier attempt deleted it, or the character never had one):
            // finish what is owed, then purge every source once more.
            crate::purge::settle(&self.store, &self.registry, &self.stats, Some(w), Some(c))
                .await?;
            let all: Vec<String> = self
                .registry
                .all()
                .iter()
                .map(|s| s.spec().feature.id.to_owned())
                .collect();
            crate::purge::purge_sources(&self.registry, &self.stats, w, c, &all).await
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
            // Purges owed by grants removed earlier (a failed attempt, an owner change) are not
            // reachable through grant rows: finish them before reporting the workspace erased.
            if let Err(error) =
                crate::purge::settle(&self.store, &self.registry, &self.stats, Some(w), None).await
            {
                failed = Some(error);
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
        sqlx::query("INSERT INTO grants_sync_state (grant_id, source) VALUES ($1, 'assets')")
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disconnect_removes_everything_of_the_grant() {
        let h = harness().await;
        let id = connect(&h).await;
        with_sync_rows(&h, &id).await;
        assert_eq!(rows(&h).await, (1, 1, 1, 1));
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(rows(&h).await, (0, 0, 0, 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disconnect_of_unknown_grant_is_not_found() {
        let h = harness().await;
        let unknown: GrantId = "0123456789abcdef0123456789abcdef".parse().unwrap();
        assert_eq!(
            h.svc.disconnect(&ws(WS), &unknown).await.unwrap_err(),
            GrantError::NotFound
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disconnect_still_deletes_when_revoke_fails() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.revoke_fails.store(true, Ordering::SeqCst);
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 1);
        assert_eq!(rows(&h).await.0, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disconnect_purges_every_source_of_its_features() {
        let h = harness().await;
        let id = connect(&h).await;
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disconnect_succeeds_when_a_purge_fails_because_credentials_are_gone() {
        let h = harness().await;
        let id = connect(&h).await;
        h.source.fail_purge.store(true, Ordering::SeqCst);
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        assert_eq!(rows(&h).await.0, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn character_removed_without_a_grant_still_purges_every_source() {
        let h = harness().await;
        h.svc.character_removed(&ws(WS), character()).await.unwrap();
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
        // The failed attempt, the owed purge and the every-source pass.
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 3);
        assert!(h.store.pending_purges(None).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn erase_workspace_is_idempotent_and_returns_rows() {
        let h = harness().await;
        connect(&h).await;
        assert_eq!(h.svc.erase_workspace(&ws(WS)).await.unwrap(), 1);
        assert_eq!(h.svc.erase_workspace(&ws(WS)).await.unwrap(), 0);
        assert_eq!(rows(&h).await.0, 0);
        assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn erase_workspace_leaves_other_workspaces_alone() {
        let h = harness().await;
        connect(&h).await;
        assert_eq!(h.svc.erase_workspace(&ws(OTHER_WS)).await.unwrap(), 0);
        assert_eq!(rows(&h).await.0, 1);
    }
}
