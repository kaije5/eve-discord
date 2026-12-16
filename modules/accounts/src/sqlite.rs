//! SQLite adapter for [`AccountStore`]. Ids are converted with checked conversions; a value that
//! does not fit a signed 64-bit integer is an error, never wrapped.

use futures_util::future::BoxFuture;
use kernel::{DiscordUserId, EveCharacterId, IdError, UnixMillis};
use platform_storage::{Connection, Database, StorageError};
use sqlx::Row;

use std::time::Duration;

use crate::{
    AccountStore, AccountsStoreError, DeliveryFailureCode, DeliveryState, LinkResult,
    LinkedCharacter, TestClaim, UserRecord,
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
    storage(error)
}

fn sql_err(error: sqlx::Error) -> AccountsStoreError {
    storage(StorageError::from(error))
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

async fn ensure_user(
    conn: &mut Connection,
    user: i64,
    now: UnixMillis,
) -> Result<(), AccountsStoreError> {
    sqlx::query("INSERT OR IGNORE INTO accounts_users (discord_user_id, created_at) VALUES (?, ?)")
        .bind(user)
        .bind(now.as_i64())
        .execute(conn)
        .await
        .map_err(sql_err)?;
    Ok(())
}

impl AccountStore for SqliteAccountStore {
    fn link_character(
        &self,
        user: DiscordUserId,
        character: EveCharacterId,
        name: &str,
        now: UnixMillis,
    ) -> BoxFuture<'_, Result<LinkResult, AccountsStoreError>> {
        let name = name.to_owned();
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let character = character.to_db().map_err(id_err)?;
            let mut tx = self.db.begin().await.map_err(store_err)?;
            let owner: Option<i64> = sqlx::query_scalar(
                "SELECT discord_user_id FROM accounts_characters WHERE character_id = ?",
            )
            .bind(character)
            .fetch_optional(&mut *tx)
            .await
            .map_err(sql_err)?;
            let result = match owner {
                Some(owner) if owner != user => return Err(AccountsStoreError::Conflict),
                Some(_) => {
                    sqlx::query(
                        "UPDATE accounts_characters SET character_name = ? WHERE character_id = ?",
                    )
                    .bind(&name)
                    .bind(character)
                    .execute(&mut *tx)
                    .await
                    .map_err(sql_err)?;
                    LinkResult::AlreadyLinked
                }
                None => {
                    ensure_user(&mut tx, user, now).await?;
                    let existing: i64 = sqlx::query_scalar(
                        "SELECT COUNT(*) FROM accounts_characters WHERE discord_user_id = ?",
                    )
                    .bind(user)
                    .fetch_one(&mut *tx)
                    .await
                    .map_err(sql_err)?;
                    sqlx::query(
                        "INSERT INTO accounts_characters \
                         (character_id, discord_user_id, character_name, is_primary, linked_at) \
                         VALUES (?, ?, ?, ?, ?)",
                    )
                    .bind(character)
                    .bind(user)
                    .bind(&name)
                    .bind(i64::from(existing == 0))
                    .bind(now.as_i64())
                    .execute(&mut *tx)
                    .await
                    .map_err(sql_err)?;
                    LinkResult::Linked
                }
            };
            tx.commit().await.map_err(sql_err)?;
            Ok(result)
        })
    }

    fn unlink_all(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u32, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let done = sqlx::query("DELETE FROM accounts_characters WHERE discord_user_id = ?")
                .bind(user)
                .execute(self.db.pool())
                .await
                .map_err(sql_err)?;
            Ok(u32::try_from(done.rows_affected()).unwrap_or(u32::MAX))
        })
    }

    fn delete_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let mut tx = self.db.begin().await.map_err(store_err)?;
            let mut removed = 0;
            for sql in [
                "DELETE FROM accounts_characters WHERE discord_user_id = ?",
                "DELETE FROM accounts_users WHERE discord_user_id = ?",
            ] {
                removed += sqlx::query(sql)
                    .bind(user)
                    .execute(&mut *tx)
                    .await
                    .map_err(sql_err)?
                    .rows_affected();
            }
            tx.commit().await.map_err(sql_err)?;
            Ok(removed)
        })
    }

    fn characters(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<Vec<LinkedCharacter>, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let rows = sqlx::query(
                "SELECT character_id, character_name, is_primary, linked_at \
                 FROM accounts_characters WHERE discord_user_id = ? ORDER BY linked_at, character_id",
            )
            .bind(user)
            .fetch_all(self.db.pool())
            .await
            .map_err(sql_err)?;
            rows.iter()
                .map(|row| {
                    Ok(LinkedCharacter {
                        character_id: EveCharacterId::from_db(row.get("character_id"))
                            .map_err(id_err)?,
                        name: row.get("character_name"),
                        is_primary: row.get::<i64, _>("is_primary") == 1,
                        linked_at: UnixMillis(row.get("linked_at")),
                    })
                })
                .collect()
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
                 FROM accounts_users WHERE discord_user_id = ?",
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
                "UPDATE accounts_users SET consent_at = COALESCE(consent_at, ?) WHERE discord_user_id = ?",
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
                "UPDATE accounts_users SET delivery_state = ?, delivery_code = ?, delivery_checked_at = ? \
                 WHERE discord_user_id = ? AND (delivery_checked_at IS NULL OR delivery_checked_at <= ?)",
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

    fn claim_test_slot(
        &self,
        user: DiscordUserId,
        now: UnixMillis,
        cooldown: Duration,
    ) -> BoxFuture<'_, Result<TestClaim, AccountsStoreError>> {
        Box::pin(async move {
            let user = user.to_db().map_err(id_err)?;
            let cooldown_ms = i64::try_from(cooldown.as_millis()).unwrap_or(i64::MAX);
            // `begin` takes the write lock (BEGIN IMMEDIATE), so the read and the write below
            // cannot interleave with another claim.
            let mut tx = self.db.begin().await.map_err(store_err)?;
            ensure_user(&mut tx, user, now).await?;
            let last: Option<i64> = sqlx::query_scalar(
                "SELECT last_test_at FROM accounts_users WHERE discord_user_id = ?",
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
            sqlx::query("UPDATE accounts_users SET last_test_at = ? WHERE discord_user_id = ?")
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
    use crate::{
        AccountStore, AccountsStoreError, DeliveryFailureCode, DeliveryState, LinkResult, TestClaim,
    };
    use kernel::{DiscordUserId, EveCharacterId, UnixMillis};
    use platform_storage::{Database, StorageConfig};
    use std::time::Duration;
    use tempfile::TempDir;

    async fn store() -> (SqliteAccountStore, Database, TempDir) {
        let dir = TempDir::new().unwrap();
        let db = Database::connect(&StorageConfig {
            path: dir.path().join("t.db"),
            max_connections: 4,
            busy_timeout: Duration::from_secs(5),
        })
        .await
        .unwrap();
        db.migrate().await.unwrap();
        (SqliteAccountStore::new(db.clone()), db, dir)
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
    async fn first_link_creates_user_and_primary_character() {
        let (s, _db, _d) = store().await;
        assert_eq!(
            s.link_character(u(1), c(9001), "Alice", t(100))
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
    async fn relinking_same_character_is_idempotent() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), c(9001), "Alice", t(100))
            .await
            .unwrap();
        assert_eq!(
            s.link_character(u(1), c(9001), "Alice Renamed", t(500))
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
    async fn character_linked_to_another_user_conflicts() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), c(9001), "Alice", t(100))
            .await
            .unwrap();
        let err = s
            .link_character(u(2), c(9001), "Mallory", t(200))
            .await
            .unwrap_err();
        assert_eq!(err, AccountsStoreError::Conflict);
        let owner = s.characters(u(1)).await.unwrap();
        assert_eq!(owner[0].name, "Alice");
        assert!(s.characters(u(2)).await.unwrap().is_empty());
    }

    #[tokio::test]
    async fn second_character_is_not_primary() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), c(1), "One", t(1)).await.unwrap();
        s.link_character(u(1), c(2), "Two", t(2)).await.unwrap();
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
    async fn unlink_all_removes_characters_but_keeps_user_consent_and_unrelated_tables() {
        let (s, db, _d) = store().await;
        sqlx::query("CREATE TABLE scratch_alerts (id INTEGER PRIMARY KEY, owner INTEGER)")
            .execute(db.pool())
            .await
            .unwrap();
        sqlx::query("INSERT INTO scratch_alerts (owner) VALUES (1)")
            .execute(db.pool())
            .await
            .unwrap();
        s.link_character(u(1), c(1), "One", t(1)).await.unwrap();
        s.link_character(u(1), c(2), "Two", t(2)).await.unwrap();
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
        s.link_character(u(1), c(3), "Three", t(4)).await.unwrap();
        assert!(s.characters(u(1)).await.unwrap()[0].is_primary);
    }

    #[tokio::test]
    async fn delete_user_removes_characters_and_user_row_only_for_that_user() {
        let (s, _db, _d) = store().await;
        s.link_character(u(1), c(1), "One", t(1)).await.unwrap();
        s.link_character(u(1), c(2), "Two", t(2)).await.unwrap();
        s.record_consent(u(1), t(3)).await.unwrap();
        s.link_character(u(2), c(3), "Other", t(4)).await.unwrap();
        assert_eq!(s.delete_user(u(1)).await.unwrap(), 3);
        assert!(s.user(u(1)).await.unwrap().is_none());
        assert!(s.characters(u(1)).await.unwrap().is_empty());
        assert!(s.user(u(2)).await.unwrap().is_some());
        assert_eq!(s.characters(u(2)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    async fn delete_user_is_idempotent() {
        let (s, _db, _d) = store().await;
        s.record_consent(u(1), t(1)).await.unwrap();
        assert_eq!(s.delete_user(u(1)).await.unwrap(), 1);
        assert_eq!(s.delete_user(u(1)).await.unwrap(), 0);
        assert_eq!(s.delete_user(u(7)).await.unwrap(), 0);
    }

    #[tokio::test]
    async fn discord_id_above_i64_max_is_rejected_before_sql() {
        let (s, db, _d) = store().await;
        let err = s
            .link_character(u(1 << 63), c(1), "X", t(1))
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

    #[tokio::test]
    async fn migration_0003_applies_after_0002() {
        let (_s, db, _d) = store().await;
        let versions: Vec<i64> =
            sqlx::query_scalar("SELECT version FROM _sqlx_migrations ORDER BY version")
                .fetch_all(db.pool())
                .await
                .unwrap();
        // Later migrations (other modules) may follow; 0003 must come right after 0002.
        assert_eq!(versions[..3], [1, 2, 3]);
    }
}
