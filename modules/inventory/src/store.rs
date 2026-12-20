//! PostgreSQL persistence for inventory. Every query filters on the workspace. Ids and quantities are
//! converted with checked conversions. Nothing here logs stock.

use kernel::{EveCharacterId, TypeId, UnixMillis, WorkspaceId};
use platform_storage::{retry_transaction, Database, StorageError};
use sqlx::postgres::PgRow;
use sqlx::PgConnection;
use sqlx::Row;

use crate::{InventoryError, RootKind, StockGroup};

fn int(value: u64, what: &'static str) -> Result<i64, InventoryError> {
    i64::try_from(value).map_err(|_| InventoryError::Range(what))
}

fn uint(value: i64, what: &'static str) -> Result<u64, InventoryError> {
    u64::try_from(value).map_err(|_| InventoryError::Range(what))
}

fn root_kind_str(kind: RootKind) -> &'static str {
    match kind {
        RootKind::Station => "station",
        RootKind::SolarSystem => "solar_system",
        RootKind::Other => "other",
        RootKind::Missing => "missing",
    }
}

fn root_kind_parse(text: &str) -> Result<RootKind, InventoryError> {
    match text {
        "station" => Ok(RootKind::Station),
        "solar_system" => Ok(RootKind::SolarSystem),
        "other" => Ok(RootKind::Other),
        "missing" => Ok(RootKind::Missing),
        _ => Err(InventoryError::Range("root kind")),
    }
}

/// What `commit_snapshot` stores: the groups of one complete asset sync.
#[derive(Debug, Clone)]
pub struct SnapshotCommit {
    pub workspace: WorkspaceId,
    pub character: EveCharacterId,
    pub observed_at: Option<UnixMillis>,
    pub now: UnixMillis,
    pub skipped_invalid: u32,
    pub groups: Vec<StockGroup>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SnapshotMeta {
    pub observed_at: Option<UnixMillis>,
    pub committed_at: UnixMillis,
    pub skipped_invalid: u32,
}

/// Every character's snapshots of a workspace, for the overview.
#[derive(Debug, Clone, Default)]
pub struct AllGroups {
    pub current: Vec<(EveCharacterId, StockGroup)>,
    pub previous: Vec<(EveCharacterId, StockGroup)>,
    /// One entry per character with a current snapshot: its meta and whether a previous
    /// snapshot exists to compare with.
    pub snapshots: Vec<(EveCharacterId, SnapshotMeta, bool)>,
}

#[derive(Clone)]
pub struct InventoryStore {
    db: Database,
}

impl InventoryStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    pub(crate) fn db(&self) -> &Database {
        &self.db
    }

    pub(crate) fn pool(&self) -> &sqlx::PgPool {
        self.db.pool()
    }

    /// Publishes a complete snapshot in one transaction: the old current one becomes the previous
    /// one, the one before it is deleted. Any failure rolls everything back. The workspace row is
    /// locked first, so a sync and a reservation never interleave their reads and writes.
    pub async fn commit_snapshot(&self, commit: &SnapshotCommit) -> Result<(), InventoryError> {
        let c = commit
            .character
            .to_db()
            .map_err(|_| InventoryError::Range("character id"))?;
        let mut rows = Vec::with_capacity(commit.groups.len());
        for g in &commit.groups {
            rows.push((
                int(g.root_location_id, "location id")?,
                root_kind_str(g.root_kind),
                i64::from(g.type_id.get()),
                [
                    int(g.eligible, "quantity")?,
                    int(g.assembled, "quantity")?,
                    int(g.fitted, "quantity")?,
                    int(g.hold, "quantity")?,
                    int(g.non_transferable, "quantity")?,
                    int(g.unresolved, "quantity")?,
                ],
            ));
        }
        let w = commit.workspace.as_str();
        // Nothing outside the database happens inside the closure, so a deadlock or lock timeout
        // may run the whole transaction again.
        let committed = retry_transaction(&self.db, RETRIES, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(false);
            }
            sqlx::query(
                "DELETE FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2 AND is_current = 0",
            )
            .bind(w)
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "UPDATE inventory_snapshots SET is_current = 0 WHERE workspace_id = $1 AND character_id = $2 AND is_current = 1",
            )
            .bind(w)
            .bind(c)
            .execute(&mut *tx)
            .await?;
            let snapshot_id: i64 = sqlx::query_scalar(
                "INSERT INTO inventory_snapshots
                     (workspace_id, character_id, observed_at, committed_at, skipped_invalid, is_current)
                 VALUES ($1, $2, $3, $4, $5, 1) RETURNING snapshot_id",
            )
            .bind(w)
            .bind(c)
            .bind(commit.observed_at.map(UnixMillis::as_i64))
            .bind(commit.now.as_i64())
            .bind(i64::from(commit.skipped_invalid))
            .fetch_one(&mut *tx)
            .await?;
            for (location, kind, type_id, q) in &rows {
                sqlx::query(
                    "INSERT INTO inventory_groups
                         (snapshot_id, root_location_id, root_kind, type_id, eligible, assembled,
                          fitted, hold, non_transferable, unresolved)
                     VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
                )
                .bind(snapshot_id)
                .bind(location)
                .bind(kind)
                .bind(type_id)
                .bind(q[0])
                .bind(q[1])
                .bind(q[2])
                .bind(q[3])
                .bind(q[4])
                .bind(q[5])
                .execute(&mut *tx)
                .await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(true)
        })
        .await?;
        if committed {
            Ok(())
        } else {
            // The workspace was deleted while the sync ran.
            Err(InventoryError::NotFound)
        }
    }

    async fn groups(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        current: bool,
    ) -> Result<Vec<StockGroup>, InventoryError> {
        let c = character
            .to_db()
            .map_err(|_| InventoryError::Range("character id"))?;
        let rows = sqlx::query(
            "SELECT g.root_location_id, g.root_kind, g.type_id, g.eligible, g.assembled, g.fitted,
                    g.hold, g.non_transferable, g.unresolved
             FROM inventory_groups g
             JOIN inventory_snapshots s ON s.snapshot_id = g.snapshot_id
             WHERE s.workspace_id = $1 AND s.character_id = $2 AND s.is_current = $3
             ORDER BY g.root_location_id, g.root_kind, g.type_id",
        )
        .bind(w.as_str())
        .bind(c)
        .bind(i64::from(current))
        .fetch_all(self.db.pool())
        .await?;
        rows.iter().map(group_from_row).collect()
    }

    /// The current and previous groups and snapshot metas of every character of the workspace.
    pub async fn all_groups(&self, w: &WorkspaceId) -> Result<AllGroups, InventoryError> {
        let mut tx = read_tx(&self.db).await?;
        Self::all_groups_in(&mut tx, w).await
    }

    /// [`Self::all_groups`] on a connection the caller holds, so several reads can share one
    /// read transaction.
    pub(crate) async fn all_groups_in(
        conn: &mut PgConnection,
        w: &WorkspaceId,
    ) -> Result<AllGroups, InventoryError> {
        let character_of = |r: &PgRow| -> Result<EveCharacterId, InventoryError> {
            EveCharacterId::from_db(r.try_get("character_id")?)
                .map_err(|_| InventoryError::Range("character id"))
        };
        let rows = sqlx::query(
            "SELECT s.character_id, s.is_current, g.root_location_id, g.root_kind, g.type_id,
                    g.eligible, g.assembled, g.fitted, g.hold, g.non_transferable, g.unresolved
             FROM inventory_groups g
             JOIN inventory_snapshots s ON s.snapshot_id = g.snapshot_id
             WHERE s.workspace_id = $1
             ORDER BY s.character_id, g.root_location_id, g.root_kind, g.type_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?;
        let mut all = AllGroups::default();
        for r in &rows {
            let entry = (character_of(r)?, group_from_row(r)?);
            let current: i64 = r.try_get("is_current")?;
            if current == 1 {
                all.current.push(entry);
            } else {
                all.previous.push(entry);
            }
        }
        let metas = sqlx::query(
            "SELECT character_id, observed_at, committed_at, skipped_invalid, is_current
             FROM inventory_snapshots WHERE workspace_id = $1 ORDER BY character_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?;
        let has_previous: std::collections::BTreeSet<EveCharacterId> = metas
            .iter()
            .filter(|r| r.try_get::<i64, _>("is_current").ok() == Some(0))
            .map(character_of)
            .collect::<Result<_, _>>()?;
        for r in metas
            .iter()
            .filter(|r| r.try_get::<i64, _>("is_current").ok() == Some(1))
        {
            let character = character_of(r)?;
            let observed: Option<i64> = r.try_get("observed_at")?;
            let skipped: i64 = r.try_get("skipped_invalid")?;
            all.snapshots.push((
                character,
                SnapshotMeta {
                    observed_at: observed.map(UnixMillis),
                    committed_at: UnixMillis(r.try_get("committed_at")?),
                    skipped_invalid: u32::try_from(skipped)
                        .map_err(|_| InventoryError::Range("skipped"))?,
                },
                has_previous.contains(&character),
            ));
        }
        Ok(all)
    }

    /// The groups of the latest complete snapshot; empty when there is none.
    pub async fn current_groups(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Vec<StockGroup>, InventoryError> {
        self.groups(w, character, true).await
    }

    /// The groups of the complete snapshot before the latest one.
    pub async fn previous_groups(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Vec<StockGroup>, InventoryError> {
        self.groups(w, character, false).await
    }

    pub async fn current_meta(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Option<SnapshotMeta>, InventoryError> {
        let c = character
            .to_db()
            .map_err(|_| InventoryError::Range("character id"))?;
        let row = sqlx::query(
            "SELECT observed_at, committed_at, skipped_invalid FROM inventory_snapshots
             WHERE workspace_id = $1 AND character_id = $2 AND is_current = 1",
        )
        .bind(w.as_str())
        .bind(c)
        .fetch_optional(self.db.pool())
        .await?;
        row.map(|r| {
            let observed: Option<i64> = r.try_get("observed_at")?;
            let skipped: i64 = r.try_get("skipped_invalid")?;
            Ok(SnapshotMeta {
                observed_at: observed.map(UnixMillis),
                committed_at: UnixMillis(r.try_get("committed_at")?),
                skipped_invalid: u32::try_from(skipped)
                    .map_err(|_| InventoryError::Range("skipped"))?,
            })
        })
        .transpose()
    }

    /// Deletes every snapshot of one character. Idempotent; returns the snapshots removed.
    pub async fn purge_character(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<u64, InventoryError> {
        let c = character
            .to_db()
            .map_err(|_| InventoryError::Range("character id"))?;
        let done = sqlx::query(
            "DELETE FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2",
        )
        .bind(w.as_str())
        .bind(c)
        .execute(self.db.pool())
        .await?;
        Ok(done.rows_affected())
    }

    /// Deletes a character's snapshots and its reservations in one transaction. Idempotent.
    pub async fn purge_character_with_reservations(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<(), InventoryError> {
        let c = character
            .to_db()
            .map_err(|_| InventoryError::Range("character id"))?;
        retry_transaction(&self.db, RETRIES, || async {
            let mut tx = self.db.begin().await?;
            lock_workspace(&mut tx, w.as_str()).await?;
            sqlx::query(
                "DELETE FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "DELETE FROM inventory_reservations
                 WHERE workspace_id = $1 AND source_character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(())
        })
        .await?;
        Ok(())
    }

    /// Deletes everything the workspace has here. Idempotent; returns the rows removed.
    pub async fn erase_workspace(&self, w: &WorkspaceId) -> Result<u64, InventoryError> {
        let removed = retry_transaction(&self.db, RETRIES, || async {
            let mut tx = self.db.begin().await?;
            lock_workspace(&mut tx, w.as_str()).await?;
            let mut removed = 0;
            for sql in [
                "DELETE FROM inventory_snapshots WHERE workspace_id = $1",
                "DELETE FROM inventory_manual_stock WHERE workspace_id = $1",
                "DELETE FROM inventory_aliases WHERE workspace_id = $1",
                "DELETE FROM inventory_floors WHERE workspace_id = $1",
                "DELETE FROM inventory_reservations WHERE workspace_id = $1",
            ] {
                removed += sqlx::query(sql)
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(removed)
        })
        .await?;
        Ok(removed)
    }
}

/// Runs a whole transaction up to this many times when PostgreSQL rolls it back for a deadlock,
/// serialization failure or lock timeout.
pub(crate) const RETRIES: u32 = 4;

/// Starts a read-only transaction that sees one database state for all its statements, so stock,
/// holds and floors read together cannot disagree because a write landed in between.
pub(crate) async fn read_tx(db: &Database) -> Result<platform_storage::Tx<'static>, StorageError> {
    let mut tx = db.begin().await?;
    sqlx::query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
        .execute(&mut *tx)
        .await?;
    Ok(tx)
}

/// Locks the workspace row, the stable owner of everything a workspace holds here (ADR 0033).
/// Take it before reading stock that a write will depend on: transactions that lock the same
/// workspace run one after the other, so the second sees what the first committed. The lock is
/// `FOR NO KEY UPDATE`, so inserting child rows (their foreign keys) does not wait on it, while
/// deleting the workspace does. Returns `false` when the workspace is gone.
pub(crate) async fn lock_workspace(
    conn: &mut PgConnection,
    workspace: &str,
) -> Result<bool, StorageError> {
    let found: Option<i64> = sqlx::query_scalar(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(workspace)
    .fetch_optional(&mut *conn)
    .await?;
    Ok(found.is_some())
}

fn group_from_row(r: &PgRow) -> Result<StockGroup, InventoryError> {
    let kind: String = r.try_get("root_kind")?;
    let type_id: i64 = r.try_get("type_id")?;
    Ok(StockGroup {
        root_location_id: uint(r.try_get("root_location_id")?, "location id")?,
        root_kind: root_kind_parse(&kind)?,
        type_id: TypeId::new(u32::try_from(type_id).map_err(|_| InventoryError::Range("type id"))?),
        eligible: uint(r.try_get("eligible")?, "quantity")?,
        assembled: uint(r.try_get("assembled")?, "quantity")?,
        fitted: uint(r.try_get("fitted")?, "quantity")?,
        hold: uint(r.try_get("hold")?, "quantity")?,
        non_transferable: uint(r.try_get("non_transferable")?, "quantity")?,
        unresolved: uint(r.try_get("unresolved")?, "quantity")?,
    })
}

#[cfg(test)]
mod tests {
    use kernel::UnixMillis;

    use super::*;
    use crate::testkit::{character, group, test_db, ws, JITA, OTHER_WS, WS};

    fn commit(groups: Vec<StockGroup>, at: i64) -> SnapshotCommit {
        SnapshotCommit {
            workspace: ws(WS),
            character: character(),
            observed_at: Some(UnixMillis(at - 10)),
            now: UnixMillis(at),
            skipped_invalid: 0,
            groups,
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn commit_replaces_snapshot_atomically() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        store
            .commit_snapshot(&commit(vec![group(JITA, 34, 100)], 1_000))
            .await
            .unwrap();
        store
            .commit_snapshot(&commit(
                vec![group(JITA, 34, 80), group(JITA, 35, 5)],
                2_000,
            ))
            .await
            .unwrap();
        let current = store.current_groups(&ws(WS), character()).await.unwrap();
        assert_eq!(current.len(), 2);
        assert_eq!(current[0].eligible, 80);
        let meta = store
            .current_meta(&ws(WS), character())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(meta.committed_at, UnixMillis(2_000));
        assert_eq!(meta.observed_at, Some(UnixMillis(1_990)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn failed_commit_leaves_previous_snapshot() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        store
            .commit_snapshot(&commit(vec![group(JITA, 34, 100)], 1_000))
            .await
            .unwrap();
        // The same group twice breaks the primary key after the new snapshot was started.
        let broken = commit(vec![group(JITA, 34, 1), group(JITA, 34, 2)], 2_000);
        assert!(store.commit_snapshot(&broken).await.is_err());
        let current = store.current_groups(&ws(WS), character()).await.unwrap();
        assert_eq!(current.len(), 1);
        assert_eq!(current[0].eligible, 100);
        assert!(store
            .previous_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn previous_groups_kept_for_diff_and_older_ones_dropped() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        for (qty, at) in [(1, 1_000), (2, 2_000), (3, 3_000)] {
            store
                .commit_snapshot(&commit(vec![group(JITA, 34, qty)], at))
                .await
                .unwrap();
        }
        let current = store.current_groups(&ws(WS), character()).await.unwrap();
        let previous = store.previous_groups(&ws(WS), character()).await.unwrap();
        assert_eq!((current[0].eligible, previous[0].eligible), (3, 2));
        let snapshots: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM inventory_snapshots")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(snapshots, 2);
        let groups: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM inventory_groups")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(groups, 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn other_workspace_sees_nothing_and_is_untouched() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        store
            .commit_snapshot(&commit(vec![group(JITA, 34, 100)], 1_000))
            .await
            .unwrap();
        assert!(store
            .current_groups(&ws(OTHER_WS), character())
            .await
            .unwrap()
            .is_empty());
        assert_eq!(store.erase_workspace(&ws(OTHER_WS)).await.unwrap(), 0);
        assert_eq!(
            store
                .current_groups(&ws(WS), character())
                .await
                .unwrap()
                .len(),
            1
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn purge_removes_everything_for_the_character_only() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        store
            .commit_snapshot(&commit(vec![group(JITA, 34, 100)], 1_000))
            .await
            .unwrap();
        store
            .commit_snapshot(&commit(vec![group(JITA, 34, 90)], 2_000))
            .await
            .unwrap();
        let mut other = commit(vec![group(JITA, 34, 7)], 1_500);
        other.character = kernel::EveCharacterId::new(42);
        store.commit_snapshot(&other).await.unwrap();
        assert!(store.purge_character(&ws(WS), character()).await.unwrap() > 0);
        assert!(store
            .current_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
        assert!(store
            .previous_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
        let kept = store
            .current_groups(&ws(WS), kernel::EveCharacterId::new(42))
            .await
            .unwrap();
        assert_eq!(kept[0].eligible, 7);
        // Idempotent.
        assert_eq!(
            store.purge_character(&ws(WS), character()).await.unwrap(),
            0
        );
    }
}
