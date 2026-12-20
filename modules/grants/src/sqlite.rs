//! PostgreSQL persistence for grants. Ids are converted with checked conversions. Nothing here logs
//! or formats ciphertext.

use kernel::{
    EveCharacterId, GrantGeneration, GrantId, GrantStatus, SyncState, UnixMillis, WorkspaceId,
};
use platform_storage::{schedule, Database, StorageError};
use sqlx::postgres::PgRow;
use sqlx::Row;

use crate::Sealed;

fn q(error: impl std::fmt::Display) -> StorageError {
    StorageError::Query(error.to_string())
}

/// What `upsert_connected` stores.
#[derive(Debug, Clone)]
pub struct NewGrant {
    pub grant_id: GrantId,
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub owner_hash: String,
    /// Sorted scopes of the enabled features.
    pub scopes: Vec<String>,
    pub features: Vec<String>,
    pub sealed: Sealed,
    pub now: UnixMillis,
    /// One recurring sync per source of the enabled features: name and interval.
    pub sources: Vec<(String, std::time::Duration)>,
}

/// What one sync attempt tells `record_sync`.
#[derive(Debug, Clone, Copy)]
pub struct SyncOutcome {
    pub now: UnixMillis,
    /// A completed commit: moves `last_complete_at`. Failures keep the last complete data.
    pub complete: bool,
    pub state: SyncState,
    pub next_eligible_at: Option<UnixMillis>,
}

fn sync_state_str(state: SyncState) -> &'static str {
    match state {
        SyncState::Ok => "ok",
        SyncState::Stale => "stale",
        SyncState::RateLimited => "rate_limited",
        SyncState::ReauthRequired => "reauth_required",
        SyncState::UpstreamError => "upstream_error",
    }
}

fn sync_key(grant_id: &GrantId, source: &str) -> String {
    format!("grants-sync:{}:{source}", grant_id.as_str())
}

/// A stored grant, ciphertext included. `Debug` shows lengths only (see [`Sealed`]).
#[derive(Debug, Clone)]
pub struct GrantRecord {
    pub grant_id: GrantId,
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub owner_hash: String,
    pub scopes: Vec<String>,
    pub features: Vec<String>,
    pub generation: GrantGeneration,
    pub status: GrantStatus,
    pub sealed: Sealed,
    pub created_at: UnixMillis,
    pub updated_at: UnixMillis,
}

/// A purge a removed grant's sources still owe (`grants_pending_purges`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PendingPurge {
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub features: Vec<String>,
    pub(crate) seq: i64,
}

/// One `grants_sync_state` row.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SyncRow {
    pub source: String,
    pub last_complete_at: Option<UnixMillis>,
    pub last_attempt_at: Option<UnixMillis>,
    pub next_eligible_at: Option<UnixMillis>,
    pub state: SyncState,
    pub failures: u32,
}

fn status_str(status: GrantStatus) -> &'static str {
    match status {
        GrantStatus::Active => "active",
        GrantStatus::NeedsReauth => "needs_reauth",
    }
}

fn parse_status(raw: &str) -> Result<GrantStatus, StorageError> {
    match raw {
        "active" => Ok(GrantStatus::Active),
        "needs_reauth" => Ok(GrantStatus::NeedsReauth),
        _ => Err(q("unknown grant status")),
    }
}

fn parse_sync_state(raw: &str) -> Result<SyncState, StorageError> {
    match raw {
        "ok" => Ok(SyncState::Ok),
        "stale" => Ok(SyncState::Stale),
        "rate_limited" => Ok(SyncState::RateLimited),
        "reauth_required" => Ok(SyncState::ReauthRequired),
        "upstream_error" => Ok(SyncState::UpstreamError),
        _ => Err(q("unknown sync state")),
    }
}

/// Records that the sources of `features` still owe a purge of the character, with a number
/// from a counter that never goes back, so an old attempt cannot clear a newer row.
async fn owe_purge(
    tx: &mut sqlx::PgConnection,
    workspace: &WorkspaceId,
    character: i64,
    features: &[String],
) -> Result<(), StorageError> {
    let seq: i64 = sqlx::query_scalar(
        "UPDATE grants_purge_seq SET next = next + 1 WHERE id = 1 RETURNING next",
    )
    .fetch_one(&mut *tx)
    .await?;
    sqlx::query(
        "INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq) \
         VALUES ($1, $2, $3, $4) \
         ON CONFLICT (workspace_id, character_id) DO UPDATE SET \
         features = excluded.features, seq = excluded.seq",
    )
    .bind(workspace.as_str())
    .bind(character)
    .bind(features.join(","))
    .bind(seq)
    .execute(&mut *tx)
    .await?;
    Ok(())
}

pub struct SqliteGrantStore {
    db: Database,
}

impl SqliteGrantStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    /// The grant of `character` in `workspace`, if any.
    pub async fn find(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Option<GrantRecord>, StorageError> {
        let character = character.to_db().map_err(q)?;
        let row = sqlx::query(
            "SELECT * FROM grants_grants WHERE workspace_id = $1 AND character_id = $2",
        )
        .bind(workspace.as_str())
        .bind(character)
        .fetch_optional(self.db.pool())
        .await?;
        self.hydrate(row).await
    }

    pub async fn get(&self, grant_id: &GrantId) -> Result<Option<GrantRecord>, StorageError> {
        let row = sqlx::query("SELECT * FROM grants_grants WHERE grant_id = $1")
            .bind(grant_id.as_str())
            .fetch_optional(self.db.pool())
            .await?;
        self.hydrate(row).await
    }

    /// Every grant of the workspace, oldest first.
    pub async fn for_workspace(
        &self,
        workspace: &WorkspaceId,
    ) -> Result<Vec<GrantRecord>, StorageError> {
        let rows = sqlx::query(
            "SELECT * FROM grants_grants WHERE workspace_id = $1 ORDER BY created_at, grant_id COLLATE \"C\"",
        )
        .bind(workspace.as_str())
        .fetch_all(self.db.pool())
        .await?;
        let mut out = Vec::with_capacity(rows.len());
        for row in rows {
            if let Some(record) = self.hydrate(Some(row)).await? {
                out.push(record);
            }
        }
        Ok(out)
    }

    pub async fn sync_rows(&self, grant_id: &GrantId) -> Result<Vec<SyncRow>, StorageError> {
        let rows = sqlx::query(
            "SELECT source, last_complete_at, last_attempt_at, next_eligible_at, error_state, \
             failures FROM grants_sync_state WHERE grant_id = $1 ORDER BY source COLLATE \"C\"",
        )
        .bind(grant_id.as_str())
        .fetch_all(self.db.pool())
        .await?;
        rows.iter()
            .map(|row| {
                Ok(SyncRow {
                    source: row.try_get("source")?,
                    last_complete_at: row
                        .try_get::<Option<i64>, _>("last_complete_at")?
                        .map(UnixMillis),
                    last_attempt_at: row
                        .try_get::<Option<i64>, _>("last_attempt_at")?
                        .map(UnixMillis),
                    next_eligible_at: row
                        .try_get::<Option<i64>, _>("next_eligible_at")?
                        .map(UnixMillis),
                    state: parse_sync_state(&row.try_get::<String, _>("error_state")?)?,
                    failures: u32::try_from(row.try_get::<i64, _>("failures")?).unwrap_or(u32::MAX),
                })
            })
            .collect()
    }

    /// Sets the status of a grant; `false` when it no longer exists.
    pub async fn set_status(
        &self,
        grant_id: &GrantId,
        status: GrantStatus,
        now: UnixMillis,
    ) -> Result<bool, StorageError> {
        let result = sqlx::query(
            "UPDATE grants_grants SET status = $1, updated_at = $2 WHERE grant_id = $3",
        )
        .bind(status_str(status))
        .bind(now.as_i64())
        .bind(grant_id.as_str())
        .execute(self.db.pool())
        .await?;
        Ok(result.rows_affected() > 0)
    }

    /// Replaces the ciphertext only while the grant still has `expected` generation. `false`
    /// means it was disconnected or reauthorized meanwhile: the caller drops its result.
    pub async fn replace_ciphertext(
        &self,
        grant_id: &GrantId,
        expected: GrantGeneration,
        sealed: &Sealed,
        now: UnixMillis,
    ) -> Result<bool, StorageError> {
        let expected = i64::try_from(expected.0).map_err(q)?;
        let result = sqlx::query(
            "UPDATE grants_grants SET refresh_ciphertext = $1, key_id = $2, updated_at = $3 \
             WHERE grant_id = $4 AND generation = $5",
        )
        .bind(&sealed.bytes)
        .bind(&sealed.key_id)
        .bind(now.as_i64())
        .bind(grant_id.as_str())
        .bind(expected)
        .execute(self.db.pool())
        .await?;
        Ok(result.rows_affected() > 0)
    }

    /// Replaces the ciphertext only while the stored one is still `expected` and the generation
    /// matches. Key rotation uses it so a refresh token stored after its batch was read is never
    /// overwritten with the older one. `false`: changed meanwhile, nothing written.
    pub async fn replace_ciphertext_if(
        &self,
        grant_id: &GrantId,
        generation: GrantGeneration,
        expected: &Sealed,
        sealed: &Sealed,
        now: UnixMillis,
    ) -> Result<bool, StorageError> {
        let generation = i64::try_from(generation.0).map_err(q)?;
        let result = sqlx::query(
            "UPDATE grants_grants SET refresh_ciphertext = $1, key_id = $2, updated_at = $3 \
             WHERE grant_id = $4 AND generation = $5 AND refresh_ciphertext = $6 AND key_id = $7",
        )
        .bind(&sealed.bytes)
        .bind(&sealed.key_id)
        .bind(now.as_i64())
        .bind(grant_id.as_str())
        .bind(generation)
        .bind(&expected.bytes)
        .bind(&expected.key_id)
        .execute(self.db.pool())
        .await?;
        Ok(result.rows_affected() > 0)
    }

    /// Whether the grant exists with exactly this generation.
    pub async fn is_current(
        &self,
        grant_id: &GrantId,
        generation: GrantGeneration,
    ) -> Result<bool, StorageError> {
        let generation = i64::try_from(generation.0).map_err(q)?;
        let found: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM grants_grants WHERE grant_id = $1 AND generation = $2",
        )
        .bind(grant_id.as_str())
        .bind(generation)
        .fetch_optional(self.db.pool())
        .await?;
        Ok(found.is_some())
    }

    /// Removes the grant with its features, sync state and scheduled syncs in one transaction,
    /// records the purge its sources still owe, and returns what was removed.
    pub async fn delete(&self, grant_id: &GrantId) -> Result<Option<GrantRecord>, StorageError> {
        self.delete_fenced(grant_id, None).await
    }

    /// Like [`Self::delete`], but only while the grant still has `generation`: an operation that
    /// started before a reconnect cannot remove the new connection. `None`: nothing was removed.
    pub async fn delete_if_current(
        &self,
        grant_id: &GrantId,
        generation: GrantGeneration,
    ) -> Result<Option<GrantRecord>, StorageError> {
        self.delete_fenced(grant_id, Some(generation)).await
    }

    async fn delete_fenced(
        &self,
        grant_id: &GrantId,
        generation: Option<GrantGeneration>,
    ) -> Result<Option<GrantRecord>, StorageError> {
        let mut tx = self.db.begin().await?;
        // Read inside the write transaction, so the record returned is the one removed.
        // The row lock also makes a racing reconnect, sync write or second delete wait, and
        // fixes the lock order every writer follows: the grant row first, the purge counter last.
        let row = sqlx::query("SELECT * FROM grants_grants WHERE grant_id = $1 FOR UPDATE")
            .bind(grant_id.as_str())
            .fetch_optional(&mut *tx)
            .await?;
        let Some(row) = row else { return Ok(None) };
        let stored = u64::try_from(row.try_get::<i64, _>("generation")?).map_err(q)?;
        if generation.is_some_and(|g| g.0 != stored) {
            return Ok(None);
        }
        let features: Vec<String> = sqlx::query_scalar(
            "SELECT feature FROM grants_features WHERE grant_id = $1 ORDER BY feature COLLATE \"C\"",
        )
        .bind(grant_id.as_str())
        .fetch_all(&mut *tx)
        .await?;
        let record = record_from(&row, features)?;
        let prefix = format!("grants-sync:{}:", grant_id.as_str());
        for key in schedule::keys_with_prefix_in(&mut tx, &prefix).await? {
            schedule::remove_in_tx(&mut tx, &key).await?;
        }
        sqlx::query("DELETE FROM grants_grants WHERE grant_id = $1")
            .bind(grant_id.as_str())
            .execute(&mut *tx)
            .await?;
        owe_purge(
            &mut tx,
            &record.workspace,
            record.character.to_db().map_err(q)?,
            &record.features,
        )
        .await?;
        tx.commit().await?;
        Ok(Some(record))
    }

    /// The features of the character's live grant, empty without one.
    pub async fn live_features(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Vec<String>, StorageError> {
        Ok(self
            .find(workspace, character)
            .await?
            .map(|r| r.features)
            .unwrap_or_default())
    }

    /// The purges still owed, of one workspace or of all.
    pub async fn pending_purges(
        &self,
        workspace: Option<&WorkspaceId>,
    ) -> Result<Vec<PendingPurge>, StorageError> {
        let rows = match workspace {
            Some(w) => {
                sqlx::query(
                    "SELECT * FROM grants_pending_purges WHERE workspace_id = $1 ORDER BY seq",
                )
                .bind(w.as_str())
                .fetch_all(self.db.pool())
                .await?
            }
            None => {
                sqlx::query("SELECT * FROM grants_pending_purges ORDER BY seq")
                    .fetch_all(self.db.pool())
                    .await?
            }
        };
        rows.iter()
            .map(|row| {
                let features: String = row.try_get("features")?;
                Ok(PendingPurge {
                    workspace: row
                        .try_get::<String, _>("workspace_id")?
                        .parse()
                        .map_err(q)?,
                    character: EveCharacterId::from_db(row.try_get("character_id")?).map_err(q)?,
                    features: features
                        .split(',')
                        .filter(|f| !f.is_empty())
                        .map(str::to_owned)
                        .collect(),
                    seq: row.try_get("seq")?,
                })
            })
            .collect()
    }

    /// Marks a purge done, unless the row was rewritten (a newer removal) since it was read.
    pub async fn clear_pending_purge(&self, done: &PendingPurge) -> Result<(), StorageError> {
        sqlx::query(
            "DELETE FROM grants_pending_purges \
             WHERE workspace_id = $1 AND character_id = $2 AND seq = $3",
        )
        .bind(done.workspace.as_str())
        .bind(done.character.to_db().map_err(q)?)
        .bind(done.seq)
        .execute(self.db.pool())
        .await?;
        Ok(())
    }

    /// Marks the grant as needing reconnection and turns its schedules off, together, and only
    /// while it still has `generation`. `false`: it was removed or reconnected meanwhile, so the
    /// failure belongs to an older connection and nothing changed.
    pub async fn mark_needs_reauth(
        &self,
        grant_id: &GrantId,
        generation: GrantGeneration,
        now: UnixMillis,
    ) -> Result<bool, StorageError> {
        let generation = i64::try_from(generation.0).map_err(q)?;
        let mut tx = self.db.begin().await?;
        let changed = sqlx::query(
            "UPDATE grants_grants SET status = 'needs_reauth', updated_at = $1 \
             WHERE grant_id = $2 AND generation = $3",
        )
        .bind(now.as_i64())
        .bind(grant_id.as_str())
        .bind(generation)
        .execute(&mut *tx)
        .await?
        .rows_affected()
            > 0;
        if changed {
            sqlx::query(
                "UPDATE scheduled_jobs SET enabled = 0 WHERE starts_with(schedule_key, $1)",
            )
            .bind(format!("grants-sync:{}:", grant_id.as_str()))
            .execute(&mut *tx)
            .await?;
        }
        tx.commit().await?;
        Ok(changed)
    }

    /// Stores a consented grant. A new character gets generation 1; the same character in the
    /// same workspace keeps its grant id, replaces ciphertext, scopes and features, and bumps
    /// the generation, so work scheduled earlier does nothing. A row under another grant id is a
    /// conflict (a concurrent consent): the caller starts again.
    pub async fn upsert_connected(&self, new: &NewGrant) -> Result<GrantRecord, StorageError> {
        let character = new.character.to_db().map_err(q)?;
        let now = new.now.as_i64();
        let scopes = new.scopes.join(" ");
        let mut tx = self.db.begin().await?;
        let existing: Option<(String,)> = sqlx::query_as(
            "SELECT grant_id FROM grants_grants WHERE workspace_id = $1 AND character_id = $2 FOR UPDATE",
        )
        .bind(new.workspace.as_str())
        .bind(character)
        .fetch_optional(&mut *tx)
        .await?;
        match existing {
            Some((id,)) if id == new.grant_id.as_str() => {
                sqlx::query(
                    "UPDATE grants_grants SET owner_hash = $1, scopes = $2, generation = generation + 1, \
                     status = 'active', refresh_ciphertext = $3, key_id = $4, updated_at = $5 \
                     WHERE grant_id = $6",
                )
                .bind(&new.owner_hash)
                .bind(&scopes)
                .bind(&new.sealed.bytes)
                .bind(&new.sealed.key_id)
                .bind(now)
                .bind(new.grant_id.as_str())
                .execute(&mut *tx)
                .await?;
                sqlx::query("DELETE FROM grants_features WHERE grant_id = $1")
                    .bind(new.grant_id.as_str())
                    .execute(&mut *tx)
                    .await?;
            }
            Some(_) => return Err(StorageError::Conflict),
            None => {
                sqlx::query(
                    "INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, \
                     scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at) \
                     VALUES ($1, $2, $3, $4, $5, 1, 'active', $6, $7, $8, $9)",
                )
                .bind(new.grant_id.as_str())
                .bind(new.workspace.as_str())
                .bind(character)
                .bind(&new.owner_hash)
                .bind(&scopes)
                .bind(&new.sealed.bytes)
                .bind(&new.sealed.key_id)
                .bind(now)
                .bind(now)
                .execute(&mut *tx)
                .await?;
            }
        }
        // Locked after the grant row, as every writer does (see `delete_fenced`).
        // A new connection supersedes an owed purge for the features it enables: its first sync
        // replaces that data. What it does not enable stays owed, because no sync will replace it.
        let owed: Option<(String,)> = sqlx::query_as(
            "SELECT features FROM grants_pending_purges WHERE workspace_id = $1 AND character_id = $2",
        )
        .bind(new.workspace.as_str())
        .bind(character)
        .fetch_optional(&mut *tx)
        .await?;
        if let Some((owed,)) = owed {
            sqlx::query(
                "DELETE FROM grants_pending_purges WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(new.workspace.as_str())
            .bind(character)
            .execute(&mut *tx)
            .await?;
            let remaining: Vec<String> = owed
                .split(',')
                .filter(|f| !f.is_empty() && !new.features.iter().any(|n| n == f))
                .map(str::to_owned)
                .collect();
            if !remaining.is_empty() {
                owe_purge(&mut tx, &new.workspace, character, &remaining).await?;
            }
        }
        for feature in &new.features {
            sqlx::query(
                "INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ($1, $2, $3)",
            )
            .bind(new.grant_id.as_str())
            .bind(feature)
            .bind(now)
            .execute(&mut *tx)
            .await?;
        }
        // Schedules are replaced, not merged: a narrower reconnect drops the old sources and a
        // reconnect after `needs_reauth` turns syncing back on, fenced to the new generation.
        let generation = u64::try_from(
            sqlx::query_scalar::<_, i64>(
                "SELECT generation FROM grants_grants WHERE grant_id = $1",
            )
            .bind(new.grant_id.as_str())
            .fetch_one(&mut *tx)
            .await?,
        )
        .map_err(q)?;
        let prefix = format!("grants-sync:{}:", new.grant_id.as_str());
        for key in schedule::keys_with_prefix_in(&mut tx, &prefix).await? {
            schedule::remove_in_tx(&mut tx, &key).await?;
        }
        for (source, interval) in &new.sources {
            let spec =
                crate::runner::sync_schedule(&new.grant_id, source, generation, *interval, new.now);
            schedule::upsert_in(&mut tx, &spec, new.now).await?;
        }
        // Read the committed state in this transaction. A read after the commit could find the
        // grant already gone, because a disconnect may remove it the moment the row lock is
        // released: a reconnect that succeeded would then report `NotFound`.
        let row = sqlx::query("SELECT * FROM grants_grants WHERE grant_id = $1")
            .bind(new.grant_id.as_str())
            .fetch_one(&mut *tx)
            .await?;
        let features: Vec<String> = sqlx::query_scalar(
            "SELECT feature FROM grants_features WHERE grant_id = $1 ORDER BY feature COLLATE \"C\"",
        )
        .bind(new.grant_id.as_str())
        .fetch_all(&mut *tx)
        .await?;
        let record = record_from(&row, features)?;
        tx.commit().await?;
        Ok(record)
    }

    /// Records one sync attempt, only while the grant still has `generation`. `false` means the
    /// grant is gone or was reconnected, and nothing was written.
    pub async fn record_sync(
        &self,
        grant_id: &GrantId,
        generation: GrantGeneration,
        source: &str,
        outcome: &SyncOutcome,
    ) -> Result<bool, StorageError> {
        let generation = i64::try_from(generation.0).map_err(q)?;
        let complete_at = outcome.complete.then(|| outcome.now.as_i64());
        let failures = i64::from(outcome.state != SyncState::Ok);
        let mut tx = self.db.begin().await?;
        // `FOR SHARE` makes a disconnect or reconnect wait for this write and, once it has
        // finished, lets this write see the grant gone or in a newer generation, rather than
        // failing on the foreign key.
        let current: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM grants_grants WHERE grant_id = $1 AND generation = $2 FOR SHARE",
        )
        .bind(grant_id.as_str())
        .bind(generation)
        .fetch_optional(&mut *tx)
        .await?;
        if current.is_none() {
            return Ok(false);
        }
        sqlx::query(
            "INSERT INTO grants_sync_state \
             (grant_id, source, last_complete_at, last_attempt_at, next_eligible_at, error_state, failures) \
             VALUES ($1, $2, $3, $4, $5, $6, $7) \
             ON CONFLICT (grant_id, source) DO UPDATE SET \
             last_complete_at = COALESCE(excluded.last_complete_at, grants_sync_state.last_complete_at), \
             last_attempt_at = excluded.last_attempt_at, \
             next_eligible_at = excluded.next_eligible_at, \
             error_state = excluded.error_state, \
             failures = CASE WHEN excluded.error_state = 'ok' THEN 0 ELSE grants_sync_state.failures + 1 END",
        )
        .bind(grant_id.as_str())
        .bind(source)
        .bind(complete_at)
        .bind(outcome.now.as_i64())
        .bind(outcome.next_eligible_at.map(UnixMillis::as_i64))
        .bind(sync_state_str(outcome.state))
        .bind(failures)
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;
        Ok(true)
    }

    /// Up to `limit` grants whose ciphertext is not sealed with `current_key_id`, oldest first.
    pub async fn rows_with_other_key(
        &self,
        current_key_id: &str,
        limit: u32,
    ) -> Result<Vec<GrantRecord>, StorageError> {
        let rows = sqlx::query(
            "SELECT * FROM grants_grants WHERE key_id <> $1 ORDER BY created_at, grant_id COLLATE \"C\" LIMIT $2",
        )
        .bind(current_key_id)
        .bind(i64::from(limit))
        .fetch_all(self.db.pool())
        .await?;
        let mut out = Vec::with_capacity(rows.len());
        for row in rows {
            if let Some(record) = self.hydrate(Some(row)).await? {
                out.push(record);
            }
        }
        Ok(out)
    }

    /// How many grants are sealed with `current_key_id` and how many with any other key.
    pub async fn key_row_counts(&self, current_key_id: &str) -> Result<(u64, u64), StorageError> {
        let (current, other): (i64, i64) = sqlx::query_as(
            "SELECT COUNT(*) FILTER (WHERE key_id = $1), COUNT(*) FILTER (WHERE key_id <> $1) \
             FROM grants_grants",
        )
        .bind(current_key_id)
        .fetch_one(self.db.pool())
        .await?;
        Ok((
            u64::try_from(current).map_err(q)?,
            u64::try_from(other).map_err(q)?,
        ))
    }

    /// Every key id that some stored credential was sealed with.
    pub async fn stored_key_ids(&self) -> Result<Vec<String>, StorageError> {
        Ok(sqlx::query_scalar(
            "SELECT key_id FROM grants_grants GROUP BY key_id ORDER BY key_id COLLATE \"C\"",
        )
        .fetch_all(self.db.pool())
        .await?)
    }

    /// Grants per status, for the metrics scrape.
    pub async fn status_counts(&self) -> Result<Vec<(GrantStatus, u64)>, StorageError> {
        let rows: Vec<(String, i64)> =
            sqlx::query_as("SELECT status, COUNT(*) FROM grants_grants GROUP BY status")
                .fetch_all(self.db.pool())
                .await?;
        rows.into_iter()
            .map(|(status, n)| Ok((parse_status(&status)?, u64::try_from(n).map_err(q)?)))
            .collect()
    }

    /// Turns every scheduled sync of the grant off (the player must reconnect first).
    pub async fn stop_schedules(&self, grant_id: &GrantId) -> Result<(), StorageError> {
        let prefix = format!("grants-sync:{}:", grant_id.as_str());
        sqlx::query("UPDATE scheduled_jobs SET enabled = 0 WHERE starts_with(schedule_key, $1)")
            .bind(prefix)
            .execute(self.db.pool())
            .await?;
        Ok(())
    }

    /// Moves the next scheduled run of one source.
    pub async fn defer_schedule(
        &self,
        grant_id: &GrantId,
        source: &str,
        next_run_at: UnixMillis,
    ) -> Result<(), StorageError> {
        let mut conn = self.db.pool().acquire().await?;
        schedule::advance(&mut conn, &sync_key(grant_id, source), next_run_at).await
    }

    async fn hydrate(&self, row: Option<PgRow>) -> Result<Option<GrantRecord>, StorageError> {
        let Some(row) = row else { return Ok(None) };
        let grant_id: String = row.try_get("grant_id")?;
        let features: Vec<String> = sqlx::query_scalar(
            "SELECT feature FROM grants_features WHERE grant_id = $1 ORDER BY feature COLLATE \"C\"",
        )
        .bind(&grant_id)
        .fetch_all(self.db.pool())
        .await?;
        Ok(Some(record_from(&row, features)?))
    }
}

fn record_from(row: &PgRow, features: Vec<String>) -> Result<GrantRecord, StorageError> {
    let scopes: String = row.try_get("scopes")?;
    let generation = u64::try_from(row.try_get::<i64, _>("generation")?).map_err(q)?;
    Ok(GrantRecord {
        grant_id: row.try_get::<String, _>("grant_id")?.parse().map_err(q)?,
        workspace: row
            .try_get::<String, _>("workspace_id")?
            .parse()
            .map_err(q)?,
        character: EveCharacterId::from_db(row.try_get("character_id")?).map_err(q)?,
        owner_hash: row.try_get("owner_hash")?,
        scopes: scopes.split_whitespace().map(str::to_owned).collect(),
        features,
        generation: GrantGeneration(generation),
        status: parse_status(&row.try_get::<String, _>("status")?)?,
        sealed: Sealed {
            key_id: row.try_get("key_id")?,
            bytes: row.try_get("refresh_ciphertext")?,
        },
        created_at: UnixMillis(row.try_get("created_at")?),
        updated_at: UnixMillis(row.try_get("updated_at")?),
    })
}

#[cfg(test)]
mod tests {
    use platform_storage::testing::TestDb;

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn grant_rows_are_removed_with_their_grant() {
        let t = TestDb::migrated().await;
        let db = &t.db;
        let id = "0123456789abcdef0123456789abcdef";
        sqlx::query(
            "INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, \
             generation, status, refresh_ciphertext, key_id, created_at, updated_at) \
             VALUES ($1, $2, 1, 'o', 's', 1, 'active', '\\x00'::bytea, 'k', 0, 0)",
        )
        .bind(id)
        .bind("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
        .execute(db.pool())
        .await
        .unwrap();
        sqlx::query(
            "INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ($1, 'f', 0)",
        )
        .bind(id)
        .execute(db.pool())
        .await
        .unwrap();
        sqlx::query("INSERT INTO grants_sync_state (grant_id, source) VALUES ($1, 's')")
            .bind(id)
            .execute(db.pool())
            .await
            .unwrap();
        sqlx::query("DELETE FROM grants_grants WHERE grant_id = $1")
            .bind(id)
            .execute(db.pool())
            .await
            .unwrap();
        let features: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM grants_features")
            .fetch_one(db.pool())
            .await
            .unwrap();
        let sync: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM grants_sync_state")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!((features, sync), (0, 0));
    }
}
