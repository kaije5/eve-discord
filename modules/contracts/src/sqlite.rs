//! PostgreSQL persistence for contracts. Every query filters on the workspace; another workspace's
//! id answers "not found". Ids and quantities are converted with checked conversions. Nothing
//! here logs contract data.

use std::collections::HashMap;

use kernel::{EveCharacterId, TypeId, UnixMillis, WorkspaceId};
use platform_storage::Database;
use sqlx::postgres::PgRow;
use sqlx::{PgConnection, Row};

use crate::{
    deadline, CommitReport, ContractKind, ContractsError, Evidence, EvidenceKind, Imported,
    ItemKind, ItemsState, NewItem, NewManual, Obligation, Origin, PendingReminder, Role, Side,
    SourceInfo, Status, SyncCommit,
};

/// Imported contracts in a closed or settled state are dropped this long after ESI last listed
/// them.
const PRUNE_AFTER_MS: i64 = 60 * 86_400_000;

/// How long a claimed reminder stays reserved for the runner that took it.
const REMINDER_LEASE_MS: i64 = 10 * 60_000;

fn int(value: u64, what: &'static str) -> Result<i64, ContractsError> {
    i64::try_from(value).map_err(|_| ContractsError::Range(what))
}

fn uint(value: i64, what: &'static str) -> Result<u64, ContractsError> {
    u64::try_from(value).map_err(|_| ContractsError::Range(what))
}

fn opt_int(value: Option<u64>, what: &'static str) -> Result<Option<i64>, ContractsError> {
    value.map(|v| int(v, what)).transpose()
}

fn opt_uint(value: Option<i64>, what: &'static str) -> Result<Option<u64>, ContractsError> {
    value.map(|v| uint(v, what)).transpose()
}

fn parse<T>(text: &str, f: fn(&str) -> Option<T>, what: &'static str) -> Result<T, ContractsError> {
    f(text).ok_or(ContractsError::Range(what))
}

fn new_id() -> String {
    uuid::Uuid::new_v4().simple().to_string()
}

fn ms(value: Option<UnixMillis>) -> Option<i64> {
    value.map(UnixMillis::as_i64)
}

fn row_to_obligation(row: &PgRow) -> Result<Obligation, ContractsError> {
    let workspace: String = row.try_get("workspace_id")?;
    let origin: String = row.try_get("origin")?;
    let role: Option<String> = row.try_get("role")?;
    let character: Option<i64> = row.try_get("character_id")?;
    let contract: Option<i64> = row.try_get("contract_id")?;
    let volume: Option<i64> = row.try_get("volume_micro_m3")?;
    let days: Option<i64> = row.try_get("days_to_complete")?;
    let version: i64 = row.try_get("version")?;
    let conflict: i64 = row.try_get("evidence_conflict")?;
    let vanished: i64 = row.try_get("vanished")?;
    let acknowledged: Option<i64> = row.try_get("acknowledged_version")?;
    let at = |name: &str| -> Result<Option<UnixMillis>, ContractsError> {
        Ok(row.try_get::<Option<i64>, _>(name)?.map(UnixMillis))
    };
    Ok(Obligation {
        id: row.try_get("obligation_id")?,
        workspace: workspace
            .parse()
            .map_err(|_| ContractsError::Range("workspace id"))?,
        origin: parse(&origin, Origin::parse, "origin")?,
        character_id: character
            .map(|c| uint(c, "character id").map(EveCharacterId::new))
            .transpose()?,
        contract_id: opt_uint(contract, "contract id")?,
        kind: parse(
            &row.try_get::<String, _>("kind")?,
            ContractKind::parse,
            "kind",
        )?,
        role: role.map(|r| parse(&r, Role::parse, "role")).transpose()?,
        status: parse(
            &row.try_get::<String, _>("status")?,
            Status::parse,
            "status",
        )?,
        title: row.try_get("title")?,
        start_location_id: opt_uint(row.try_get("start_location_id")?, "location id")?,
        end_location_id: opt_uint(row.try_get("end_location_id")?, "location id")?,
        isk_in: row.try_get("isk_in")?,
        isk_out: row.try_get("isk_out")?,
        collateral: row.try_get("collateral")?,
        volume_micro_m3: opt_uint(volume, "volume")?,
        issued_at: at("issued_at")?,
        expires_at: at("expires_at")?,
        accepted_at: at("accepted_at")?,
        completed_at: at("completed_at")?,
        days_to_complete: days
            .map(|d| u32::try_from(d).map_err(|_| ContractsError::Range("days")))
            .transpose()?,
        deadline_at: at("deadline_at")?,
        items_state: parse(
            &row.try_get::<String, _>("items_state")?,
            ItemsState::parse,
            "items state",
        )?,
        items: Vec::new(),
        evidence: Vec::new(),
        evidence_conflict: conflict == 1,
        vanished: vanished == 1,
        version: uint(version, "version")?,
        author: row.try_get("author")?,
        updated_at: UnixMillis(row.try_get("updated_at")?),
        last_seen_at: at("last_seen_at")?,
        acknowledged_version: opt_uint(acknowledged, "version")?,
    })
}

/// The obligation query up to its `WHERE`; a macro so the result stays a literal (sqlx refuses
/// SQL built at run time).
macro_rules! obligation_select {
    ($tail:literal) => {
        concat!(
            "SELECT o.obligation_id, o.workspace_id, o.origin, o.character_id,
     o.contract_id, o.kind, o.role, o.status, o.title, o.start_location_id, o.end_location_id,
     o.isk_in, o.isk_out, o.collateral, o.volume_micro_m3, o.issued_at, o.expires_at,
     o.accepted_at, o.completed_at, o.days_to_complete, o.deadline_at, o.items_state,
     o.evidence_conflict, o.vanished, o.version, o.author, o.updated_at, o.last_seen_at,
     r.acknowledged_version
     FROM contracts_obligations o
     LEFT JOIN contracts_reviews r ON r.obligation_id = o.obligation_id ",
            $tail
        )
    };
}

/// The stored copy of an ESI contract: what decides whether a sighting changed anything.
struct Stored {
    obligation_id: String,
    role: String,
    status: String,
    title: String,
    start_location_id: Option<i64>,
    end_location_id: Option<i64>,
    isk_in: i64,
    isk_out: i64,
    collateral: i64,
    volume: Option<i64>,
    expires_at: Option<i64>,
    accepted_at: Option<i64>,
    completed_at: Option<i64>,
    days_to_complete: Option<i64>,
    deadline_at: Option<i64>,
    items_state: String,
    evidence_conflict: i64,
    vanished: i64,
}

async fn load_stored(
    conn: &mut PgConnection,
    workspace: &str,
    character: i64,
    contract: i64,
) -> Result<Option<Stored>, ContractsError> {
    let row = sqlx::query(
        "SELECT obligation_id, role, status, title, start_location_id, end_location_id, isk_in,
                isk_out, collateral, volume_micro_m3, expires_at, accepted_at, completed_at,
                days_to_complete, deadline_at, items_state, evidence_conflict, vanished
         FROM contracts_obligations
         WHERE workspace_id = $1 AND character_id = $2 AND contract_id = $3",
    )
    .bind(workspace)
    .bind(character)
    .bind(contract)
    .fetch_optional(&mut *conn)
    .await?;
    row.map(|r| {
        Ok(Stored {
            obligation_id: r.try_get("obligation_id")?,
            role: r.try_get("role")?,
            status: r.try_get("status")?,
            title: r.try_get("title")?,
            start_location_id: r.try_get("start_location_id")?,
            end_location_id: r.try_get("end_location_id")?,
            isk_in: r.try_get("isk_in")?,
            isk_out: r.try_get("isk_out")?,
            collateral: r.try_get("collateral")?,
            volume: r.try_get("volume_micro_m3")?,
            expires_at: r.try_get("expires_at")?,
            accepted_at: r.try_get("accepted_at")?,
            completed_at: r.try_get("completed_at")?,
            days_to_complete: r.try_get("days_to_complete")?,
            deadline_at: r.try_get("deadline_at")?,
            items_state: r.try_get("items_state")?,
            evidence_conflict: r.try_get("evidence_conflict")?,
            vanished: r.try_get("vanished")?,
        })
    })
    .transpose()
}

async fn write_items(
    conn: &mut PgConnection,
    obligation_id: &str,
    items: &[NewItem],
) -> Result<(), ContractsError> {
    sqlx::query("DELETE FROM contracts_items WHERE obligation_id = $1")
        .bind(obligation_id)
        .execute(&mut *conn)
        .await?;
    for (line, item) in items.iter().enumerate() {
        sqlx::query(
            "INSERT INTO contracts_items (obligation_id, line, type_id, quantity, side, kind)
             VALUES ($1, $2, $3, $4, $5, $6)",
        )
        .bind(obligation_id)
        .bind(i64::try_from(line).map_err(|_| ContractsError::Range("line"))?)
        .bind(i64::from(item.type_id.get()))
        .bind(int(item.quantity, "quantity")?)
        .bind(item.side.as_str())
        .bind(item.kind.as_str())
        .execute(&mut *conn)
        .await?;
    }
    Ok(())
}

/// Records one piece of evidence. Returns `true` when a stored piece contradicts the sighting.
async fn record_evidence(
    conn: &mut PgConnection,
    obligation_id: &str,
    kind: EvidenceKind,
    actor_id: u64,
    at: UnixMillis,
    now: UnixMillis,
) -> Result<bool, ContractsError> {
    let actor = int(actor_id, "actor id")?;
    let inserted = sqlx::query(
        "INSERT INTO contracts_evidence (obligation_id, kind, actor_id, at, first_seen_at)
         VALUES ($1, $2, $3, $4, $5)
         ON CONFLICT (obligation_id, kind) DO NOTHING",
    )
    .bind(obligation_id)
    .bind(kind.as_str())
    .bind(actor)
    .bind(at.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?
    .rows_affected();
    if inserted == 1 {
        return Ok(false);
    }
    let stored: (i64, i64) = sqlx::query_as(
        "SELECT actor_id, at FROM contracts_evidence WHERE obligation_id = $1 AND kind = $2",
    )
    .bind(obligation_id)
    .bind(kind.as_str())
    .fetch_one(&mut *conn)
    .await?;
    Ok(stored != (actor, at.as_i64()))
}

async fn record_all_evidence(
    conn: &mut PgConnection,
    id: &str,
    c: &Imported,
    now: UnixMillis,
) -> Result<bool, ContractsError> {
    let mut conflict = false;
    if let (Some(at), true) = (c.accepted_at, c.acceptor_id != 0) {
        conflict |=
            record_evidence(conn, id, EvidenceKind::Accepted, c.acceptor_id, at, now).await?;
    }
    if let (Some(at), true) = (c.completed_at, c.acceptor_id != 0) {
        conflict |=
            record_evidence(conn, id, EvidenceKind::Completed, c.acceptor_id, at, now).await?;
    }
    Ok(conflict)
}

fn derived_deadline(c: &Imported) -> Option<UnixMillis> {
    deadline(
        c.kind,
        c.status,
        c.expires_at,
        c.accepted_at,
        c.days_to_complete,
    )
}

async fn insert_imported(
    conn: &mut PgConnection,
    workspace: &str,
    character: i64,
    c: &Imported,
    now: UnixMillis,
) -> Result<(), ContractsError> {
    let id = new_id();
    sqlx::query(
        "INSERT INTO contracts_obligations
         (obligation_id, workspace_id, origin, character_id, contract_id, kind, role, status, title,
          start_location_id, end_location_id, isk_in, isk_out, collateral, volume_micro_m3,
          issued_at, expires_at, accepted_at, completed_at, days_to_complete, deadline_at,
          items_state, version, author, created_at, updated_at, last_seen_at)
         VALUES ($1, $2, 'esi', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, 1, 'esi',
                 $22, $23, $24)",
    )
    .bind(&id)
    .bind(workspace)
    .bind(character)
    .bind(int(c.contract_id, "contract id")?)
    .bind(c.kind.as_str())
    .bind(c.role.as_str())
    .bind(c.status.as_str())
    .bind(&c.title)
    .bind(opt_int(c.start_location_id, "location id")?)
    .bind(opt_int(c.end_location_id, "location id")?)
    .bind(c.isk_in)
    .bind(c.isk_out)
    .bind(c.collateral)
    .bind(opt_int(c.volume_micro_m3, "volume")?)
    .bind(c.issued_at.as_i64())
    .bind(c.expires_at.as_i64())
    .bind(ms(c.accepted_at))
    .bind(ms(c.completed_at))
    .bind(c.days_to_complete.map(i64::from))
    .bind(ms(derived_deadline(c)))
    .bind(c.items_state.as_str())
    .bind(now.as_i64())
    .bind(now.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await?;
    write_items(conn, &id, &c.items).await?;
    if record_all_evidence(conn, &id, c, now).await? {
        sqlx::query(
            "UPDATE contracts_obligations SET evidence_conflict = 1 WHERE obligation_id = $1",
        )
        .bind(&id)
        .execute(&mut *conn)
        .await?;
    }
    Ok(())
}

/// Applies a sighting to the stored copy. Returns whether anything material changed.
async fn update_imported(
    conn: &mut PgConnection,
    stored: &Stored,
    c: &Imported,
    now: UnixMillis,
) -> Result<bool, ContractsError> {
    let conflict = record_all_evidence(conn, &stored.obligation_id, c, now).await?;
    // Items are read once; a later run that did not read them leaves what is known.
    let stored_state = parse(&stored.items_state, ItemsState::parse, "items state")?;
    let items_state = match (stored_state, c.items_state) {
        (ItemsState::Known | ItemsState::Hidden, ItemsState::Pending)
        | (ItemsState::Known, ItemsState::Hidden) => stored_state,
        (_, incoming) => incoming,
    };
    let replace_items = items_state == ItemsState::Known && stored_state != ItemsState::Known;
    let deadline_at = ms(derived_deadline(c));
    let new_conflict = i64::from(stored.evidence_conflict == 1 || conflict);
    let changed = stored.role != c.role.as_str()
        || stored.status != c.status.as_str()
        || stored.title != c.title
        || stored.start_location_id != opt_int(c.start_location_id, "location id")?
        || stored.end_location_id != opt_int(c.end_location_id, "location id")?
        || stored.isk_in != c.isk_in
        || stored.isk_out != c.isk_out
        || stored.collateral != c.collateral
        || stored.volume != opt_int(c.volume_micro_m3, "volume")?
        || stored.expires_at != Some(c.expires_at.as_i64())
        || stored.accepted_at != ms(c.accepted_at)
        || stored.completed_at != ms(c.completed_at)
        || stored.days_to_complete != c.days_to_complete.map(i64::from)
        || stored.deadline_at != deadline_at
        || items_state != stored_state
        || new_conflict != stored.evidence_conflict
        || stored.vanished == 1;
    if !changed {
        sqlx::query("UPDATE contracts_obligations SET last_seen_at = $1 WHERE obligation_id = $2")
            .bind(now.as_i64())
            .bind(&stored.obligation_id)
            .execute(&mut *conn)
            .await?;
        return Ok(false);
    }
    if replace_items {
        write_items(conn, &stored.obligation_id, &c.items).await?;
    }
    sqlx::query(
        "UPDATE contracts_obligations SET role = $1, status = $2, title = $3, start_location_id = $4,
             end_location_id = $5, isk_in = $6, isk_out = $7, collateral = $8, volume_micro_m3 = $9,
             expires_at = $10, accepted_at = $11, completed_at = $12, days_to_complete = $13,
             deadline_at = $14, items_state = $15, evidence_conflict = $16, vanished = 0,
             version = version + 1, updated_at = $17, last_seen_at = $18
         WHERE obligation_id = $19",
    )
    .bind(c.role.as_str())
    .bind(c.status.as_str())
    .bind(&c.title)
    .bind(opt_int(c.start_location_id, "location id")?)
    .bind(opt_int(c.end_location_id, "location id")?)
    .bind(c.isk_in)
    .bind(c.isk_out)
    .bind(c.collateral)
    .bind(opt_int(c.volume_micro_m3, "volume")?)
    .bind(c.expires_at.as_i64())
    .bind(ms(c.accepted_at))
    .bind(ms(c.completed_at))
    .bind(c.days_to_complete.map(i64::from))
    .bind(deadline_at)
    .bind(items_state.as_str())
    .bind(new_conflict)
    .bind(now.as_i64())
    .bind(now.as_i64())
    .bind(&stored.obligation_id)
    .execute(&mut *conn)
    .await?;
    Ok(true)
}

async fn attach_children(
    conn: &mut PgConnection,
    workspace: &str,
    obligations: &mut [Obligation],
) -> Result<(), ContractsError> {
    let items: Vec<(String, i64, i64, String, String)> = sqlx::query_as(
        "SELECT i.obligation_id, i.type_id, i.quantity, i.side, i.kind
         FROM contracts_items i JOIN contracts_obligations o ON o.obligation_id = i.obligation_id
         WHERE o.workspace_id = $1 ORDER BY i.obligation_id COLLATE \"C\", i.line",
    )
    .bind(workspace)
    .fetch_all(&mut *conn)
    .await?;
    let evidence: Vec<(String, String, i64, i64, i64)> = sqlx::query_as(
        "SELECT e.obligation_id, e.kind, e.actor_id, e.at, e.first_seen_at
         FROM contracts_evidence e JOIN contracts_obligations o ON o.obligation_id = e.obligation_id
         WHERE o.workspace_id = $1 ORDER BY e.obligation_id COLLATE \"C\", e.kind COLLATE \"C\"",
    )
    .bind(workspace)
    .fetch_all(&mut *conn)
    .await?;
    let index: HashMap<String, usize> = obligations
        .iter()
        .enumerate()
        .map(|(i, o)| (o.id.clone(), i))
        .collect();
    for (id, type_id, quantity, side, kind) in items {
        let Some(&at) = index.get(&id) else { continue };
        obligations[at].items.push(NewItem {
            type_id: TypeId::new(
                u32::try_from(type_id).map_err(|_| ContractsError::Range("type id"))?,
            ),
            quantity: uint(quantity, "quantity")?,
            side: parse(&side, Side::parse, "side")?,
            kind: parse(&kind, ItemKind::parse, "item kind")?,
        });
    }
    for (id, kind, actor, at, first_seen) in evidence {
        let Some(&slot) = index.get(&id) else {
            continue;
        };
        obligations[slot].evidence.push(Evidence {
            kind: parse(&kind, EvidenceKind::parse, "evidence kind")?,
            actor_id: uint(actor, "actor id")?,
            at: UnixMillis(at),
            first_seen_at: UnixMillis(first_seen),
        });
    }
    Ok(())
}

/// Takes the workspace row so that writers of one workspace run one after the other, whether
/// they sync, add entries or erase. `FOR NO KEY UPDATE` does not block the foreign-key checks of
/// inserts into child tables, but it does block a delete of the workspace, so a workspace erased
/// meanwhile is seen as gone. Returns whether the workspace exists.
async fn lock_workspace(conn: &mut PgConnection, workspace: &str) -> Result<bool, ContractsError> {
    let found: Option<i64> = sqlx::query_scalar(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(workspace)
    .fetch_optional(&mut *conn)
    .await?;
    Ok(found.is_some())
}

#[derive(Clone)]
pub struct SqliteContractsStore {
    db: Database,
}

impl SqliteContractsStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    pub(crate) fn pool(&self) -> &sqlx::PgPool {
        self.db.pool()
    }

    /// A read-only transaction that sees one committed state for all of its statements, so an
    /// obligation is never returned with the items or evidence of a different version.
    pub(crate) async fn snapshot(&self) -> Result<platform_storage::Tx<'static>, ContractsError> {
        let mut tx = self.db.begin().await?;
        sqlx::query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
            .execute(&mut *tx)
            .await?;
        Ok(tx)
    }

    /// Publishes one complete contract list in a single transaction. Replaying the same list
    /// changes no row but the sighting time. Any failure rolls everything back.
    pub async fn commit_sync(&self, commit: &SyncCommit) -> Result<CommitReport, ContractsError> {
        let w = commit.workspace.as_str();
        let character = commit
            .character
            .to_db()
            .map_err(|_| ContractsError::Range("character id"))?;
        let now = commit.now;
        let mut report = CommitReport::default();
        let mut tx = self.db.begin().await?;
        // A second sync of the same character waits here and then finds the rows the first one
        // wrote, so a duplicate sync updates instead of colliding on the unique key.
        if !lock_workspace(&mut tx, w).await? {
            return Err(ContractsError::NotFound);
        }
        for contract in &commit.contracts {
            let contract_id = int(contract.contract_id, "contract id")?;
            match load_stored(&mut tx, w, character, contract_id).await? {
                None => {
                    insert_imported(&mut tx, w, character, contract, now).await?;
                    report.inserted += 1;
                }
                Some(stored) => {
                    if update_imported(&mut tx, &stored, contract, now).await? {
                        report.updated += 1;
                    } else {
                        report.unchanged += 1;
                    }
                }
            }
        }
        // Open contracts ESI no longer lists are flagged, never dropped.
        report.vanished = u32::try_from(
            sqlx::query(
                "UPDATE contracts_obligations
                 SET vanished = 1, version = version + 1, updated_at = $1
                 WHERE workspace_id = $2 AND character_id = $3 AND origin = 'esi' AND vanished = 0
                   AND status IN ('outstanding', 'in_progress') AND last_seen_at < $4",
            )
            .bind(now.as_i64())
            .bind(w)
            .bind(character)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?
            .rows_affected(),
        )
        .unwrap_or(u32::MAX);
        report.pruned = u32::try_from(
            sqlx::query(
                "DELETE FROM contracts_obligations
                 WHERE workspace_id = $1 AND character_id = $2 AND origin = 'esi'
                   AND status IN ('finished', 'closed') AND last_seen_at < $3",
            )
            .bind(w)
            .bind(character)
            .bind(now.as_i64().saturating_sub(PRUNE_AFTER_MS))
            .execute(&mut *tx)
            .await?
            .rows_affected(),
        )
        .unwrap_or(u32::MAX);
        sqlx::query(
            "INSERT INTO contracts_sources
             (workspace_id, character_id, committed_at, observed_at, skipped_invalid, skipped_other)
             VALUES ($1, $2, $3, $4, $5, $6)
             ON CONFLICT (workspace_id, character_id) DO UPDATE SET
                 committed_at = excluded.committed_at, observed_at = excluded.observed_at,
                 skipped_invalid = excluded.skipped_invalid,
                 skipped_other = excluded.skipped_other",
        )
        .bind(w)
        .bind(character)
        .bind(now.as_i64())
        .bind(ms(commit.observed_at))
        .bind(i64::from(commit.skipped_invalid))
        .bind(i64::from(commit.skipped_other))
        .execute(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(report)
    }

    /// The read state of the items of a character's imported exchanges, by contract id.
    pub async fn item_states(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<HashMap<u64, ItemsState>, ContractsError> {
        let character = character
            .to_db()
            .map_err(|_| ContractsError::Range("character id"))?;
        let rows: Vec<(i64, String)> = sqlx::query_as(
            "SELECT contract_id, items_state FROM contracts_obligations
             WHERE workspace_id = $1 AND character_id = $2 AND origin = 'esi'",
        )
        .bind(w.as_str())
        .bind(character)
        .fetch_all(self.pool())
        .await?;
        rows.into_iter()
            .map(|(id, state)| {
                Ok((
                    uint(id, "contract id")?,
                    parse(&state, ItemsState::parse, "items state")?,
                ))
            })
            .collect()
    }

    /// Every obligation of the workspace, soonest deadline first, in one read transaction.
    pub async fn list(&self, w: &WorkspaceId) -> Result<Vec<Obligation>, ContractsError> {
        let mut tx = self.snapshot().await?;
        let rows = sqlx::query(obligation_select!(
            "WHERE o.workspace_id = $1
             ORDER BY o.deadline_at NULLS LAST, o.updated_at DESC, o.obligation_id COLLATE \"C\""
        ))
        .bind(w.as_str())
        .fetch_all(&mut *tx)
        .await?;
        let mut obligations = rows
            .iter()
            .map(row_to_obligation)
            .collect::<Result<Vec<_>, _>>()?;
        attach_children(&mut tx, w.as_str(), &mut obligations).await?;
        Ok(obligations)
    }

    pub async fn get(
        &self,
        w: &WorkspaceId,
        id: &str,
    ) -> Result<Option<Obligation>, ContractsError> {
        let mut tx = self.snapshot().await?;
        let row = sqlx::query(obligation_select!(
            "WHERE o.workspace_id = $1 AND o.obligation_id = $2"
        ))
        .bind(w.as_str())
        .bind(id)
        .fetch_optional(&mut *tx)
        .await?;
        let Some(row) = row else { return Ok(None) };
        let mut one = vec![row_to_obligation(&row)?];
        attach_children(&mut tx, w.as_str(), &mut one).await?;
        Ok(one.pop())
    }

    pub async fn sources(&self, w: &WorkspaceId) -> Result<Vec<SourceInfo>, ContractsError> {
        let rows: Vec<(i64, i64, Option<i64>, i64, i64)> = sqlx::query_as(
            "SELECT character_id, committed_at, observed_at, skipped_invalid, skipped_other
             FROM contracts_sources WHERE workspace_id = $1 ORDER BY character_id",
        )
        .bind(w.as_str())
        .fetch_all(self.pool())
        .await?;
        rows.into_iter()
            .map(|(c, committed, observed, invalid, other)| {
                Ok(SourceInfo {
                    character_id: EveCharacterId::new(uint(c, "character id")?),
                    committed_at: UnixMillis(committed),
                    observed_at: observed.map(UnixMillis),
                    skipped_invalid: u32::try_from(invalid)
                        .map_err(|_| ContractsError::Range("count"))?,
                    skipped_other: u32::try_from(other)
                        .map_err(|_| ContractsError::Range("count"))?,
                })
            })
            .collect()
    }

    /// Includes workspaces whose last obligation was removed but whose holds may need repair.
    pub(crate) async fn workspace_ids(&self) -> Result<Vec<WorkspaceId>, ContractsError> {
        let ids: Vec<String> = sqlx::query_scalar(
            "SELECT workspace_id FROM accounts_workspaces ORDER BY workspace_id",
        )
        .fetch_all(self.pool())
        .await?;
        ids.into_iter()
            .map(|id| {
                id.parse()
                    .map_err(|_| ContractsError::Range("workspace id"))
            })
            .collect()
    }

    /// Adds a manual obligation. Returns its id.
    pub async fn insert_manual(
        &self,
        w: &WorkspaceId,
        manual: &NewManual,
        author: &str,
        now: UnixMillis,
    ) -> Result<String, ContractsError> {
        let id = new_id();
        let items_state = match manual.kind {
            ContractKind::Courier => ItemsState::Sealed,
            ContractKind::ItemExchange if manual.items.is_empty() => ItemsState::None,
            ContractKind::ItemExchange => ItemsState::Known,
        };
        let mut tx = self.db.begin().await?;
        if !lock_workspace(&mut tx, w.as_str()).await? {
            return Err(ContractsError::NotFound);
        }
        let count: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM contracts_obligations
             WHERE workspace_id = $1 AND origin = 'manual'",
        )
        .bind(w.as_str())
        .fetch_one(&mut *tx)
        .await?;
        if uint(count, "count")? >= crate::MAX_MANUAL {
            return Err(ContractsError::Invalid(
                "You have reached the limit of manual entries. Delete some first.",
            ));
        }

        sqlx::query(
            "INSERT INTO contracts_obligations
             (obligation_id, workspace_id, origin, kind, status, title, start_location_id,
              end_location_id, isk_in, isk_out, collateral, volume_micro_m3, expires_at,
              deadline_at, items_state, version, author, created_at, updated_at)
             VALUES ($1, $2, 'manual', $3, 'outstanding', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 1, $14, $15, $16)",
        )
        .bind(&id)
        .bind(w.as_str())
        .bind(manual.kind.as_str())
        .bind(&manual.title)
        .bind(opt_int(manual.start_location_id, "location id")?)
        .bind(opt_int(manual.end_location_id, "location id")?)
        .bind(manual.isk_in)
        .bind(manual.isk_out)
        .bind(manual.collateral)
        .bind(opt_int(manual.volume_micro_m3, "volume")?)
        .bind(ms(manual.expires_at))
        .bind(ms(manual.expires_at))
        .bind(items_state.as_str())
        .bind(author)
        .bind(now.as_i64())
        .bind(now.as_i64())
        .execute(&mut *tx)
        .await?;
        write_items(&mut tx, &id, &manual.items).await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(id)
    }

    /// Settles, cancels or reopens a manual obligation. Guarded by the version the caller saw;
    /// imported obligations cannot be changed here.
    pub async fn set_manual_status(
        &self,
        w: &WorkspaceId,
        id: &str,
        status: Status,
        expected_version: u64,
        now: UnixMillis,
    ) -> Result<(), ContractsError> {
        let open = matches!(status, Status::Outstanding | Status::InProgress);
        let changed = sqlx::query(
            "UPDATE contracts_obligations
             SET status = $1, deadline_at = CASE WHEN $2 THEN expires_at ELSE NULL END,
                 version = version + 1, updated_at = $3
             WHERE workspace_id = $4 AND obligation_id = $5 AND origin = 'manual' AND version = $6",
        )
        .bind(status.as_str())
        .bind(open)
        .bind(now.as_i64())
        .bind(w.as_str())
        .bind(id)
        .bind(int(expected_version, "version")?)
        .execute(self.pool())
        .await?
        .rows_affected();
        self.guard_result(w, id, changed).await
    }

    pub async fn delete_manual(
        &self,
        w: &WorkspaceId,
        id: &str,
        expected_version: u64,
    ) -> Result<(), ContractsError> {
        let changed = sqlx::query(
            "DELETE FROM contracts_obligations
             WHERE workspace_id = $1 AND obligation_id = $2 AND origin = 'manual' AND version = $3",
        )
        .bind(w.as_str())
        .bind(id)
        .bind(int(expected_version, "version")?)
        .execute(self.pool())
        .await?
        .rows_affected();
        self.guard_result(w, id, changed).await
    }

    /// Acknowledges the settled obligation at the version the player saw.
    pub async fn acknowledge(
        &self,
        w: &WorkspaceId,
        id: &str,
        expected_version: u64,
        author: &str,
        now: UnixMillis,
    ) -> Result<(), ContractsError> {
        let version = int(expected_version, "version")?;
        let mut tx = self.db.begin().await?;
        let found: Option<(i64, String)> = sqlx::query_as(
            "SELECT version, status FROM contracts_obligations
             WHERE workspace_id = $1 AND obligation_id = $2 FOR UPDATE",
        )
        .bind(w.as_str())
        .bind(id)
        .fetch_optional(&mut *tx)
        .await?;
        match found {
            None => return Err(ContractsError::NotFound),
            Some((stored, _)) if stored != version => return Err(ContractsError::Conflict),
            Some((_, status)) if status != Status::Finished.as_str() => {
                return Err(ContractsError::Invalid(
                    "only a settled contract needs review",
                ));
            }
            Some(_) => {}
        }
        sqlx::query(
            "INSERT INTO contracts_reviews
             (obligation_id, acknowledged_version, acknowledged_at, author)
             VALUES ($1, $2, $3, $4)
             ON CONFLICT (obligation_id) DO UPDATE SET
                 acknowledged_version = excluded.acknowledged_version,
                 acknowledged_at = excluded.acknowledged_at, author = excluded.author",
        )
        .bind(id)
        .bind(version)
        .bind(now.as_i64())
        .bind(author)
        .execute(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(())
    }

    /// `Ok` when exactly one manual row changed; otherwise tells a stale version from a
    /// missing (or foreign) row.
    async fn guard_result(
        &self,
        w: &WorkspaceId,
        id: &str,
        changed: u64,
    ) -> Result<(), ContractsError> {
        if changed == 1 {
            return Ok(());
        }
        let exists: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM contracts_obligations
             WHERE workspace_id = $1 AND obligation_id = $2 AND origin = 'manual'",
        )
        .bind(w.as_str())
        .bind(id)
        .fetch_optional(self.pool())
        .await?;
        Err(if exists.is_some() {
            ContractsError::Conflict
        } else {
            ContractsError::NotFound
        })
    }

    /// Creates the pending reminders that are due: one per obligation and deadline, for the
    /// tightest threshold the deadline has reached (2 hours, then 24 hours). Repeating the call
    /// creates nothing new. Offers not yet accepted and vanished contracts get none.
    pub async fn enqueue_reminders(&self, now: UnixMillis) -> Result<u64, ContractsError> {
        let mut tx = self.db.begin().await?;
        let created = sqlx::query(
            "INSERT INTO contracts_reminders
             (reminder_id, workspace_id, obligation_id, deadline_at, threshold_secs, state,
              created_at)
             SELECT replace(gen_random_uuid()::text, '-', ''), workspace_id, obligation_id,
                    deadline_at,
                    CASE WHEN deadline_at - $1 <= 7200000 THEN 7200 ELSE 86400 END,
                    'pending', $1
             FROM contracts_obligations
             WHERE status IN ('outstanding', 'in_progress') AND vanished = 0
               AND (role IS NULL OR role <> 'assignee')
               AND deadline_at IS NOT NULL AND deadline_at > $1
               AND deadline_at - $1 <= 86400000
             ON CONFLICT (obligation_id, deadline_at, threshold_secs) DO NOTHING",
        )
        .bind(now.as_i64())
        .execute(&mut *tx)
        .await?
        .rows_affected();
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(created)
    }

    /// Claims up to `limit` pending reminders, oldest first, for the caller to send. A claim is a
    /// lease: while a reminder is pending, `resolved_at` holds the time the lease ends (it is
    /// otherwise empty until the reminder closes), so two runners never take the same reminder
    /// and a runner that dies releases it by timeout. `SKIP LOCKED` lets runners claiming at the
    /// same moment each take different rows.
    pub async fn claim_reminders(
        &self,
        limit: u32,
        now: UnixMillis,
    ) -> Result<Vec<PendingReminder>, ContractsError> {
        type Row = (String, String, i64, i64, String, Option<i64>, String);
        let mut tx = self.db.begin().await?;
        let ids: Vec<String> = sqlx::query_scalar(
            "UPDATE contracts_reminders SET resolved_at = $1 + $2
             WHERE reminder_id IN (
                 SELECT reminder_id FROM contracts_reminders
                 WHERE state = 'pending' AND (resolved_at IS NULL OR resolved_at <= $1)
                 ORDER BY created_at, reminder_id COLLATE \"C\" LIMIT $3
                 FOR UPDATE SKIP LOCKED)
             RETURNING reminder_id",
        )
        .bind(now.as_i64())
        .bind(REMINDER_LEASE_MS)
        .bind(i64::from(limit))
        .fetch_all(&mut *tx)
        .await?;
        let rows: Vec<Row> = sqlx::query_as(
            "SELECT r.reminder_id, r.workspace_id, r.deadline_at, r.threshold_secs, o.title,
                    CASE WHEN o.vanished = 0 AND (o.role IS NULL OR o.role <> 'assignee')
                         THEN o.deadline_at END, o.status
             FROM contracts_reminders r
             JOIN contracts_obligations o ON o.obligation_id = r.obligation_id
             WHERE r.reminder_id = ANY($1)
             ORDER BY r.created_at, r.reminder_id COLLATE \"C\"",
        )
        .bind(&ids)
        .fetch_all(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        rows.into_iter()
            .map(
                |(id, workspace, deadline, threshold, title, current, status)| {
                    Ok(PendingReminder {
                        id,
                        workspace: workspace
                            .parse()
                            .map_err(|_| ContractsError::Range("workspace id"))?,
                        title,
                        deadline_at: UnixMillis(deadline),
                        threshold_secs: u32::try_from(threshold)
                            .map_err(|_| ContractsError::Range("threshold"))?,
                        current_deadline_at: current.map(UnixMillis),
                        status: parse(&status, Status::parse, "status")?,
                    })
                },
            )
            .collect()
    }

    /// Gives a claimed reminder back so that the next run takes it. Closed reminders stay closed.
    pub async fn release_reminder(&self, id: &str) -> Result<(), ContractsError> {
        sqlx::query(
            "UPDATE contracts_reminders SET resolved_at = NULL
             WHERE reminder_id = $1 AND state = 'pending'",
        )
        .bind(id)
        .execute(self.pool())
        .await?;
        Ok(())
    }

    /// Closes a pending reminder as sent or skipped. A reminder already closed stays as it was.
    pub async fn resolve_reminder(
        &self,
        id: &str,
        sent: bool,
        now: UnixMillis,
    ) -> Result<(), ContractsError> {
        sqlx::query(
            "UPDATE contracts_reminders SET state = CASE WHEN $1 THEN 'sent' ELSE 'skipped' END,
                 resolved_at = $2
             WHERE reminder_id = $3 AND state = 'pending'",
        )
        .bind(sent)
        .bind(now.as_i64())
        .bind(id)
        .execute(self.pool())
        .await?;
        Ok(())
    }

    /// Removes a character's imported obligations and its source row. Manual entries stay.
    pub async fn purge_character(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<u64, ContractsError> {
        let character = character
            .to_db()
            .map_err(|_| ContractsError::Range("character id"))?;
        let mut tx = self.db.begin().await?;
        lock_workspace(&mut tx, w.as_str()).await?;
        let removed = sqlx::query(
            "DELETE FROM contracts_obligations
             WHERE workspace_id = $1 AND character_id = $2 AND origin = 'esi'",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        sqlx::query("DELETE FROM contracts_sources WHERE workspace_id = $1 AND character_id = $2")
            .bind(w.as_str())
            .bind(character)
            .execute(&mut *tx)
            .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(removed)
    }

    /// Removes everything the module stores about a workspace. Idempotent; returns the rows
    /// removed from the main tables.
    pub async fn erase_workspace(&self, w: &WorkspaceId) -> Result<u64, ContractsError> {
        let mut tx = self.db.begin().await?;
        lock_workspace(&mut tx, w.as_str()).await?;
        let obligations = sqlx::query("DELETE FROM contracts_obligations WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        let reminders = sqlx::query("DELETE FROM contracts_reminders WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        let sources = sqlx::query("DELETE FROM contracts_sources WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(obligations + reminders + sources)
    }
}
