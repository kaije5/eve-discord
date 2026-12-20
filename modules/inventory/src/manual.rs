//! Manual stock, private location aliases and stock floors. Every write names the workspace,
//! checks it, and is guarded by the expected version where a row can change.

use kernel::{TypeId, UnixMillis, WorkspaceId};
use sqlx::postgres::PgRow;
use sqlx::PgConnection;
use sqlx::Row;

use crate::{InventoryError, InventoryStore};

/// Most units one entry, floor or reservation may hold: ESI's own 32-bit quantity limit.
pub const MAX_QUANTITY: u64 = 2_147_483_647;
const MAX_ALIAS_CHARS: usize = 80;
const MAX_AUTHOR_CHARS: usize = 32;

/// A quantity the owner entered by hand at a location. One per workspace, location and type.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ManualEntry {
    pub stock_id: String,
    pub location_id: u64,
    pub type_id: TypeId,
    pub quantity: u64,
    /// Who made the latest change (`web`, `discord`).
    pub author: String,
    pub created_at: UnixMillis,
    pub updated_at: UnixMillis,
    pub version: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Alias {
    pub location_id: u64,
    pub alias: String,
    pub updated_at: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Floor {
    pub type_id: TypeId,
    pub quantity: u64,
    pub updated_at: UnixMillis,
}

fn to_i64(value: u64) -> Result<i64, InventoryError> {
    i64::try_from(value).map_err(|_| InventoryError::Range("value"))
}

fn to_u64(value: i64) -> Result<u64, InventoryError> {
    u64::try_from(value).map_err(|_| InventoryError::Range("value"))
}

fn check_quantity(quantity: u64) -> Result<(), InventoryError> {
    if (1..=MAX_QUANTITY).contains(&quantity) {
        Ok(())
    } else {
        Err(InventoryError::Invalid(
            "quantity must be between 1 and 2147483647",
        ))
    }
}

fn check_author(author: &str) -> Result<(), InventoryError> {
    let ok = !author.is_empty()
        && author.chars().count() <= MAX_AUTHOR_CHARS
        && author.chars().all(|c| !c.is_control());
    if ok {
        Ok(())
    } else {
        Err(InventoryError::Invalid("author is not valid"))
    }
}

/// Stock ids are 32 lowercase hex characters; anything else cannot exist, so it is not found.
fn well_formed(stock_id: &str) -> Result<(), InventoryError> {
    let ok = stock_id.len() == 32
        && stock_id
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b));
    if ok {
        Ok(())
    } else {
        Err(InventoryError::NotFound)
    }
}

fn is_unique_violation(error: &sqlx::Error) -> bool {
    error
        .as_database_error()
        .is_some_and(|e| e.is_unique_violation())
}

fn is_foreign_key_violation(error: &sqlx::Error) -> bool {
    error
        .as_database_error()
        .is_some_and(|e| e.is_foreign_key_violation())
}

/// A write that failed because its workspace is gone is `NotFound`, not a storage fault.
fn write_error(error: sqlx::Error) -> InventoryError {
    if is_foreign_key_violation(&error) {
        InventoryError::NotFound
    } else {
        error.into()
    }
}

fn entry_from_row(r: &PgRow) -> Result<ManualEntry, InventoryError> {
    let type_id: i64 = r.try_get("type_id")?;
    Ok(ManualEntry {
        stock_id: r.try_get("stock_id")?,
        location_id: to_u64(r.try_get("location_id")?)?,
        type_id: TypeId::new(u32::try_from(type_id).map_err(|_| InventoryError::Range("type id"))?),
        quantity: to_u64(r.try_get("quantity")?)?,
        author: r.try_get("author")?,
        created_at: UnixMillis(r.try_get("created_at")?),
        updated_at: UnixMillis(r.try_get("updated_at")?),
        version: to_u64(r.try_get("version")?)?,
    })
}

/// The columns of [`ManualEntry`], as a literal so queries stay static strings.
macro_rules! entry_columns {
    () => {
        "stock_id, location_id, type_id, quantity, author, created_at, updated_at, version"
    };
}

impl InventoryStore {
    pub async fn add_manual(
        &self,
        w: &WorkspaceId,
        author: &str,
        location_id: u64,
        type_id: TypeId,
        quantity: u64,
        now: UnixMillis,
    ) -> Result<ManualEntry, InventoryError> {
        check_author(author)?;
        check_quantity(quantity)?;
        if location_id == 0 {
            return Err(InventoryError::Invalid("choose a location"));
        }
        let stock_id = uuid::Uuid::new_v4().simple().to_string();
        let inserted = sqlx::query(
            "INSERT INTO inventory_manual_stock
                 (stock_id, workspace_id, location_id, type_id, quantity, author,
                  created_at, updated_at, version)
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1)",
        )
        .bind(&stock_id)
        .bind(w.as_str())
        .bind(to_i64(location_id)?)
        .bind(i64::from(type_id.get()))
        .bind(to_i64(quantity)?)
        .bind(author)
        .bind(now.as_i64())
        .bind(now.as_i64())
        .execute(self.pool())
        .await;
        match inserted {
            Ok(_) => Ok(ManualEntry {
                stock_id,
                location_id,
                type_id,
                quantity,
                author: author.to_owned(),
                created_at: now,
                updated_at: now,
                version: 1,
            }),
            Err(e) if is_unique_violation(&e) => Err(InventoryError::Conflict),
            // The workspace was deleted while the request was in flight.
            Err(e) if is_foreign_key_violation(&e) => Err(InventoryError::NotFound),
            Err(e) => Err(e.into()),
        }
    }

    pub async fn list_manual(&self, w: &WorkspaceId) -> Result<Vec<ManualEntry>, InventoryError> {
        let mut conn = crate::store::read_tx(self.db()).await?;
        Self::list_manual_in(&mut conn, w).await
    }

    pub(crate) async fn list_manual_in(
        conn: &mut PgConnection,
        w: &WorkspaceId,
    ) -> Result<Vec<ManualEntry>, InventoryError> {
        let rows = sqlx::query(concat!(
            "SELECT ",
            entry_columns!(),
            " FROM inventory_manual_stock WHERE workspace_id = $1 ORDER BY location_id, type_id"
        ))
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?;
        rows.iter().map(entry_from_row).collect()
    }

    /// Sets a new quantity when `expected_version` is still current. `NotFound` for a missing
    /// entry or one of another workspace, `Conflict` for a stale version.
    pub async fn update_manual(
        &self,
        w: &WorkspaceId,
        stock_id: &str,
        quantity: u64,
        expected_version: u64,
        author: &str,
        now: UnixMillis,
    ) -> Result<ManualEntry, InventoryError> {
        well_formed(stock_id)?;
        check_author(author)?;
        check_quantity(quantity)?;
        let row = sqlx::query(concat!(
            "UPDATE inventory_manual_stock
             SET quantity = $1, author = $2, updated_at = $3, version = version + 1
             WHERE stock_id = $4 AND workspace_id = $5 AND version = $6
             RETURNING ",
            entry_columns!()
        ))
        .bind(to_i64(quantity)?)
        .bind(author)
        .bind(now.as_i64())
        .bind(stock_id)
        .bind(w.as_str())
        .bind(to_i64(expected_version)?)
        .fetch_optional(self.pool())
        .await?;
        match row {
            Some(r) => entry_from_row(&r),
            None => Err(self.missing_or_stale(w, stock_id).await?),
        }
    }

    pub async fn delete_manual(
        &self,
        w: &WorkspaceId,
        stock_id: &str,
        expected_version: u64,
    ) -> Result<(), InventoryError> {
        well_formed(stock_id)?;
        let done = sqlx::query(
            "DELETE FROM inventory_manual_stock
             WHERE stock_id = $1 AND workspace_id = $2 AND version = $3",
        )
        .bind(stock_id)
        .bind(w.as_str())
        .bind(to_i64(expected_version)?)
        .execute(self.pool())
        .await?;
        if done.rows_affected() == 1 {
            Ok(())
        } else {
            Err(self.missing_or_stale(w, stock_id).await?)
        }
    }

    /// Why a guarded write matched no row.
    async fn missing_or_stale(
        &self,
        w: &WorkspaceId,
        stock_id: &str,
    ) -> Result<InventoryError, InventoryError> {
        let exists: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM inventory_manual_stock WHERE stock_id = $1 AND workspace_id = $2",
        )
        .bind(stock_id)
        .bind(w.as_str())
        .fetch_optional(self.pool())
        .await?;
        Ok(if exists.is_some() {
            InventoryError::Conflict
        } else {
            InventoryError::NotFound
        })
    }

    pub async fn set_alias(
        &self,
        w: &WorkspaceId,
        location_id: u64,
        alias: &str,
        now: UnixMillis,
    ) -> Result<(), InventoryError> {
        let alias = alias.trim();
        let ok = (1..=MAX_ALIAS_CHARS).contains(&alias.chars().count())
            && alias.chars().all(|c| !c.is_control());
        if !ok || location_id == 0 {
            return Err(InventoryError::Invalid(
                "a name has 1 to 80 characters and no line breaks or tabs",
            ));
        }
        sqlx::query(
            "INSERT INTO inventory_aliases (workspace_id, location_id, alias, updated_at)
             VALUES ($1, $2, $3, $4)
             ON CONFLICT (workspace_id, location_id)
             DO UPDATE SET alias = excluded.alias, updated_at = excluded.updated_at",
        )
        .bind(w.as_str())
        .bind(to_i64(location_id)?)
        .bind(alias)
        .bind(now.as_i64())
        .execute(self.pool())
        .await
        .map_err(write_error)?;
        Ok(())
    }

    /// Idempotent.
    pub async fn clear_alias(
        &self,
        w: &WorkspaceId,
        location_id: u64,
    ) -> Result<(), InventoryError> {
        sqlx::query("DELETE FROM inventory_aliases WHERE workspace_id = $1 AND location_id = $2")
            .bind(w.as_str())
            .bind(to_i64(location_id)?)
            .execute(self.pool())
            .await?;
        Ok(())
    }

    pub async fn aliases(&self, w: &WorkspaceId) -> Result<Vec<Alias>, InventoryError> {
        let mut conn = self.pool().acquire().await?;
        Self::aliases_in(&mut conn, w).await
    }

    pub(crate) async fn aliases_in(
        conn: &mut PgConnection,
        w: &WorkspaceId,
    ) -> Result<Vec<Alias>, InventoryError> {
        let rows = sqlx::query(
            "SELECT location_id, alias, updated_at FROM inventory_aliases
             WHERE workspace_id = $1 ORDER BY location_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?;
        rows.iter()
            .map(|r| {
                Ok(Alias {
                    location_id: to_u64(r.try_get("location_id")?)?,
                    alias: r.try_get("alias")?,
                    updated_at: UnixMillis(r.try_get("updated_at")?),
                })
            })
            .collect()
    }

    /// Sets the floor of a type; zero clears it.
    pub async fn set_floor(
        &self,
        w: &WorkspaceId,
        type_id: TypeId,
        quantity: u64,
        now: UnixMillis,
    ) -> Result<(), InventoryError> {
        if quantity > MAX_QUANTITY {
            return Err(InventoryError::Invalid(
                "quantity must be between 0 and 2147483647",
            ));
        }
        if quantity == 0 {
            sqlx::query("DELETE FROM inventory_floors WHERE workspace_id = $1 AND type_id = $2")
                .bind(w.as_str())
                .bind(i64::from(type_id.get()))
                .execute(self.pool())
                .await?;
            return Ok(());
        }
        sqlx::query(
            "INSERT INTO inventory_floors (workspace_id, type_id, quantity, updated_at)
             VALUES ($1, $2, $3, $4)
             ON CONFLICT (workspace_id, type_id)
             DO UPDATE SET quantity = excluded.quantity, updated_at = excluded.updated_at",
        )
        .bind(w.as_str())
        .bind(i64::from(type_id.get()))
        .bind(to_i64(quantity)?)
        .bind(now.as_i64())
        .execute(self.pool())
        .await
        .map_err(write_error)?;
        Ok(())
    }

    pub async fn floors(&self, w: &WorkspaceId) -> Result<Vec<Floor>, InventoryError> {
        let mut conn = self.pool().acquire().await?;
        Self::floors_in(&mut conn, w).await
    }

    pub(crate) async fn floors_in(
        conn: &mut PgConnection,
        w: &WorkspaceId,
    ) -> Result<Vec<Floor>, InventoryError> {
        let rows = sqlx::query(
            "SELECT type_id, quantity, updated_at FROM inventory_floors
             WHERE workspace_id = $1 ORDER BY type_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?;
        rows.iter()
            .map(|r| {
                let type_id: i64 = r.try_get("type_id")?;
                Ok(Floor {
                    type_id: TypeId::new(
                        u32::try_from(type_id).map_err(|_| InventoryError::Range("type id"))?,
                    ),
                    quantity: to_u64(r.try_get("quantity")?)?,
                    updated_at: UnixMillis(r.try_get("updated_at")?),
                })
            })
            .collect()
    }
}

#[cfg(test)]
mod tests {
    use kernel::{TypeId, UnixMillis};

    use super::*;
    use crate::testkit::{character, group, test_db, ws, JITA, OTHER_WS, WS};
    use crate::{InventoryError, InventoryStore, SnapshotCommit};

    const T: UnixMillis = UnixMillis(5_000);
    const STRUCTURE: u64 = 1_030_000_000_001;

    async fn store() -> (crate::testkit::TestDb, InventoryStore) {
        let t = test_db().await;
        let s = InventoryStore::new(t.db.clone());
        (t, s)
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn writes_that_lose_the_race_with_workspace_deletion_are_refused_and_leave_nothing() {
        let (t, s) = store().await;
        // The request passed its session check, then the account was deleted.
        crate::testkit::delete_workspace_row(&t.db, WS).await;
        assert_eq!(
            s.add_manual(&ws(WS), "web", JITA, TypeId::new(34), 1, T)
                .await
                .unwrap_err(),
            InventoryError::NotFound
        );
        assert_eq!(
            s.set_alias(&ws(WS), JITA, "Home", T).await.unwrap_err(),
            InventoryError::NotFound
        );
        assert_eq!(
            s.set_floor(&ws(WS), TypeId::new(34), 5, T)
                .await
                .unwrap_err(),
            InventoryError::NotFound
        );
        assert!(s.list_manual(&ws(WS)).await.unwrap().is_empty());
        assert!(s.aliases(&ws(WS)).await.unwrap().is_empty());
        assert!(s.floors(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_entry_records_author_and_time() {
        let (_t, s) = store().await;
        let e = s
            .add_manual(&ws(WS), "web", JITA, TypeId::new(34), 250, T)
            .await
            .unwrap();
        assert_eq!(
            (e.author.as_str(), e.created_at, e.updated_at, e.version),
            ("web", T, T, 1)
        );
        let listed = s.list_manual(&ws(WS)).await.unwrap();
        assert_eq!(listed, vec![e]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn update_bumps_version_and_keeps_author_of_the_change() {
        let (_t, s) = store().await;
        let e = s
            .add_manual(&ws(WS), "web", JITA, TypeId::new(34), 250, T)
            .await
            .unwrap();
        let later = UnixMillis(9_000);
        let u = s
            .update_manual(&ws(WS), &e.stock_id, 100, e.version, "discord", later)
            .await
            .unwrap();
        assert_eq!(
            (u.quantity, u.version, u.created_at, u.updated_at),
            (100, 2, T, later)
        );
        assert_eq!(u.author, "discord");
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn stale_version_is_rejected_and_changes_nothing() {
        let (_t, s) = store().await;
        let e = s
            .add_manual(&ws(WS), "web", JITA, TypeId::new(34), 250, T)
            .await
            .unwrap();
        s.update_manual(&ws(WS), &e.stock_id, 100, 1, "web", T)
            .await
            .unwrap();
        let err = s
            .update_manual(&ws(WS), &e.stock_id, 999, 1, "web", T)
            .await
            .unwrap_err();
        assert_eq!(err, InventoryError::Conflict);
        assert_eq!(s.list_manual(&ws(WS)).await.unwrap()[0].quantity, 100);
        // The same guard protects delete.
        assert_eq!(
            s.delete_manual(&ws(WS), &e.stock_id, 1).await.unwrap_err(),
            InventoryError::Conflict
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn adding_the_same_group_twice_conflicts() {
        let (_t, s) = store().await;
        s.add_manual(&ws(WS), "web", JITA, TypeId::new(34), 1, T)
            .await
            .unwrap();
        assert_eq!(
            s.add_manual(&ws(WS), "web", JITA, TypeId::new(34), 2, T)
                .await
                .unwrap_err(),
            InventoryError::Conflict
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn other_workspace_is_not_found() {
        let (_t, s) = store().await;
        let e = s
            .add_manual(&ws(WS), "web", JITA, TypeId::new(34), 250, T)
            .await
            .unwrap();
        assert!(s.list_manual(&ws(OTHER_WS)).await.unwrap().is_empty());
        assert_eq!(
            s.update_manual(&ws(OTHER_WS), &e.stock_id, 1, 1, "web", T)
                .await
                .unwrap_err(),
            InventoryError::NotFound
        );
        assert_eq!(
            s.delete_manual(&ws(OTHER_WS), &e.stock_id, 1)
                .await
                .unwrap_err(),
            InventoryError::NotFound
        );
        assert_eq!(s.list_manual(&ws(WS)).await.unwrap()[0].quantity, 250);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn quantity_and_location_bounds() {
        let (_t, s) = store().await;
        for (loc, qty) in [(JITA, 0), (JITA, MAX_QUANTITY + 1), (0, 5)] {
            let err = s
                .add_manual(&ws(WS), "web", loc, TypeId::new(34), qty, T)
                .await
                .unwrap_err();
            assert!(matches!(err, InventoryError::Invalid(_)), "{loc} {qty}");
        }
        assert!(s
            .add_manual(&ws(WS), "web", JITA, TypeId::new(34), MAX_QUANTITY, T)
            .await
            .is_ok());
        let err = s
            .add_manual(&ws(WS), "", JITA, TypeId::new(35), 1, T)
            .await
            .unwrap_err();
        assert!(matches!(err, InventoryError::Invalid(_)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_never_changes_synced_groups_and_survives_purge() {
        let (_t, s) = store().await;
        s.commit_snapshot(&SnapshotCommit {
            workspace: ws(WS),
            character: character(),
            observed_at: None,
            now: T,
            skipped_invalid: 0,
            groups: vec![group(JITA, 34, 100)],
        })
        .await
        .unwrap();
        s.add_manual(&ws(WS), "web", JITA, TypeId::new(34), 40, T)
            .await
            .unwrap();
        let synced = s.current_groups(&ws(WS), character()).await.unwrap();
        assert_eq!(synced[0].eligible, 100);
        s.purge_character(&ws(WS), character()).await.unwrap();
        assert_eq!(s.list_manual(&ws(WS)).await.unwrap()[0].quantity, 40);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn alias_on_unresolved_location_survives_resync() {
        let (_t, s) = store().await;
        s.set_alias(&ws(WS), STRUCTURE, "  Home keepstar ", T)
            .await
            .unwrap();
        for at in [1_000, 2_000] {
            s.commit_snapshot(&SnapshotCommit {
                workspace: ws(WS),
                character: character(),
                observed_at: None,
                now: UnixMillis(at),
                skipped_invalid: 0,
                groups: vec![group(STRUCTURE, 34, 3)],
            })
            .await
            .unwrap();
        }
        let aliases = s.aliases(&ws(WS)).await.unwrap();
        assert_eq!(
            aliases,
            vec![Alias {
                location_id: STRUCTURE,
                alias: "Home keepstar".into(),
                updated_at: T
            }]
        );
        assert!(s.aliases(&ws(OTHER_WS)).await.unwrap().is_empty());
        s.clear_alias(&ws(WS), STRUCTURE).await.unwrap();
        s.clear_alias(&ws(WS), STRUCTURE).await.unwrap();
        assert!(s.aliases(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn alias_rules() {
        let (_t, s) = store().await;
        for bad in ["", "   ", &"x".repeat(81), "tab\there", "line\nbreak"] {
            assert!(
                matches!(
                    s.set_alias(&ws(WS), STRUCTURE, bad, T).await,
                    Err(InventoryError::Invalid(_))
                ),
                "{bad:?}"
            );
        }
        s.set_alias(&ws(WS), STRUCTURE, "A", T).await.unwrap();
        s.set_alias(&ws(WS), STRUCTURE, "B", UnixMillis(6_000))
            .await
            .unwrap();
        let a = s.aliases(&ws(WS)).await.unwrap();
        assert_eq!((a.len(), a[0].alias.as_str()), (1, "B"));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn floor_set_replace_zero_clears() {
        let (_t, s) = store().await;
        s.set_floor(&ws(WS), TypeId::new(34), 500, T).await.unwrap();
        s.set_floor(&ws(WS), TypeId::new(34), 600, T).await.unwrap();
        assert_eq!(
            s.floors(&ws(WS)).await.unwrap(),
            vec![Floor {
                type_id: TypeId::new(34),
                quantity: 600,
                updated_at: T
            }]
        );
        assert!(s.floors(&ws(OTHER_WS)).await.unwrap().is_empty());
        s.set_floor(&ws(WS), TypeId::new(34), 0, T).await.unwrap();
        assert!(s.floors(&ws(WS)).await.unwrap().is_empty());
        assert!(matches!(
            s.set_floor(&ws(WS), TypeId::new(34), MAX_QUANTITY + 1, T)
                .await,
            Err(InventoryError::Invalid(_))
        ));
    }
}
