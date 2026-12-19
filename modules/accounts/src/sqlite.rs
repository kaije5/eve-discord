//! PostgreSQL adapter for [`AccountStore`]. Ids are converted with checked conversions; a value that
//! does not fit a signed 64-bit integer is an error, never wrapped.

use futures_util::future::BoxFuture;
use kernel::{DiscordUserId, EveCharacterId, IdError, UnixMillis, WorkspaceId};
use platform_storage::{retry_transaction, Connection, Database, StorageError};
use sqlx::Row;

use std::time::Duration;

use crate::{
    AccountStore, AccountsStoreError, DeliveryFailureCode, DeliveryState, IdentityClaim,
    LinkResult, LinkedCharacter, TestClaim, UserRecord, WebSignIn, WebSignInOutcome,
    WorkspaceRecord,
};

pub struct SqliteAccountStore {
    db: Database,
}

impl SqliteAccountStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }
}

fn storage(error: impl std::fmt::Display) -> AccountsStoreError {
    AccountsStoreError::Storage(error.to_string())
}

fn id_err(error: IdError) -> AccountsStoreError {
    storage(error)
}

fn store_err(error: StorageError) -> AccountsStoreError {
    match error {
        StorageError::Retryable(reason) => AccountsStoreError::Contended(reason),
        other => storage(other),
    }
}

fn sql_err(error: sqlx::Error) -> AccountsStoreError {
    store_err(StorageError::from(error))
}

/// Maximum runs of one operation that keeps losing to a concurrent change.
const ATTEMPTS: u32 = 4;

/// Runs a whole operation again when a deadlock or lost race rolled its transaction back. The
/// operation must hold no effect outside the database: every caller here only reads and writes
/// rows in one transaction.
async fn retried<T, F, Fut>(db: &Database, mut operation: F) -> Result<T, AccountsStoreError>
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = Result<T, AccountsStoreError>>,
{
    let outcome = retry_transaction(db, ATTEMPTS, || {
        let attempt = operation();
        async move {
            match attempt.await {
                Err(AccountsStoreError::Contended(reason)) => Err(StorageError::Retryable(reason)),
                other => Ok(other),
            }
        }
    })
    .await;
    match outcome {
        Ok(result) => result,
        Err(error) => Err(store_err(error)),
    }
}

/// Serializes the writers of one Discord user, including the first use that creates the user
/// and workspace rows (there is no row to lock yet). Held until the transaction ends.
async fn lock_user(conn: &mut Connection, user: i64) -> Result<(), AccountsStoreError> {
    sqlx::query(
        "SELECT pg_advisory_xact_lock(hashtextextended('accounts:user:' || $1::BIGINT::TEXT, 0))",
    )
    .bind(user)
    .execute(conn)
    .await
    .map_err(sql_err)?;
    Ok(())
}

/// Serializes the writers that claim, move or release one EVE character, including a first
/// link that has no row yet. Taken after [`lock_user`] when both are needed.
async fn lock_character(conn: &mut Connection, character: i64) -> Result<(), AccountsStoreError> {
    sqlx::query(
        "SELECT pg_advisory_xact_lock(hashtextextended('accounts:character:' || $1::BIGINT::TEXT, 0))",
    )
    .bind(character)
    .execute(conn)
    .await
    .map_err(sql_err)?;
    Ok(())
}

/// Takes the workspace row, so that changes to its characters take turns and an erased
/// workspace reads as gone (`false`). `FOR NO KEY UPDATE` lets inserts that only reference the
/// row proceed but blocks the erasure, which takes the stronger lock.
async fn lock_workspace(
    conn: &mut Connection,
    workspace: &str,
) -> Result<bool, AccountsStoreError> {
    let found: Option<i64> = sqlx::query_scalar(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(workspace)
    .fetch_optional(conn)
    .await
    .map_err(sql_err)?;
    Ok(found.is_some())
}

fn encode_state(state: DeliveryState) -> (&'static str, Option<&'static str>) {
    match state {
        DeliveryState::Unknown => ("unknown", None),
        DeliveryState::Ok => ("ok", None),
        DeliveryState::NeedsAttention(code) => (
            "needs_attention",
            Some(match code {
                DeliveryFailureCode::AppUninstalled => "app_uninstalled",
                DeliveryFailureCode::Blocked => "blocked",
                DeliveryFailureCode::Other => "other",
            }),
        ),
    }
}

fn decode_state(state: &str, code: Option<&str>) -> Result<DeliveryState, AccountsStoreError> {
    match (state, code) {
        ("unknown", _) => Ok(DeliveryState::Unknown),
        ("ok", _) => Ok(DeliveryState::Ok),
        ("needs_attention", Some("app_uninstalled")) => Ok(DeliveryState::NeedsAttention(
            DeliveryFailureCode::AppUninstalled,
        )),
        ("needs_attention", Some("blocked")) => {
            Ok(DeliveryState::NeedsAttention(DeliveryFailureCode::Blocked))
        }
        ("needs_attention", Some("other")) => {
            Ok(DeliveryState::NeedsAttention(DeliveryFailureCode::Other))
        }
        _ => Err(storage("unknown delivery state in database")),
    }
}

fn parse_workspace(raw: &str) -> Result<WorkspaceId, AccountsStoreError> {
    raw.parse().map_err(id_err)
}

/// The workspace the Discord user is attached to, if any.
async fn workspace_of(
    conn: &mut Connection,
    user: i64,
) -> Result<Option<String>, AccountsStoreError> {
    sqlx::query_scalar("SELECT workspace_id FROM accounts_users WHERE discord_user_id = $1")
        .bind(user)
        .fetch_optional(conn)
        .await
        .map_err(sql_err)
}

/// A new personal workspace. A random version 4 UUID (122 random bits) from the server; the id
/// is not a credential (ADR 0028).
async fn create_workspace(
    conn: &mut Connection,
    now: UnixMillis,
) -> Result<String, AccountsStoreError> {
    let workspace: String = sqlx::query_scalar("SELECT replace(gen_random_uuid()::TEXT, '-', '')")
        .fetch_one(&mut *conn)
        .await
        .map_err(sql_err)?;
    sqlx::query(
        "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', $2)",
    )
    .bind(&workspace)
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await
    .map_err(sql_err)?;
    Ok(workspace)
}

/// Adds a character to a workspace; the first one is primary.
async fn insert_character(
    conn: &mut Connection,
    workspace: &str,
    character: i64,
    claim: &IdentityClaim,
    now: UnixMillis,
) -> Result<(), AccountsStoreError> {
    // The count below decides which character is primary: lock the workspace so that two
    // first links cannot both see an empty one.
    if !lock_workspace(conn, workspace).await? {
        return Err(storage("workspace no longer exists"));
    }
    let existing: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM accounts_characters WHERE workspace_id = $1")
            .bind(workspace)
            .fetch_one(&mut *conn)
            .await
            .map_err(sql_err)?;
    sqlx::query(
        "INSERT INTO accounts_characters \
         (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash) \
         VALUES ($1, $2, $3, $4, $5, $6)",
    )
    .bind(character)
    .bind(workspace)
    .bind(&claim.name)
    .bind(i64::from(existing == 0))
    .bind(now.as_i64())
    .bind(claim.owner_hash.as_deref())
    .execute(&mut *conn)
    .await
    .map_err(sql_err)?;
    Ok(())
}

/// Removes a character from its workspace; the earliest remaining one becomes primary when the
/// primary left.
async fn detach_character(
    conn: &mut Connection,
    workspace: &str,
    character: i64,
) -> Result<(), AccountsStoreError> {
    // Gone is fine: the workspace was erased and took its characters with it.
    lock_workspace(conn, workspace).await?;
    sqlx::query("DELETE FROM accounts_characters WHERE character_id = $1")
        .bind(character)
        .execute(&mut *conn)
        .await
        .map_err(sql_err)?;
    // The removal listeners must hear about this even if the process stops before they are
    // called: the row is retried until they have run.
    sqlx::query(
        "INSERT INTO accounts_pending_removals (workspace_id, character_id) VALUES ($1, $2) \
         ON CONFLICT (workspace_id, character_id) DO NOTHING",
    )
    .bind(workspace)
    .bind(character)
    .execute(&mut *conn)
    .await
    .map_err(sql_err)?;
    sqlx::query(
        "UPDATE accounts_characters SET is_primary = 1 WHERE character_id = ( \
             SELECT character_id FROM accounts_characters WHERE workspace_id = $1 \
             ORDER BY linked_at, character_id LIMIT 1) \
         AND NOT EXISTS ( \
             SELECT 1 FROM accounts_characters WHERE workspace_id = $1 AND is_primary = 1)",
    )
    .bind(workspace)
    .execute(&mut *conn)
    .await
    .map_err(sql_err)?;
    Ok(())
}

/// Where a character is linked and the owner recorded then.
async fn character_home(
    conn: &mut Connection,
    character: i64,
) -> Result<Option<(String, Option<String>)>, AccountsStoreError> {
    let row = sqlx::query(
        "SELECT workspace_id, owner_hash FROM accounts_characters WHERE character_id = $1",
    )
    .bind(character)
    .fetch_optional(conn)
    .await
    .map_err(sql_err)?;
    Ok(row.map(|row| (row.get("workspace_id"), row.get("owner_hash"))))
}

/// The Discord user's workspace, creating a personal workspace and the user row on first use.
/// The user lock makes two first uses of one user take turns: the second finds the rows the
/// first created instead of creating a second workspace.
async fn ensure_user(
    conn: &mut Connection,
    user: i64,
    now: UnixMillis,
) -> Result<String, AccountsStoreError> {
    lock_user(conn, user).await?;
    if let Some(workspace) = workspace_of(conn, user).await? {
        return Ok(workspace);
    }
    let workspace = create_workspace(conn, now).await?;
    sqlx::query(
        "INSERT INTO accounts_users (discord_user_id, workspace_id, created_at) VALUES ($1, $2, $3)",
    )
    .bind(user)
    .bind(&workspace)
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await
    .map_err(sql_err)?;
    Ok(workspace)
}

fn character_rows(
    rows: &[sqlx::postgres::PgRow],
) -> Result<Vec<LinkedCharacter>, AccountsStoreError> {
    rows.iter()
        .map(|row| {
            Ok(LinkedCharacter {
                character_id: EveCharacterId::from_db(row.get("character_id")).map_err(id_err)?,
                name: row.get("character_name"),
                is_primary: row.get::<i64, _>("is_primary") == 1,
                linked_at: UnixMillis(row.get("linked_at")),
            })
        })
        .collect()
}

/// Lets the Discord side of other modules find a user's workspace without creating one. A store
/// failure answers "none": the caller then shows its "nothing here" answer instead of acting.
impl kernel::DiscordWorkspaces for SqliteAccountStore {
    fn workspace_of(&self, user: DiscordUserId) -> BoxFuture<'_, Option<WorkspaceId>> {
        Box::pin(async move {
            match AccountStore::discord_workspace(self, user).await {
                Ok(found) => found,
                Err(error) => {
                    tracing::warn!(%error, "workspace lookup for a Discord user failed");
                    None
                }
            }
        })
    }
}

impl AccountStore for SqliteAccountStore {
    fn link_character(
        &self,
        user: DiscordUserId,
        claim: &IdentityClaim,
        now: UnixMillis,
    ) -> BoxFuture<'_, Result<LinkResult, AccountsStoreError>> {
        let claim = claim.clone();
        Box::pin(async move {
            retried(&self.db, || async {
            let user = user.to_db().map_err(id_err)?;
            let character = claim.character_id.to_db().map_err(id_err)?;
            let mut tx = self.db.begin().await.map_err(store_err)?;
            lock_user(&mut tx, user).await?;
            lock_character(&mut tx, character).await?;
            let home = character_home(&mut tx, character).await?;
            let mine = workspace_of(&mut tx, user).await?;
            let result = match home {
                Some((workspace, _)) if Some(&workspace) == mine.as_ref() => {
                    // The user just proved control, so the owner is refreshed; a token without
                    // one never erases it.
                    sqlx::query(
                        "UPDATE accounts_characters SET character_name = $1, \
                         owner_hash = COALESCE($2, owner_hash) WHERE character_id = $3",
                    )
                    .bind(&claim.name)
                    .bind(claim.owner_hash.as_deref())
                    .bind(character)
                    .execute(&mut *tx)
                    .await
                    .map_err(sql_err)?;
                    LinkResult::AlreadyLinked
                }
                Some((workspace, stored)) => {
                    let sold = matches!(
                        (stored.as_deref(), claim.owner_hash.as_deref()),
                        (Some(stored), Some(current)) if stored != current
                    );
                    if sold {
                        detach_character(&mut tx, &workspace, character).await?;
                        let mine = ensure_user(&mut tx, user, now).await?;
                        insert_character(&mut tx, &mine, character, &claim, now).await?;
                    } else {
                        // Two users claiming one web workspace take turns here.
                        lock_workspace(&mut tx, &workspace).await?;
                        let attached: Option<i64> = sqlx::query_scalar(
                            "SELECT discord_user_id FROM accounts_users WHERE workspace_id = $1",
                        )
                        .bind(&workspace)
                        .fetch_optional(&mut *tx)
                        .await
                        .map_err(sql_err)?;
                        if attached.is_some() {
                            return Err(AccountsStoreError::Conflict);
                        }
                        if mine.is_some() {
                            return Err(AccountsStoreError::WorkspaceMergeRefused);
                        }
                        sqlx::query(
                            "INSERT INTO accounts_users (discord_user_id, workspace_id, created_at) \
                             VALUES ($1, $2, $3)",
                        )
                        .bind(user)
                        .bind(&workspace)
                        .bind(now.as_i64())
                        .execute(&mut *tx)
                        .await
                        .map_err(sql_err)?;
                        sqlx::query(
                            "UPDATE accounts_characters SET character_name = $1, \
                             owner_hash = COALESCE($2, owner_hash) WHERE character_id = $3",
                        )
                        .bind(&claim.name)
                        .bind(claim.owner_hash.as_deref())
                        .bind(character)
                        .execute(&mut *tx)
                        .await
                        .map_err(sql_err)?;
                    }
                    LinkResult::Linked
                }
                None => {
                    let workspace = ensure_user(&mut tx, user, now).await?;
                    insert_character(&mut tx, &workspace, character, &claim, now).await?;
                    LinkResult::Linked
                }
            };
            tx.commit().await.map_err(sql_err)?;
            Ok(result)
            })
            .await
        })
    }

    fn web_sign_in(
        &self,
        claim: &IdentityClaim,
        now: UnixMillis,
    ) -> BoxFuture<'_, Result<WebSignIn, AccountsStoreError>> {
        let claim = claim.clone();
        Box::pin(async move {
            retried(&self.db, || async {
            let owner = claim
                .owner_hash
                .as_deref()
                .ok_or(AccountsStoreError::OwnerMissing)?;
            let character = claim.character_id.to_db().map_err(id_err)?;
            let mut tx = self.db.begin().await.map_err(store_err)?;
            // Two first sign-ins of one character take turns here, so only one creates.
            lock_character(&mut tx, character).await?;
            let mut previous_workspace = None;
            let mut home = character_home(&mut tx, character).await?;
            if let Some((workspace, _)) = &home {
                // Waits for a change of that workspace in progress: an erasure, or an unlink
                // that deleted this character. What was read before the wait may be stale
                // whether or not the workspace survived, so read the character again.
                lock_workspace(&mut tx, workspace).await?;
                home = character_home(&mut tx, character).await?;
            }
            let (workspace, outcome) = match home {
                Some((workspace, Some(stored))) if stored == owner => {
                    sqlx::query(
                        "UPDATE accounts_characters SET character_name = $1 WHERE character_id = $2",
                    )
                    .bind(&claim.name)
                    .bind(character)
                    .execute(&mut *tx)
                    .await
                    .map_err(sql_err)?;
                    (workspace, WebSignInOutcome::Existing)
                }
                Some((_, None)) => return Err(AccountsStoreError::OwnerUnconfirmed),
                Some((old, Some(_))) => {
                    detach_character(&mut tx, &old, character).await?;
                    let workspace = create_workspace(&mut tx, now).await?;
                    insert_character(&mut tx, &workspace, character, &claim, now).await?;
                    previous_workspace = Some(parse_workspace(&old)?);
                    (workspace, WebSignInOutcome::Transferred)
                }
                None => {
                    let workspace = create_workspace(&mut tx, now).await?;
                    insert_character(&mut tx, &workspace, character, &claim, now).await?;
                    (workspace, WebSignInOutcome::NewWorkspace)
                }
            };
            tx.commit().await.map_err(sql_err)?;
            Ok(WebSignIn {
                workspace: parse_workspace(&workspace)?,
                outcome,
                previous_workspace,
            })
            })
            .await
        })
    }

    fn pending_removals(
        &self,
    ) -> BoxFuture<'_, Result<Vec<(WorkspaceId, EveCharacterId)>, AccountsStoreError>> {
        Box::pin(async move {
            let rows = sqlx::query(
                "SELECT workspace_id, character_id FROM accounts_pending_removals \
                 ORDER BY workspace_id COLLATE \"C\", character_id",
            )
            .fetch_all(self.db.pool())
            .await
            .map_err(sql_err)?;
            rows.iter()
                .map(|row| {
                    Ok((
                        parse_workspace(&row.get::<String, _>("workspace_id"))?,
                        EveCharacterId::from_db(row.get("character_id")).map_err(id_err)?,
                    ))
                })
                .collect()
        })
    }

    fn clear_removal(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'_, Result<(), AccountsStoreError>> {
        let workspace = workspace.clone();
        Box::pin(async move {
            let character = character.to_db().map_err(id_err)?;
            sqlx::query(
                "DELETE FROM accounts_pending_removals WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(workspace.as_str())
            .bind(character)
            .execute(self.db.pool())
            .await
            .map_err(sql_err)?;
            Ok(())
        })
    }

    fn character_owner(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'_, Result<Option<Option<String>>, AccountsStoreError>> {
        let workspace = workspace.clone();
        Box::pin(async move {
            let character = character.to_db().map_err(id_err)?;
            let row = sqlx::query(
                "SELECT owner_hash FROM accounts_characters \
                 WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(workspace.as_str())
            .bind(character)
            .fetch_optional(self.db.pool())
            .await
            .map_err(sql_err)?;
            Ok(row.map(|row| row.get::<Option<String>, _>("owner_hash")))
        })
    }

    fn unlink_all(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u32, AccountsStoreError>> {
        Box::pin(async move {
            retried(&self.db, || async {
                let user = user.to_db().map_err(id_err)?;
                let mut tx = self.db.begin().await.map_err(store_err)?;
                lock_user(&mut tx, user).await?;
                if let Some(workspace) = workspace_of(&mut tx, user).await? {
                    lock_workspace(&mut tx, &workspace).await?;
                }
                sqlx::query(
                    "INSERT INTO accounts_pending_removals (workspace_id, character_id) \
                 SELECT workspace_id, character_id FROM accounts_characters WHERE workspace_id = \
                 (SELECT workspace_id FROM accounts_users WHERE discord_user_id = $1) \
                 ON CONFLICT (workspace_id, character_id) DO NOTHING",
                )
                .bind(user)
                .execute(&mut *tx)
                .await
                .map_err(sql_err)?;
                let done = sqlx::query(
                    "DELETE FROM accounts_characters WHERE workspace_id = \
                 (SELECT workspace_id FROM accounts_users WHERE discord_user_id = $1)",
                )
                .bind(user)
                .execute(&mut *tx)
                .await
                .map_err(sql_err)?;
                tx.commit().await.map_err(sql_err)?;
                Ok(u32::try_from(done.rows_affected()).unwrap_or(u32::MAX))
            })
            .await
        })
    }

    fn delete_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, AccountsStoreError>> {
        Box::pin(async move {
            retried(&self.db, || async {
                let user = user.to_db().map_err(id_err)?;
                let mut tx = self.db.begin().await.map_err(store_err)?;
                lock_user(&mut tx, user).await?;
                let Some(workspace) = workspace_of(&mut tx, user).await? else {
                    return Ok(0);
                };
                // The strongest row lock: writers that lock the workspace, and inserts that only
                // reference it, wait until the erasure has committed and then find it gone.
                sqlx::query(
                    "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR UPDATE",
                )
                .bind(&workspace)
                .fetch_optional(&mut *tx)
                .await
                .map_err(sql_err)?;
                let mut removed = 0;
                for sql in [
                    "DELETE FROM accounts_characters WHERE workspace_id = $1",
                    "DELETE FROM accounts_users WHERE workspace_id = $1",
                ] {
                    removed += sqlx::query(sql)
                        .bind(&workspace)
                        .execute(&mut *tx)
                        .await
                        .map_err(sql_err)?
                        .rows_affected();
                }
                // The workspace row goes with its user row and is not counted separately.
                sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
                    .bind(&workspace)
                    .execute(&mut *tx)
                    .await
                    .map_err(sql_err)?;
                tx.commit().await.map_err(sql_err)?;
                Ok(removed)
            })
            .await
        })
    }

    fn characters(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<Vec<LinkedCharacter>, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let rows = sqlx::query(
                "SELECT c.character_id, c.character_name, c.is_primary, c.linked_at \
                 FROM accounts_characters c JOIN accounts_users u USING (workspace_id) \
                 WHERE u.discord_user_id = $1 ORDER BY c.linked_at, c.character_id",
            )
            .bind(user)
            .fetch_all(self.db.pool())
            .await
            .map_err(sql_err)?;
            character_rows(&rows)
        })
    }

    fn user(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<Option<UserRecord>, AccountsStoreError>> {
        Box::pin(async move {
            let id = user.to_db().map_err(id_err)?;
            let row = sqlx::query(
                "SELECT created_at, consent_at, delivery_state, delivery_code, last_test_at \
                 FROM accounts_users WHERE discord_user_id = $1",
            )
            .bind(id)
            .fetch_optional(self.db.pool())
            .await
            .map_err(sql_err)?;
            row.map(|row| {
                let state: String = row.get("delivery_state");
                let code: Option<String> = row.get("delivery_code");
                Ok(UserRecord {
                    user,
                    created_at: UnixMillis(row.get("created_at")),
                    consent_at: row.get::<Option<i64>, _>("consent_at").map(UnixMillis),
                    delivery: decode_state(&state, code.as_deref())?,
                    last_test_at: row.get::<Option<i64>, _>("last_test_at").map(UnixMillis),
                })
            })
            .transpose()
        })
    }

    fn record_consent(
        &self,
        user: DiscordUserId,
        now: UnixMillis,
    ) -> BoxFuture<'_, Result<(), AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let mut tx = self.db.begin().await.map_err(store_err)?;
            ensure_user(&mut tx, user, now).await?;
            // Keep the first consent time: later tests do not move it.
            sqlx::query(
                "UPDATE accounts_users SET consent_at = COALESCE(consent_at, $1) WHERE discord_user_id = $2",
            )
            .bind(now.as_i64())
            .bind(user)
            .execute(&mut *tx)
            .await
            .map_err(sql_err)?;
            tx.commit().await.map_err(sql_err)
        })
    }

    fn record_delivery(
        &self,
        user: DiscordUserId,
        state: DeliveryState,
        now: UnixMillis,
    ) -> BoxFuture<'_, Result<(), AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let (state, code) = encode_state(state);
            let mut tx = self.db.begin().await.map_err(store_err)?;
            ensure_user(&mut tx, user, now).await?;
            sqlx::query(
                "UPDATE accounts_users SET delivery_state = $1, delivery_code = $2, delivery_checked_at = $3 \
                 WHERE discord_user_id = $4 AND (delivery_checked_at IS NULL OR delivery_checked_at <= $5)",
            )
            .bind(state)
            .bind(code)
            .bind(now.as_i64())
            .bind(user)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await
            .map_err(sql_err)?;
            tx.commit().await.map_err(sql_err)
        })
    }

    fn discord_workspace(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<Option<WorkspaceId>, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let mut conn = self.db.pool().acquire().await.map_err(sql_err)?;
            workspace_of(&mut conn, user)
                .await?
                .as_deref()
                .map(parse_workspace)
                .transpose()
        })
    }

    fn ensure_discord_workspace(
        &self,
        user: DiscordUserId,
        now: UnixMillis,
    ) -> BoxFuture<'_, Result<WorkspaceId, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let mut tx = self.db.begin().await.map_err(store_err)?;
            let workspace = ensure_user(&mut tx, user, now).await?;
            tx.commit().await.map_err(sql_err)?;
            parse_workspace(&workspace)
        })
    }

    fn workspace(
        &self,
        workspace: &WorkspaceId,
    ) -> BoxFuture<'_, Result<Option<WorkspaceRecord>, AccountsStoreError>> {
        let workspace = workspace.clone();
        Box::pin(async move {
            let row = sqlx::query(
                "SELECT w.created_at, u.discord_user_id FROM accounts_workspaces w \
                 LEFT JOIN accounts_users u USING (workspace_id) WHERE w.workspace_id = $1",
            )
            .bind(workspace.as_str())
            .fetch_optional(self.db.pool())
            .await
            .map_err(sql_err)?;
            row.map(|row| {
                Ok(WorkspaceRecord {
                    created_at: UnixMillis(row.get("created_at")),
                    discord_user: row
                        .get::<Option<i64>, _>("discord_user_id")
                        .map(DiscordUserId::from_db)
                        .transpose()
                        .map_err(id_err)?,
                    id: workspace.clone(),
                })
            })
            .transpose()
        })
    }

    fn workspace_characters(
        &self,
        workspace: &WorkspaceId,
    ) -> BoxFuture<'_, Result<Vec<LinkedCharacter>, AccountsStoreError>> {
        let workspace = workspace.clone();
        Box::pin(async move {
            let rows = sqlx::query(
                "SELECT character_id, character_name, is_primary, linked_at \
                 FROM accounts_characters WHERE workspace_id = $1 ORDER BY linked_at, character_id",
            )
            .bind(workspace.as_str())
            .fetch_all(self.db.pool())
            .await
            .map_err(sql_err)?;
            character_rows(&rows)
        })
    }

    fn claim_test_slot(
        &self,
        user: DiscordUserId,
        now: UnixMillis,
        cooldown: Duration,
    ) -> BoxFuture<'_, Result<TestClaim, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let cooldown_ms = i64::try_from(cooldown.as_millis()).unwrap_or(i64::MAX);
            // `ensure_user` takes the user lock, so the read and the write below cannot
            // interleave with another claim of the same user.
            let mut tx = self.db.begin().await.map_err(store_err)?;
            ensure_user(&mut tx, user, now).await?;
            let last: Option<i64> = sqlx::query_scalar(
                "SELECT last_test_at FROM accounts_users WHERE discord_user_id = $1 FOR UPDATE",
            )
            .bind(user)
            .fetch_one(&mut *tx)
            .await
            .map_err(sql_err)?;
            if let Some(last) = last {
                let elapsed = now.as_i64().saturating_sub(last).max(0);
                if elapsed < cooldown_ms {
                    let remaining = u64::try_from(cooldown_ms - elapsed).unwrap_or(0);
                    // Dropping the transaction rolls it back; nothing was written.
                    return Ok(TestClaim::TooSoon {
                        retry_in: Duration::from_millis(remaining),
                    });
                }
            }
            sqlx::query("UPDATE accounts_users SET last_test_at = $1 WHERE discord_user_id = $2")
                .bind(now.as_i64())
                .bind(user)
                .execute(&mut *tx)
                .await
                .map_err(sql_err)?;
            tx.commit().await.map_err(sql_err)?;
            Ok(TestClaim::Claimed)
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::LinkedCharacter;
    use crate::{
        AccountStore, AccountsStoreError, DeliveryFailureCode, DeliveryState, LinkResult, TestClaim,
    };
    use kernel::{DiscordUserId, EveCharacterId, UnixMillis};
    use platform_storage::testing::TestDb;
    use platform_storage::Database;
    use std::time::Duration;

    async fn store() -> (SqliteAccountStore, Database, TestDb) {
        let t = TestDb::migrated().await;
        let db = t.db.clone();
        (SqliteAccountStore::new(db.clone()), db, t)
    }

    fn claim(character: EveCharacterId, name: &str) -> crate::IdentityClaim {
        crate::IdentityClaim {
            character_id: character,
            name: name.into(),
            owner_hash: None,
        }
    }
    fn owned(character: EveCharacterId, name: &str, owner: &str) -> crate::IdentityClaim {
        crate::IdentityClaim {
            owner_hash: Some(owner.into()),
            ..claim(character, name)
        }
    }

    fn u(n: u64) -> DiscordUserId {
        DiscordUserId::new(n)
    }
    fn c(n: u64) -> EveCharacterId {
        EveCharacterId::new(n)
    }
    fn t(n: i64) -> UnixMillis {
        UnixMillis(n)
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn first_link_creates_user_and_primary_character() {
        let (s, _db, _d) = store().await;
        assert_eq!(
            s.link_character(u(1), &claim(c(9001), "Alice"), t(100))
                .await
                .unwrap(),
            LinkResult::Linked
        );
        let chars = s.characters(u(1)).await.unwrap();
        assert_eq!(chars.len(), 1);
        assert_eq!(chars[0].character_id, c(9001));
        assert_eq!(chars[0].name, "Alice");
        assert!(chars[0].is_primary);
        assert_eq!(chars[0].linked_at, t(100));
        let user = s.user(u(1)).await.unwrap().unwrap();
        assert_eq!(user.created_at, t(100));
        assert_eq!(user.delivery, DeliveryState::Unknown);
        assert_eq!(user.consent_at, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn relinking_same_character_is_idempotent() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), &claim(c(9001), "Alice"), t(100))
            .await
            .unwrap();
        assert_eq!(
            s.link_character(u(1), &claim(c(9001), "Alice Renamed"), t(500))
                .await
                .unwrap(),
            LinkResult::AlreadyLinked
        );
        let chars = s.characters(u(1)).await.unwrap();
        assert_eq!(chars.len(), 1);
        assert_eq!(chars[0].name, "Alice Renamed");
        assert_eq!(chars[0].linked_at, t(100));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn character_linked_to_another_user_conflicts() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), &claim(c(9001), "Alice"), t(100))
            .await
            .unwrap();
        let err = s
            .link_character(u(2), &claim(c(9001), "Mallory"), t(200))
            .await
            .unwrap_err();
        assert_eq!(err, AccountsStoreError::Conflict);
        let owner = s.characters(u(1)).await.unwrap();
        assert_eq!(owner[0].name, "Alice");
        assert!(s.characters(u(2)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn second_character_is_not_primary() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), &claim(c(1), "One"), t(1))
            .await
            .unwrap();
        s.link_character(u(1), &claim(c(2), "Two"), t(2))
            .await
            .unwrap();
        let chars = s.characters(u(1)).await.unwrap();
        assert_eq!(chars.len(), 2);
        assert_eq!(chars.iter().filter(|x| x.is_primary).count(), 1);
        assert!(
            chars
                .iter()
                .find(|x| x.character_id == c(1))
                .unwrap()
                .is_primary
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unlink_all_removes_characters_but_keeps_user_consent_and_unrelated_tables() {
        let (s, db, _d) = store().await;
        sqlx::query("CREATE TABLE scratch_alerts (id BIGSERIAL PRIMARY KEY, owner BIGINT)")
            .execute(db.pool())
            .await
            .unwrap();
        sqlx::query("INSERT INTO scratch_alerts (owner) VALUES (1)")
            .execute(db.pool())
            .await
            .unwrap();
        s.link_character(u(1), &claim(c(1), "One"), t(1))
            .await
            .unwrap();
        s.link_character(u(1), &claim(c(2), "Two"), t(2))
            .await
            .unwrap();
        s.record_consent(u(1), t(3)).await.unwrap();
        assert_eq!(s.unlink_all(u(1)).await.unwrap(), 2);
        assert!(s.characters(u(1)).await.unwrap().is_empty());
        assert_eq!(s.user(u(1)).await.unwrap().unwrap().consent_at, Some(t(3)));
        let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM scratch_alerts")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(n, 1);
        assert_eq!(s.unlink_all(u(1)).await.unwrap(), 0);
        // After unlinking, a new link becomes primary again.
        s.link_character(u(1), &claim(c(3), "Three"), t(4))
            .await
            .unwrap();
        assert!(s.characters(u(1)).await.unwrap()[0].is_primary);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn delete_user_removes_characters_and_user_row_only_for_that_user() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), &claim(c(1), "One"), t(1))
            .await
            .unwrap();
        s.link_character(u(1), &claim(c(2), "Two"), t(2))
            .await
            .unwrap();
        s.record_consent(u(1), t(3)).await.unwrap();
        s.link_character(u(2), &claim(c(3), "Other"), t(4))
            .await
            .unwrap();
        assert_eq!(s.delete_user(u(1)).await.unwrap(), 3);
        assert!(s.user(u(1)).await.unwrap().is_none());
        assert!(s.characters(u(1)).await.unwrap().is_empty());
        assert!(s.user(u(2)).await.unwrap().is_some());
        assert_eq!(s.characters(u(2)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn delete_user_is_idempotent() {
        let (s, _db, _d) = store().await;
        s.record_consent(u(1), t(1)).await.unwrap();
        assert_eq!(s.delete_user(u(1)).await.unwrap(), 1);
        assert_eq!(s.delete_user(u(1)).await.unwrap(), 0);
        assert_eq!(s.delete_user(u(7)).await.unwrap(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_id_above_i64_max_is_rejected_before_sql() {
        let (s, db, _d) = store().await;
        let err = s
            .link_character(u(1 << 63), &claim(c(1), "X"), t(1))
            .await
            .unwrap_err();
        assert!(matches!(err, AccountsStoreError::Storage(_)));
        let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM accounts_users")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(n, 0);
        assert!(s.user(u(u64::MAX)).await.is_err());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn record_delivery_round_trips_each_state() {
        let (s, _db, _d) = store().await;
        for state in [
            DeliveryState::Ok,
            DeliveryState::NeedsAttention(DeliveryFailureCode::AppUninstalled),
            DeliveryState::NeedsAttention(DeliveryFailureCode::Blocked),
            DeliveryState::NeedsAttention(DeliveryFailureCode::Other),
            DeliveryState::Unknown,
        ] {
            s.record_delivery(u(7), state, t(10)).await.unwrap();
            assert_eq!(s.user(u(7)).await.unwrap().unwrap().delivery, state);
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn claim_test_slot_stamps_then_refuses_inside_the_cooldown() {
        let (s, _db, _d) = store().await;
        let cd = Duration::from_secs(60);
        assert_eq!(
            s.claim_test_slot(u(7), t(1_000), cd).await.unwrap(),
            TestClaim::Claimed
        );
        assert_eq!(
            s.user(u(7)).await.unwrap().unwrap().last_test_at,
            Some(t(1_000))
        );
        assert_eq!(
            s.claim_test_slot(u(7), t(21_000), cd).await.unwrap(),
            TestClaim::TooSoon {
                retry_in: Duration::from_secs(40)
            }
        );
        // A refusal does not move the stamp.
        assert_eq!(
            s.user(u(7)).await.unwrap().unwrap().last_test_at,
            Some(t(1_000))
        );
        assert_eq!(
            s.claim_test_slot(u(7), t(61_000), cd).await.unwrap(),
            TestClaim::Claimed
        );
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn concurrent_claims_admit_exactly_one() {
        let (s, _db, _d) = store().await;
        let s = std::sync::Arc::new(s);
        let mut tasks = Vec::new();
        for _ in 0..8 {
            let s = s.clone();
            tasks.push(tokio::spawn(async move {
                s.claim_test_slot(u(7), t(1_000), Duration::from_secs(60))
                    .await
                    .unwrap()
            }));
        }
        let mut claimed = 0;
        for task in tasks {
            if task.await.unwrap() == TestClaim::Claimed {
                claimed += 1;
            }
        }
        assert_eq!(claimed, 1);
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn concurrent_first_uses_create_one_workspace() {
        let (s, db, _d) = store().await;
        let s = std::sync::Arc::new(s);
        let mut tasks = Vec::new();
        for _ in 0..8 {
            let s = s.clone();
            tasks.push(tokio::spawn(async move {
                s.ensure_discord_workspace(u(7), t(1)).await.unwrap()
            }));
        }
        let mut ids = Vec::new();
        for task in tasks {
            ids.push(task.await.unwrap());
        }
        ids.dedup();
        assert_eq!(ids.len(), 1);
        let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM accounts_workspaces")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(n, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn delete_user_removes_the_workspace_and_leaves_others() {
        let (s, db, _d) = store().await;
        s.link_character(u(1), &claim(c(1), "One"), t(1))
            .await
            .unwrap();
        s.link_character(u(2), &claim(c(2), "Two"), t(2))
            .await
            .unwrap();
        let w1 = s.discord_workspace(u(1)).await.unwrap().unwrap();
        s.delete_user(u(1)).await.unwrap();
        assert!(s.workspace(&w1).await.unwrap().is_none());
        assert!(s.discord_workspace(u(1)).await.unwrap().is_none());
        let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM accounts_workspaces")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(n, 1);
    }

    async fn owner_of(db: &Database, character: u64) -> Option<String> {
        sqlx::query_scalar("SELECT owner_hash FROM accounts_characters WHERE character_id = $1")
            .bind(i64::try_from(character).unwrap())
            .fetch_one(db.pool())
            .await
            .unwrap()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn linking_stores_the_owner_and_a_later_login_by_the_same_user_refreshes_it() {
        let (s, db, _d) = store().await;
        s.link_character(u(1), &owned(c(5), "Five", "A"), t(1))
            .await
            .unwrap();
        assert_eq!(owner_of(&db, 5).await.as_deref(), Some("A"));
        s.link_character(u(1), &owned(c(5), "Five", "B"), t(2))
            .await
            .unwrap();
        assert_eq!(owner_of(&db, 5).await.as_deref(), Some("B"));
        // A token without an owner never erases a stored one.
        s.link_character(u(1), &claim(c(5), "Five"), t(3))
            .await
            .unwrap();
        assert_eq!(owner_of(&db, 5).await.as_deref(), Some("B"));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn web_sign_in_with_a_new_character_creates_a_workspace_without_discord() {
        let (s, db, _d) = store().await;
        let first = s
            .web_sign_in(&owned(c(5), "Five", "A"), t(10))
            .await
            .unwrap();
        assert_eq!(first.outcome, crate::WebSignInOutcome::NewWorkspace);
        let record = s.workspace(&first.workspace).await.unwrap().unwrap();
        assert_eq!(record.created_at, t(10));
        assert_eq!(record.discord_user, None);
        let chars = s.workspace_characters(&first.workspace).await.unwrap();
        assert_eq!(chars.len(), 1);
        assert!(chars[0].is_primary);
        assert_eq!(owner_of(&db, 5).await.as_deref(), Some("A"));

        let again = s
            .web_sign_in(&owned(c(5), "Five Renamed", "A"), t(20))
            .await
            .unwrap();
        assert_eq!(again.outcome, crate::WebSignInOutcome::Existing);
        assert_eq!(again.workspace, first.workspace);
        let chars = s.workspace_characters(&first.workspace).await.unwrap();
        assert_eq!(chars[0].name, "Five Renamed");
        assert_eq!(chars[0].linked_at, t(10));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn web_sign_in_refuses_a_link_that_has_no_stored_owner_and_changes_nothing() {
        let (s, db, _d) = store().await;
        s.link_character(u(1), &claim(c(5), "Five"), t(1))
            .await
            .unwrap();
        let err = s
            .web_sign_in(&owned(c(5), "Five", "A"), t(2))
            .await
            .unwrap_err();
        assert_eq!(err, AccountsStoreError::OwnerUnconfirmed);
        assert_eq!(owner_of(&db, 5).await, None);
        assert_eq!(s.characters(u(1)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn web_sign_in_needs_an_owner_claim_in_the_token() {
        let (s, db, _d) = store().await;
        let err = s.web_sign_in(&claim(c(5), "Five"), t(1)).await.unwrap_err();
        assert_eq!(err, AccountsStoreError::OwnerMissing);
        let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM accounts_workspaces")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(n, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_sold_character_leaves_the_sellers_workspace_and_the_buyer_starts_empty() {
        let (s, db, _d) = store().await;
        s.link_character(u(1), &owned(c(5), "Sold", "SELLER"), t(1))
            .await
            .unwrap();
        s.link_character(u(1), &owned(c(6), "Alt", "SELLER"), t(2))
            .await
            .unwrap();
        s.record_consent(u(1), t(3)).await.unwrap();
        let seller = s.discord_workspace(u(1)).await.unwrap().unwrap();

        let buyer = s
            .web_sign_in(&owned(c(5), "Sold", "BUYER"), t(10))
            .await
            .unwrap();
        assert_eq!(buyer.outcome, crate::WebSignInOutcome::Transferred);
        assert_ne!(buyer.workspace, seller);
        assert_eq!(owner_of(&db, 5).await.as_deref(), Some("BUYER"));
        let bought = s.workspace_characters(&buyer.workspace).await.unwrap();
        assert_eq!(bought.len(), 1);
        assert!(bought[0].is_primary);
        // The seller keeps their workspace, Discord and consent; the alt becomes primary.
        let left = s.workspace_characters(&seller).await.unwrap();
        assert_eq!(left.len(), 1);
        assert_eq!(left[0].character_id, c(6));
        assert!(left[0].is_primary);
        assert_eq!(s.discord_workspace(u(1)).await.unwrap(), Some(seller));
        assert_eq!(s.user(u(1)).await.unwrap().unwrap().consent_at, Some(t(3)));
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn concurrent_first_sign_ins_of_one_character_create_one_workspace() {
        let (s, db, _d) = store().await;
        let s = std::sync::Arc::new(s);
        let mut tasks = Vec::new();
        for _ in 0..8 {
            let s = s.clone();
            tasks.push(tokio::spawn(async move {
                s.web_sign_in(&owned(c(5), "Five", "A"), t(1))
                    .await
                    .unwrap()
            }));
        }
        let mut workspaces = Vec::new();
        for task in tasks {
            workspaces.push(task.await.unwrap().workspace);
        }
        workspaces.dedup();
        assert_eq!(workspaces.len(), 1);
        let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM accounts_workspaces")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(n, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_login_attaches_a_new_discord_user_to_the_web_workspace() {
        let (s, _db, _d) = store().await;
        let web = s
            .web_sign_in(&owned(c(5), "Five", "A"), t(1))
            .await
            .unwrap()
            .workspace;
        assert_eq!(
            s.link_character(u(9), &owned(c(5), "Five", "A"), t(2))
                .await
                .unwrap(),
            LinkResult::Linked
        );
        assert_eq!(s.discord_workspace(u(9)).await.unwrap(), Some(web.clone()));
        assert_eq!(s.characters(u(9)).await.unwrap().len(), 1);
        let record = s.workspace(&web).await.unwrap().unwrap();
        assert_eq!(record.discord_user, Some(u(9)));
        assert_eq!(record.created_at, t(1));
        // The same Discord user logging in again changes nothing.
        assert_eq!(
            s.link_character(u(9), &owned(c(5), "Five", "A"), t(3))
                .await
                .unwrap(),
            LinkResult::AlreadyLinked
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_login_never_merges_a_web_workspace_into_existing_discord_data() {
        let (s, _db, _d) = store().await;
        s.link_character(u(9), &owned(c(8), "Other", "X"), t(1))
            .await
            .unwrap();
        let web = s
            .web_sign_in(&owned(c(5), "Five", "A"), t(2))
            .await
            .unwrap()
            .workspace;
        let err = s
            .link_character(u(9), &owned(c(5), "Five", "A"), t(3))
            .await
            .unwrap_err();
        assert_eq!(err, AccountsStoreError::WorkspaceMergeRefused);
        assert_eq!(s.workspace(&web).await.unwrap().unwrap().discord_user, None);
        assert_eq!(s.characters(u(9)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_login_of_a_character_owned_by_another_discord_user_still_conflicts() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), &owned(c(5), "Five", "A"), t(1))
            .await
            .unwrap();
        let err = s
            .link_character(u(2), &owned(c(5), "Five", "A"), t(2))
            .await
            .unwrap_err();
        assert_eq!(err, AccountsStoreError::Conflict);
        assert_eq!(s.characters(u(1)).await.unwrap().len(), 1);
        assert!(s.characters(u(2)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_login_with_a_changed_owner_takes_over_a_sold_character() {
        let (s, db, _d) = store().await;
        s.link_character(u(1), &owned(c(5), "Sold", "SELLER"), t(1))
            .await
            .unwrap();
        assert_eq!(
            s.link_character(u(2), &owned(c(5), "Sold", "BUYER"), t(2))
                .await
                .unwrap(),
            LinkResult::Linked
        );
        assert!(s.characters(u(1)).await.unwrap().is_empty());
        assert_eq!(s.characters(u(2)).await.unwrap().len(), 1);
        assert_eq!(owner_of(&db, 5).await.as_deref(), Some("BUYER"));
    }

    async fn count(db: &Database, sql: &'static str) -> i64 {
        sqlx::query_scalar(sql).fetch_one(db.pool()).await.unwrap()
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn two_users_linking_one_new_character_at_once_leave_it_with_exactly_one() {
        let (s, db, d) = store().await;
        let other = SqliteAccountStore::new(d.another().await);
        let (one, two) = (owned(c(5), "Pilot", "OWNER"), owned(c(5), "Pilot", "OWNER"));
        let (a, b) = tokio::join!(
            s.link_character(u(1), &one, t(1)),
            other.link_character(u(2), &two, t(1)),
        );
        // One wins the character; the other is refused as a second owner, never a raw error.
        let results = [a, b];
        let linked = results.iter().filter(|r| r.is_ok()).count();
        let refused = results
            .iter()
            .filter(|r| matches!(r, Err(AccountsStoreError::Conflict)))
            .count();
        assert_eq!((linked, refused), (1, 1), "{results:?}");
        assert_eq!(
            count(&db, "SELECT COUNT(*) FROM accounts_characters").await,
            1
        );
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn two_first_links_of_one_user_make_exactly_one_primary() {
        let (s, db, d) = store().await;
        for round in 0..10u64 {
            let user = 100 + round;
            let other = SqliteAccountStore::new(d.another().await);
            let (first, second) = (
                owned(c(1_000 + round * 2), "A", "OA"),
                owned(c(1_001 + round * 2), "B", "OB"),
            );
            let (a, b) = tokio::join!(
                s.link_character(u(user), &first, t(1)),
                other.link_character(u(user), &second, t(1)),
            );
            a.unwrap();
            b.unwrap();
            let characters = s.characters(u(user)).await.unwrap();
            assert_eq!(characters.len(), 2, "round {round}");
            assert_eq!(
                characters.iter().filter(|c| c.is_primary).count(),
                1,
                "round {round}"
            );
        }
        assert_eq!(
            count(&db, "SELECT COUNT(*) FROM accounts_workspaces").await,
            10
        );
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn characters_swapping_owners_at_once_do_not_deadlock() {
        let (s, db, d) = store().await;
        s.link_character(u(1), &owned(c(10), "A", "A1"), t(1))
            .await
            .unwrap();
        s.link_character(u(2), &owned(c(20), "B", "B1"), t(1))
            .await
            .unwrap();
        let other = SqliteAccountStore::new(d.another().await);
        // Each user logs in with the other's character after it was sold to them: the two
        // transactions move rows between the same two workspaces in opposite directions.
        let (a, b) = tokio::join!(
            s.link_character(u(1), &owned(c(20), "B", "B2"), t(2)),
            other.link_character(u(2), &owned(c(10), "A", "A2"), t(2)),
        );
        assert_eq!(a.unwrap(), LinkResult::Linked);
        assert_eq!(b.unwrap(), LinkResult::Linked);
        let names = |cs: Vec<LinkedCharacter>| cs.into_iter().map(|c| c.name).collect::<Vec<_>>();
        assert_eq!(names(s.characters(u(1)).await.unwrap()), ["B"]);
        assert_eq!(names(s.characters(u(2)).await.unwrap()), ["A"]);
        assert_eq!(
            count(
                &db,
                "SELECT COUNT(*) FROM accounts_characters WHERE is_primary = 1"
            )
            .await,
            2
        );
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn deleting_an_account_racing_new_links_never_errors_or_orphans_rows() {
        let (s, db, d) = store().await;
        let other = SqliteAccountStore::new(d.another().await);
        for round in 0..15u64 {
            let user = 200 + round;
            s.link_character(u(user), &owned(c(2_000 + round * 2), "A", "OA"), t(1))
                .await
                .unwrap();
            let extra = owned(c(2_001 + round * 2), "B", "OB");
            let (deleted, linked) = tokio::join!(
                s.delete_user(u(user)),
                other.link_character(u(user), &extra, t(2))
            );
            deleted.unwrap();
            linked.unwrap();
            // Either order is valid; what is not valid is a character without its workspace.
            let orphans = count(
                &db,
                "SELECT COUNT(*) FROM accounts_characters c
                 WHERE NOT EXISTS (SELECT 1 FROM accounts_workspaces w WHERE w.workspace_id = c.workspace_id)",
            )
            .await;
            assert_eq!(orphans, 0, "round {round}");
            let users = count(
                &db,
                "SELECT COUNT(*) FROM accounts_users u
                 WHERE NOT EXISTS (SELECT 1 FROM accounts_workspaces w WHERE w.workspace_id = u.workspace_id)",
            )
            .await;
            assert_eq!(users, 0, "round {round}");
        }
    }

    async fn count_workspace(db: &Database, workspace: &str) -> i64 {
        sqlx::query_scalar("SELECT COUNT(*) FROM accounts_workspaces WHERE workspace_id = $1")
            .bind(workspace)
            .fetch_one(db.pool())
            .await
            .unwrap()
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_web_sign_in_racing_the_erasure_of_its_workspace_never_leaves_a_workspace_without_its_character(
    ) {
        let (s, db, d) = store().await;
        let other = SqliteAccountStore::new(d.another().await);
        for round in 0..15u64 {
            let (user, character) = (300 + round, 3_000 + round);
            let claim = owned(c(character), "Pilot", "OWNER");
            s.link_character(u(user), &claim, t(1)).await.unwrap();
            let (deleted, signed_in) =
                tokio::join!(s.delete_user(u(user)), other.web_sign_in(&claim, t(2)));
            deleted.unwrap();
            let signed_in = signed_in.unwrap();
            let home: Option<String> = sqlx::query_scalar(
                "SELECT workspace_id FROM accounts_characters WHERE character_id = $1",
            )
            .bind(i64::try_from(character).unwrap())
            .fetch_optional(db.pool())
            .await
            .unwrap();
            let exists = count_workspace(&db, signed_in.workspace.as_str()).await;
            match home {
                // The sign-in came after the erasure and made a new home, or it came before
                // and the character is still there: the session workspace holds the character.
                Some(home) => assert_eq!(home, signed_in.workspace.as_str(), "round {round}"),
                // The sign-in committed first and the erasure then removed that workspace: it
                // is gone entirely. What must never happen is a workspace that exists
                // without the character the session was issued for.
                None => assert_eq!(
                    exists, 0,
                    "round {round}: a workspace outlived its character"
                ),
            }
        }
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn two_web_users_claiming_one_discord_less_workspace_attach_only_one() {
        let (s, db, d) = store().await;
        s.web_sign_in(&owned(c(7), "Web", "OWNER"), t(1))
            .await
            .unwrap();
        let other = SqliteAccountStore::new(d.another().await);
        let claim = owned(c(7), "Web", "OWNER");
        let (a, b) = tokio::join!(
            s.link_character(u(1), &claim, t(2)),
            other.link_character(u(2), &claim, t(2)),
        );
        let results = [a, b];
        assert_eq!(
            results.iter().filter(|r| r.is_ok()).count(),
            1,
            "{results:?}"
        );
        assert!(
            results
                .iter()
                .any(|r| matches!(r, Err(AccountsStoreError::Conflict))),
            "{results:?}"
        );
        assert_eq!(count(&db, "SELECT COUNT(*) FROM accounts_users").await, 1);
    }

    async fn wait_for_lock_waiter(db: &Database) {
        for _ in 0..2_000 {
            let waiting: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM pg_stat_activity
                 WHERE datname = current_database() AND wait_event_type = 'Lock'",
            )
            .fetch_one(db.pool())
            .await
            .unwrap();
            if waiting > 0 {
                return;
            }
            tokio::task::yield_now().await;
        }
        panic!("no session ever waited for a lock");
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_web_sign_in_that_waited_for_an_unlink_does_not_trust_the_old_link() {
        let (s, db, d) = store().await;
        let claim = owned(c(9), "Pilot", "OWNER");
        s.link_character(u(1), &claim, t(1)).await.unwrap();
        let workspace: String = sqlx::query_scalar("SELECT workspace_id FROM accounts_characters")
            .fetch_one(db.pool())
            .await
            .unwrap();
        // An unlink has locked the workspace and deleted the character, but not committed.
        let mut unlink = d.db.begin().await.unwrap();
        sqlx::query("SELECT 1 FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE")
            .bind(&workspace)
            .execute(&mut *unlink)
            .await
            .unwrap();
        sqlx::query("DELETE FROM accounts_characters")
            .execute(&mut *unlink)
            .await
            .unwrap();
        let other = SqliteAccountStore::new(d.another().await);
        let sign_in = tokio::spawn(async move { other.web_sign_in(&claim, t(2)).await });
        wait_for_lock_waiter(&db).await;
        unlink.commit().await.unwrap();
        let signed = sign_in.await.unwrap().unwrap();
        assert_eq!(signed.outcome, WebSignInOutcome::NewWorkspace);
        assert_ne!(signed.workspace.as_str(), workspace);
    }
}
