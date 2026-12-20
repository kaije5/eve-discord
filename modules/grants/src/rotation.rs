//! Key rotation (ADR 0029). After the operator makes a new key current and keeps the old one as
//! the decrypt-only previous key, a recurring job re-seals every credential with the new key,
//! a few rows per run. Re-sealing never changes a grant: the generation stays, and a row that
//! changed while it was being rewritten is left alone.

use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, Job, JobError, Queue, UnixMillis};
use platform_storage::schedule::ScheduleSpec;
use platform_storage::StorageError;
use serde::{Deserialize, Serialize};

use crate::{Aad, GrantRecord, GrantsService, KeyRing, SqliteGrantStore};

/// Rows re-sealed per run, so one run never holds the database for long.
pub const ROTATION_BATCH: u32 = 50;

/// The schedule key of the recurring rotation job.
pub const SCHEDULE_KEY: &str = "grants-rotate-keys";

/// How often the job looks for rows sealed with another key.
pub const INTERVAL: Duration = Duration::from_secs(3600);

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct RotateKeysJob {}

impl Job for RotateKeysJob {
    const JOB_TYPE: &'static str = "grants.rotate_keys";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

/// The schedule row of the rotation job, due now.
#[must_use]
pub fn rotation_schedule(now: UnixMillis) -> ScheduleSpec {
    ScheduleSpec {
        schedule_key: SCHEDULE_KEY.to_owned(),
        queue: RotateKeysJob::QUEUE,
        job_type: RotateKeysJob::JOB_TYPE.to_owned(),
        schema_version: RotateKeysJob::SCHEMA_VERSION,
        payload: serde_json::json!({}),
        interval: Some(INTERVAL),
        first_run_at: now,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Rotated {
    Rewritten,
    /// Disconnected or reconnected meanwhile.
    Skipped,
    /// The stored credential cannot be opened with any key this process has.
    Unreadable,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct RotationReport {
    pub rewritten: u32,
    pub skipped: u32,
    pub unreadable: u32,
}

pub struct KeyRotation {
    store: Arc<SqliteGrantStore>,
    keys: Arc<KeyRing>,
    clock: Arc<dyn Clock>,
}

impl KeyRotation {
    #[must_use]
    pub fn new(store: Arc<SqliteGrantStore>, keys: Arc<KeyRing>, clock: Arc<dyn Clock>) -> Self {
        Self { store, keys, clock }
    }

    /// Re-seals up to [`ROTATION_BATCH`] rows that are not sealed with the current key.
    pub async fn run_once(&self) -> Result<RotationReport, StorageError> {
        let rows = self
            .store
            .rows_with_other_key(self.keys.current_key_id(), ROTATION_BATCH)
            .await?;
        let mut report = RotationReport::default();
        for record in &rows {
            match self.rotate_one(record).await? {
                Rotated::Rewritten => report.rewritten += 1,
                Rotated::Skipped => report.skipped += 1,
                Rotated::Unreadable => report.unreadable += 1,
            }
        }
        if report != RotationReport::default() {
            tracing::info!(
                rewritten = report.rewritten,
                skipped = report.skipped,
                unreadable = report.unreadable,
                "credential key rotation ran"
            );
        }
        Ok(report)
    }

    pub(crate) async fn rotate_one(&self, record: &GrantRecord) -> Result<Rotated, StorageError> {
        let aad = Aad {
            grant_id: record.grant_id.clone(),
            workspace: record.workspace.clone(),
            character: record.character,
        };
        let Ok(plain) = self.keys.open(&record.sealed, &aad) else {
            tracing::warn!("a stored credential cannot be opened, so it was not re-sealed");
            return Ok(Rotated::Unreadable);
        };
        let Ok(sealed) = self.keys.seal(&plain, &aad) else {
            tracing::warn!("re-sealing a credential failed");
            return Ok(Rotated::Unreadable);
        };
        let written = self
            .store
            // Compared against the ciphertext this row was read with: a refresh token stored
            // since (a refresh rotates it without changing the generation) is never replaced
            // by the older one.
            .replace_ciphertext_if(
                &record.grant_id,
                record.generation,
                &record.sealed,
                &sealed,
                self.clock.now(),
            )
            .await?;
        Ok(if written {
            Rotated::Rewritten
        } else {
            Rotated::Skipped
        })
    }

    /// The handler of [`RotateKeysJob`].
    pub async fn run_job(&self) -> Result<(), JobError> {
        self.run_once()
            .await
            .map(|_| ())
            .map_err(|e| JobError::new(kernel::ErrorCategory::TransientInfra, e.to_string()))
    }

    /// Rows sealed with the current key and with any other key, for the metrics scrape.
    pub async fn row_counts(&self) -> Result<(u64, u64), StorageError> {
        self.store.key_row_counts(self.keys.current_key_id()).await
    }
}

/// Start-up refused: a stored credential was sealed with a key this process does not have, so
/// every refresh for it would fail. The key id is a hash prefix, not key material.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum KeyCheckError {
    #[error(
        "a stored credential was sealed with key {key_id}, which is neither \
         SECURITY__ENCRYPTION_KEY nor SECURITY__ENCRYPTION_KEY_PREVIOUS"
    )]
    UnknownKey { key_id: String },
    #[error("stored credentials could not be checked: {0}")]
    Storage(String),
}

impl GrantsService {
    /// Fails when a stored credential was sealed with a key this process lacks (a wrong or lost
    /// key must stop start-up, not turn into silent refresh failures).
    pub async fn verify_keys(&self) -> Result<(), KeyCheckError> {
        let ids = self
            .store
            .stored_key_ids()
            .await
            .map_err(|e| KeyCheckError::Storage(e.to_string()))?;
        match ids.into_iter().find(|id| !self.keys.knows(id)) {
            Some(key_id) => Err(KeyCheckError::UnknownKey { key_id }),
            None => Ok(()),
        }
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use kernel::{AccessTokens, EveCharacterId, GrantId, GrantStatus, UnixMillis, WorkspaceId};

    use super::{rotation_schedule, KeyCheckError, KeyRotation, RotationReport, ROTATION_BATCH};
    use crate::sqlite::NewGrant;
    use crate::testkit::*;
    use crate::{Aad, KeyRing};

    /// The key the harness seals with, and a new one that replaces it.
    fn rotated_ring() -> Arc<KeyRing> {
        Arc::new(KeyRing::new([5; 32], Some([9; 32])))
    }

    fn rotation(h: &Harness, ring: &Arc<KeyRing>) -> KeyRotation {
        KeyRotation::new(h.store.clone(), ring.clone(), h.clock.clone())
    }

    /// Stores a grant sealed with the harness's (old) key.
    async fn old_grant(h: &Harness, n: u64) -> GrantId {
        let grant_id: GrantId = format!("{n:032x}").parse().unwrap();
        let workspace = ws(WS);
        let character = EveCharacterId::new(10_000 + n);
        let sealed = h
            .keys
            .seal(
                &format!("refresh-{n}").into(),
                &Aad {
                    grant_id: grant_id.clone(),
                    workspace: workspace.clone(),
                    character,
                },
            )
            .unwrap();
        h.store
            .upsert_connected(&NewGrant {
                grant_id: grant_id.clone(),
                workspace,
                character,
                owner_hash: "owner".into(),
                scopes: vec![ASSETS_SCOPE.into()],
                features: vec!["assets".into()],
                sealed,
                now: UnixMillis(START_MS),
                sources: Vec::new(),
            })
            .await
            .unwrap();
        grant_id
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rotation_reencrypts_old_rows_and_keeps_generation() {
        let h = harness().await;
        let id = connect(&h).await;
        let before = h.store.get(&id).await.unwrap().unwrap();
        let ring = rotated_ring();
        let report = rotation(&h, &ring).run_once().await.unwrap();
        assert_eq!(
            report,
            RotationReport {
                rewritten: 1,
                ..RotationReport::default()
            }
        );
        let after = h.store.get(&id).await.unwrap().unwrap();
        assert_eq!(after.generation, before.generation);
        assert_eq!(after.status, before.status);
        assert_eq!(after.sealed.key_id, ring.current_key_id());
        assert_ne!(after.sealed.key_id, before.sealed.key_id);
        assert_ne!(after.sealed.bytes, before.sealed.bytes);
        let aad = Aad {
            grant_id: id.clone(),
            workspace: ws(WS),
            character: EveCharacterId::new(CHARACTER),
        };
        use secrecy::ExposeSecret;
        assert_eq!(
            ring.open(&after.sealed, &aad).unwrap().expose_secret(),
            "refresh-token-1"
        );
        // The old key alone no longer reads it: the previous key can be retired.
        assert!(h.keys.open(&after.sealed, &aad).is_err());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_rotated_credential_still_refreshes() {
        let h = harness().await;
        connect(&h).await;
        let ring = rotated_ring();
        rotation(&h, &ring).run_once().await.unwrap();
        let tokens = token_service(&h, ring);
        tokens
            .access_token(&ws(WS), EveCharacterId::new(CHARACTER), "assets")
            .await
            .unwrap();
        assert_eq!(
            h.sso.refresh_seen.lock().unwrap().clone(),
            ["refresh-token-1"]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rotation_skips_rows_changed_concurrently() {
        let h = harness().await;
        let id = connect(&h).await;
        let ring = rotated_ring();
        let stale = h.store.get(&id).await.unwrap().unwrap();
        // The player reconnects after the row was read and before it is written back.
        connect(&h).await;
        let outcome = rotation(&h, &ring).rotate_one(&stale).await.unwrap();
        assert_eq!(outcome, super::Rotated::Skipped);
        let now = h.store.get(&id).await.unwrap().unwrap();
        assert_eq!(now.generation.0, 2);
        assert_eq!(now.sealed.key_id, h.keys.current_key_id());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rotation_works_in_batches_and_leaves_current_rows_alone() {
        let h = harness().await;
        for n in 1..=u64::from(ROTATION_BATCH) + 1 {
            old_grant(&h, n).await;
        }
        let ring = rotated_ring();
        let job = rotation(&h, &ring);
        assert_eq!(job.run_once().await.unwrap().rewritten, ROTATION_BATCH);
        assert_eq!(job.row_counts().await.unwrap(), (50, 1));
        assert_eq!(job.run_once().await.unwrap().rewritten, 1);
        assert_eq!(job.row_counts().await.unwrap(), (51, 0));
        assert_eq!(job.run_once().await.unwrap(), RotationReport::default());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_unreadable_row_is_counted_and_does_not_stop_the_others() {
        let h = harness().await;
        let broken = old_grant(&h, 1).await;
        old_grant(&h, 2).await;
        sqlx::query(
            "UPDATE grants_grants SET refresh_ciphertext = '\\x00'::bytea WHERE grant_id = $1",
        )
        .bind(broken.as_str())
        .execute(h.db.pool())
        .await
        .unwrap();
        let ring = rotated_ring();
        let report = rotation(&h, &ring).run_once().await.unwrap();
        assert_eq!((report.rewritten, report.unreadable), (1, 1));
        assert_eq!(rotation(&h, &ring).row_counts().await.unwrap(), (1, 1));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rotation_does_not_touch_status_or_other_workspaces() {
        let h = harness().await;
        let id = old_grant(&h, 1).await;
        h.store
            .set_status(&id, GrantStatus::NeedsReauth, UnixMillis(START_MS))
            .await
            .unwrap();
        rotation(&h, &rotated_ring()).run_once().await.unwrap();
        let row = h.store.get(&id).await.unwrap().unwrap();
        assert_eq!(row.status, GrantStatus::NeedsReauth);
        assert_eq!(row.workspace, ws(WS));
        let _: WorkspaceId = row.workspace;
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn startup_fails_when_stored_key_is_unknown() {
        let h = harness().await;
        connect(&h).await;
        h.svc.verify_keys().await.unwrap();
        sqlx::query("UPDATE grants_grants SET key_id = 'deadbeef'")
            .execute(h.db.pool())
            .await
            .unwrap();
        let err = h.svc.verify_keys().await.unwrap_err();
        assert_eq!(
            err,
            KeyCheckError::UnknownKey {
                key_id: "deadbeef".into()
            }
        );
        assert!(!err.to_string().contains("refresh"));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn startup_passes_with_no_grants_and_with_the_previous_key() {
        let h = harness().await;
        h.svc.verify_keys().await.unwrap();
        connect(&h).await;
        // A process whose current key is new and whose previous key is the old one still starts.
        let rotated = crate::GrantsService::new(crate::GrantsDeps {
            store: h.store.clone(),
            registry: h.registry.clone(),
            tokens: h.sso.clone(),
            characters: h.characters.clone(),
            one_time: h.one_time.clone(),
            keys: rotated_ring(),
            clock: h.clock.clone(),
            secrets: Arc::new(CountingSecrets::default()),
            state_ttl: std::time::Duration::from_secs(600),
        });
        rotated.verify_keys().await.unwrap();
        // One that lost the old key does not.
        let lost = crate::GrantsService::new(crate::GrantsDeps {
            store: h.store.clone(),
            registry: h.registry.clone(),
            tokens: h.sso.clone(),
            characters: h.characters.clone(),
            one_time: h.one_time.clone(),
            keys: Arc::new(KeyRing::new([5; 32], None)),
            clock: h.clock.clone(),
            secrets: Arc::new(CountingSecrets::default()),
            state_ttl: std::time::Duration::from_secs(600),
        });
        assert!(matches!(
            lost.verify_keys().await,
            Err(KeyCheckError::UnknownKey { .. })
        ));
    }

    #[test]
    fn the_schedule_is_a_recurring_maintenance_job() {
        use kernel::Queue;
        let spec = rotation_schedule(UnixMillis(5));
        assert_eq!(spec.schedule_key, "grants-rotate-keys");
        assert_eq!(spec.job_type, "grants.rotate_keys");
        assert_eq!(spec.queue, Queue::Maintenance);
        assert_eq!(spec.interval, Some(super::INTERVAL));
        assert_eq!(spec.first_run_at, UnixMillis(5));
    }
}
