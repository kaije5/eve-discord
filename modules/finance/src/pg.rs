//! PostgreSQL persistence for finance. Every query filters on the workspace; another workspace's
//! id answers "not found". Wallet rows are deduplicated by (workspace, character, source record).
//! Nothing here logs wallet data.

use kernel::{EveCharacterId, UnixMillis, WorkspaceId};
use platform_storage::Database;
use sqlx::postgres::PgRow;
use sqlx::{PgConnection, Row};

use crate::{
    Category, CommitReport, FinanceError, JournalKind, JournalRow, Lot, NewLot, NewSale,
    NewTransfer, Origin, Sale, Snapshot, SourceInfo, Transfer, TransferKind, WalletCommit,
};

/// Most records of one kind a workspace may hold. Bounds what one account can store.
pub const MAX_RECORDS: i64 = 5_000;
/// A manual record and a wallet row are the same event when they are at most a day apart.
const ADOPT_WINDOW_MS: i64 = 86_400_000;
const IMPORT_LIMIT: &str = "the wallet import would pass the record limit; nothing was imported";
const IMPORTED: &str = "imported records cannot be deleted; disconnect the wallet instead";

#[derive(Clone, Copy)]
enum Side {
    Purchase,
    Sale,
}

/// How many wallet trades could be the manual record `owner`/`at` describes: the ones in this
/// read plus the ones already stored (adopted or not). An adoption needs exactly one, which is
/// the transaction being committed; two identical trades never pick a winner.
async fn twins(
    tx: &mut PgConnection,
    side: Side,
    w: &str,
    c: &WalletCommit,
    t: &crate::WalletTransaction,
    owner: Option<i64>,
    at: i64,
) -> Result<usize, FinanceError> {
    let character = to_db(c.character)?;
    let quantity = int(t.quantity, "quantity")?;
    let stored: Vec<(i64, i64)> = match side {
        Side::Purchase => {
            sqlx::query_as(
                "SELECT character_id, source_ref FROM finance_lots
                 WHERE workspace_id = $1 AND origin = 'wallet' AND type_id = $2 AND quantity = $3
                   AND unit_cost = $4 AND ($5::BIGINT IS NULL OR character_id = $5)
                   AND abs(acquired_at - $6) <= $7",
            )
            .bind(w)
            .bind(i64::from(t.type_id))
            .bind(quantity)
            .bind(t.unit_price)
            .bind(owner)
            .bind(at)
            .bind(ADOPT_WINDOW_MS)
            .fetch_all(&mut *tx)
            .await?
        }
        Side::Sale => {
            sqlx::query_as(
                "SELECT character_id, source_ref FROM finance_sales
                 WHERE workspace_id = $1 AND origin = 'wallet' AND type_id = $2 AND quantity = $3
                   AND unit_price = $4 AND ($5::BIGINT IS NULL OR character_id = $5)
                   AND abs(sold_at - $6) <= $7",
            )
            .bind(w)
            .bind(i64::from(t.type_id))
            .bind(quantity)
            .bind(t.unit_price)
            .bind(owner)
            .bind(at)
            .bind(ADOPT_WINDOW_MS)
            .fetch_all(&mut *tx)
            .await?
        }
    };
    let mut seen: std::collections::HashSet<(i64, i64)> = stored.into_iter().collect();
    for other in &c.transactions {
        let same = other.is_buy == t.is_buy
            && other.type_id == t.type_id
            && other.quantity == t.quantity
            && other.unit_price == t.unit_price
            && (other.date.as_i64() - at).abs() <= ADOPT_WINDOW_MS
            && owner.is_none_or(|o| o == character);
        if same {
            seen.insert((character, int(other.transaction_id, "transaction id")?));
        }
    }
    Ok(seen.len())
}

fn int(value: u64, what: &'static str) -> Result<i64, FinanceError> {
    i64::try_from(value).map_err(|_| FinanceError::Range(what))
}

fn uint(value: i64, what: &'static str) -> Result<u64, FinanceError> {
    u64::try_from(value).map_err(|_| FinanceError::Range(what))
}

fn opt_int(value: Option<u64>, what: &'static str) -> Result<Option<i64>, FinanceError> {
    value.map(|v| int(v, what)).transpose()
}

fn opt_uint(value: Option<i64>, what: &'static str) -> Result<Option<u64>, FinanceError> {
    value.map(|v| uint(v, what)).transpose()
}

fn type_id(value: i64) -> Result<u32, FinanceError> {
    u32::try_from(value).map_err(|_| FinanceError::Range("type id"))
}

fn character_id(value: i64) -> Result<EveCharacterId, FinanceError> {
    EveCharacterId::from_db(value).map_err(|_| FinanceError::Range("character id"))
}

fn to_db(c: EveCharacterId) -> Result<i64, FinanceError> {
    c.to_db().map_err(|_| FinanceError::Range("character id"))
}

fn parse<T>(text: &str, f: fn(&str) -> Option<T>, what: &'static str) -> Result<T, FinanceError> {
    f(text).ok_or(FinanceError::Range(what))
}

fn new_id() -> String {
    uuid::Uuid::new_v4().simple().to_string()
}

async fn lock_workspace(conn: &mut PgConnection, workspace: &str) -> Result<bool, FinanceError> {
    let found: Option<i64> = sqlx::query_scalar(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(workspace)
    .fetch_optional(&mut *conn)
    .await?;
    Ok(found.is_some())
}

fn lot_from(row: &PgRow) -> Result<Lot, FinanceError> {
    let origin: String = row.try_get("origin")?;
    let adopted: i64 = row.try_get("adopted")?;
    let character: Option<i64> = row.try_get("character_id")?;
    let category: String = row.try_get("category")?;
    Ok(Lot {
        id: row.try_get("lot_id")?,
        origin: parse(&origin, Origin::parse, "origin")?,
        adopted: adopted == 1,
        character: character.map(character_id).transpose()?,
        source_ref: opt_uint(row.try_get("source_ref")?, "source ref")?,
        type_id: type_id(row.try_get("type_id")?)?,
        quantity: uint(row.try_get("quantity")?, "quantity")?,
        unit_cost: row.try_get("unit_cost")?,
        fees: row.try_get("fees")?,
        location_id: opt_uint(row.try_get("location_id")?, "location id")?,
        acquired_at: UnixMillis(row.try_get("acquired_at")?),
        category: parse(&category, Category::parse, "category")?,
        note: row.try_get("note")?,
        version: uint(row.try_get("version")?, "version")?,
        author: row.try_get("author")?,
    })
}

fn sale_from(row: &PgRow) -> Result<Sale, FinanceError> {
    let origin: String = row.try_get("origin")?;
    let adopted: i64 = row.try_get("adopted")?;
    let character: Option<i64> = row.try_get("character_id")?;
    let category: String = row.try_get("category")?;
    let fees_at: Option<i64> = row.try_get("fees_at")?;
    Ok(Sale {
        id: row.try_get("sale_id")?,
        origin: parse(&origin, Origin::parse, "origin")?,
        adopted: adopted == 1,
        character: character.map(character_id).transpose()?,
        source_ref: opt_uint(row.try_get("source_ref")?, "source ref")?,
        journal_ref: opt_uint(row.try_get("journal_ref")?, "journal ref")?,
        type_id: type_id(row.try_get("type_id")?)?,
        quantity: uint(row.try_get("quantity")?, "quantity")?,
        unit_price: row.try_get("unit_price")?,
        fees_manual: row.try_get("fees_manual")?,
        fees_author: row.try_get("fees_author")?,
        fees_at: fees_at.map(UnixMillis),
        location_id: opt_uint(row.try_get("location_id")?, "location id")?,
        sold_at: UnixMillis(row.try_get("sold_at")?),
        category: parse(&category, Category::parse, "category")?,
        note: row.try_get("note")?,
        version: uint(row.try_get("version")?, "version")?,
        author: row.try_get("author")?,
    })
}

fn transfer_from(row: &PgRow) -> Result<Transfer, FinanceError> {
    let kind: String = row.try_get("kind")?;
    let type_raw: Option<i64> = row.try_get("type_id")?;
    Ok(Transfer {
        id: row.try_get("transfer_id")?,
        kind: parse(&kind, TransferKind::parse, "kind")?,
        from_character: character_id(row.try_get("from_character")?)?,
        to_character: character_id(row.try_get("to_character")?)?,
        type_id: type_raw.map(type_id).transpose()?,
        quantity: opt_uint(row.try_get("quantity")?, "quantity")?,
        amount: row.try_get("amount")?,
        moved_at: UnixMillis(row.try_get("moved_at")?),
        note: row.try_get("note")?,
        author: row.try_get("author")?,
    })
}

fn journal_from(row: &PgRow) -> Result<JournalRow, FinanceError> {
    let kind: String = row.try_get("ref_type")?;
    Ok(JournalRow {
        character: character_id(row.try_get("character_id")?)?,
        journal_id: uint(row.try_get("journal_id")?, "journal id")?,
        kind: parse(&kind, JournalKind::parse, "journal kind")?,
        amount: row.try_get("amount")?,
        context_id: opt_uint(row.try_get("context_id")?, "context id")?,
        context_id_type: row.try_get("context_id_type")?,
        entry_at: UnixMillis(row.try_get("entry_at")?),
    })
}

fn source_from(row: &PgRow) -> Result<SourceInfo, FinanceError> {
    let observed: Option<i64> = row.try_get("observed_at")?;
    let invalid: i64 = row.try_get("skipped_invalid")?;
    let other: i64 = row.try_get("skipped_other")?;
    Ok(SourceInfo {
        character: character_id(row.try_get("character_id")?)?,
        committed_at: UnixMillis(row.try_get("committed_at")?),
        observed_at: observed.map(UnixMillis),
        skipped_invalid: u32::try_from(invalid).unwrap_or(u32::MAX),
        skipped_other: u32::try_from(other).unwrap_or(u32::MAX),
    })
}

#[derive(Clone)]
pub struct PgFinanceStore {
    db: Database,
}

impl PgFinanceStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    /// Records a purchase the pilot reports. Returns the new id.
    pub async fn add_lot(&self, lot: &NewLot) -> Result<String, FinanceError> {
        let w = lot.workspace.as_str();
        let id = new_id();
        let mut tx = self.db.begin().await?;
        if !lock_workspace(&mut tx, w).await? {
            return Err(FinanceError::NotFound);
        }
        let held: i64 =
            sqlx::query_scalar("SELECT count(*) FROM finance_lots WHERE workspace_id = $1")
                .bind(w)
                .fetch_one(&mut *tx)
                .await?;
        if held >= MAX_RECORDS {
            return Err(FinanceError::Invalid("too many purchases are recorded"));
        }
        sqlx::query(
            "INSERT INTO finance_lots (lot_id, workspace_id, origin, character_id, type_id, quantity,
                 unit_cost, fees, location_id, acquired_at, category, note, version, author,
                 created_at, updated_at)
             VALUES ($1, $2, 'manual', $3, $4, $5, $6, $7, $8, $9, $10, $11, 1, $12, $13, $13)",
        )
        .bind(&id)
        .bind(w)
        .bind(lot.character.map(to_db).transpose()?)
        .bind(i64::from(lot.type_id))
        .bind(int(lot.quantity, "quantity")?)
        .bind(lot.unit_cost)
        .bind(lot.fees)
        .bind(opt_int(lot.location_id, "location id")?)
        .bind(lot.acquired_at.as_i64())
        .bind(lot.category.as_str())
        .bind(&lot.note)
        .bind(&lot.author)
        .bind(lot.now.as_i64())
        .execute(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(id)
    }

    /// Records a sale the pilot reports. Returns the new id.
    pub async fn add_sale(&self, sale: &NewSale) -> Result<String, FinanceError> {
        let w = sale.workspace.as_str();
        let id = new_id();
        let mut tx = self.db.begin().await?;
        if !lock_workspace(&mut tx, w).await? {
            return Err(FinanceError::NotFound);
        }
        let held: i64 =
            sqlx::query_scalar("SELECT count(*) FROM finance_sales WHERE workspace_id = $1")
                .bind(w)
                .fetch_one(&mut *tx)
                .await?;
        if held >= MAX_RECORDS {
            return Err(FinanceError::Invalid("too many sales are recorded"));
        }
        let fees_at = sale.fees.map(|_| sale.now.as_i64());
        let fees_author = sale.fees.map(|_| sale.author.as_str());
        sqlx::query(
            "INSERT INTO finance_sales (sale_id, workspace_id, origin, character_id, type_id, quantity,
                 unit_price, fees_manual, fees_author, fees_at, location_id, sold_at, category, note,
                 version, author, created_at, updated_at)
             VALUES ($1, $2, 'manual', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 1, $14, $15, $15)",
        )
        .bind(&id)
        .bind(w)
        .bind(sale.character.map(to_db).transpose()?)
        .bind(i64::from(sale.type_id))
        .bind(int(sale.quantity, "quantity")?)
        .bind(sale.unit_price)
        .bind(sale.fees)
        .bind(fees_author)
        .bind(fees_at)
        .bind(opt_int(sale.location_id, "location id")?)
        .bind(sale.sold_at.as_i64())
        .bind(sale.category.as_str())
        .bind(&sale.note)
        .bind(&sale.author)
        .bind(sale.now.as_i64())
        .execute(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(id)
    }

    /// Records a move between the pilot's own characters.
    pub async fn add_transfer(&self, t: &NewTransfer) -> Result<String, FinanceError> {
        let w = t.workspace.as_str();
        let id = new_id();
        let mut tx = self.db.begin().await?;
        if !lock_workspace(&mut tx, w).await? {
            return Err(FinanceError::NotFound);
        }
        let held: i64 =
            sqlx::query_scalar("SELECT count(*) FROM finance_transfers WHERE workspace_id = $1")
                .bind(w)
                .fetch_one(&mut *tx)
                .await?;
        if held >= MAX_RECORDS {
            return Err(FinanceError::Invalid("too many transfers are recorded"));
        }
        sqlx::query(
            "INSERT INTO finance_transfers (transfer_id, workspace_id, kind, from_character,
                 to_character, type_id, quantity, amount, moved_at, note, author, created_at)
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)",
        )
        .bind(&id)
        .bind(w)
        .bind(t.kind.as_str())
        .bind(to_db(t.from_character)?)
        .bind(to_db(t.to_character)?)
        .bind(t.type_id.map(i64::from))
        .bind(opt_int(t.quantity, "quantity")?)
        .bind(t.amount)
        .bind(t.moved_at.as_i64())
        .bind(&t.note)
        .bind(&t.author)
        .bind(t.now.as_i64())
        .execute(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(id)
    }

    /// Publishes one complete wallet read. Idempotent: a row already stored is counted as a
    /// duplicate and never stored again. A manual record that exactly one wallet row matches is
    /// adopted instead of doubled.
    pub async fn commit_wallet(&self, c: &WalletCommit) -> Result<CommitReport, FinanceError> {
        let w = c.workspace.as_str();
        let character = to_db(c.character)?;
        let now = c.now.as_i64();
        let mut report = CommitReport::default();
        let mut tx = self.db.begin().await?;
        // A sync that finishes after the workspace was deleted finds nothing to write into.
        if !lock_workspace(&mut tx, w).await? {
            return Err(FinanceError::NotFound);
        }
        let mut lots_held: i64 =
            sqlx::query_scalar("SELECT count(*) FROM finance_lots WHERE workspace_id = $1")
                .bind(w)
                .fetch_one(&mut *tx)
                .await?;
        let mut sales_held: i64 =
            sqlx::query_scalar("SELECT count(*) FROM finance_sales WHERE workspace_id = $1")
                .bind(w)
                .fetch_one(&mut *tx)
                .await?;
        for row in &c.journal {
            let inserted = sqlx::query(
                "INSERT INTO finance_journal (workspace_id, character_id, journal_id, ref_type, amount,
                     context_id, context_id_type, entry_at, first_seen_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
                 ON CONFLICT (workspace_id, character_id, journal_id) DO NOTHING",
            )
            .bind(w)
            .bind(character)
            .bind(int(row.journal_id, "journal id")?)
            .bind(row.kind.as_str())
            .bind(row.amount)
            .bind(opt_int(row.context_id, "context id")?)
            .bind(row.context_id_type.as_deref())
            .bind(row.date.as_i64())
            .bind(now)
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if inserted == 1 {
                report.journal_new += 1;
            } else {
                report.duplicates += 1;
            }
        }
        for t in &c.transactions {
            let source_ref = int(t.transaction_id, "transaction id")?;
            let journal_ref = int(t.journal_ref_id, "journal ref")?;
            let quantity = int(t.quantity, "quantity")?;
            let location = int(t.location_id, "location id")?;
            if t.is_buy {
                let known: Option<i64> = sqlx::query_scalar(
                    "SELECT 1::BIGINT FROM finance_lots
                     WHERE workspace_id = $1 AND character_id = $2 AND source_ref = $3",
                )
                .bind(w)
                .bind(character)
                .bind(source_ref)
                .fetch_optional(&mut *tx)
                .await?;
                if known.is_some() {
                    report.duplicates += 1;
                    continue;
                }
                let candidates: Vec<(String, Option<i64>, i64)> = sqlx::query_as(
                    "SELECT lot_id, character_id, acquired_at FROM finance_lots
                     WHERE workspace_id = $1 AND origin = 'manual' AND type_id = $2 AND quantity = $3
                       AND unit_cost = $4 AND (character_id IS NULL OR character_id = $5)
                       AND abs(acquired_at - $6) <= $7
                     FOR UPDATE",
                )
                .bind(w)
                .bind(i64::from(t.type_id))
                .bind(quantity)
                .bind(t.unit_price)
                .bind(character)
                .bind(t.date.as_i64())
                .bind(ADOPT_WINDOW_MS)
                .fetch_all(&mut *tx)
                .await?;
                let only = match candidates.as_slice() {
                    [(id, owner, at)]
                        if twins(&mut tx, Side::Purchase, w, c, t, *owner, *at).await? == 1 =>
                    {
                        Some(id.clone())
                    }
                    _ => None,
                };
                if let Some(only) = &only {
                    sqlx::query(
                        "UPDATE finance_lots
                         SET origin = 'wallet', adopted = 1, character_id = $1, source_ref = $2,
                             journal_ref = $3, location_id = $4, acquired_at = $5,
                             version = version + 1, updated_at = $6
                         WHERE workspace_id = $7 AND lot_id = $8",
                    )
                    .bind(character)
                    .bind(source_ref)
                    .bind(journal_ref)
                    .bind(location)
                    .bind(t.date.as_i64())
                    .bind(now)
                    .bind(w)
                    .bind(only)
                    .execute(&mut *tx)
                    .await?;
                    report.adopted += 1;
                } else {
                    if lots_held >= MAX_RECORDS {
                        return Err(FinanceError::Invalid(IMPORT_LIMIT));
                    }
                    lots_held += 1;
                    sqlx::query(
                        "INSERT INTO finance_lots (lot_id, workspace_id, origin, character_id, source_ref,
                             journal_ref, type_id, quantity, unit_cost, fees, location_id, acquired_at,
                             version, author, created_at, updated_at)
                         VALUES ($1, $2, 'wallet', $3, $4, $5, $6, $7, $8, 0, $9, $10, 1, 'wallet', $11, $11)",
                    )
                    .bind(new_id())
                    .bind(w)
                    .bind(character)
                    .bind(source_ref)
                    .bind(journal_ref)
                    .bind(i64::from(t.type_id))
                    .bind(quantity)
                    .bind(t.unit_price)
                    .bind(location)
                    .bind(t.date.as_i64())
                    .bind(now)
                    .execute(&mut *tx)
                    .await?;
                    report.lots_new += 1;
                }
            } else {
                let known: Option<i64> = sqlx::query_scalar(
                    "SELECT 1::BIGINT FROM finance_sales
                     WHERE workspace_id = $1 AND character_id = $2 AND source_ref = $3",
                )
                .bind(w)
                .bind(character)
                .bind(source_ref)
                .fetch_optional(&mut *tx)
                .await?;
                if known.is_some() {
                    report.duplicates += 1;
                    continue;
                }
                let candidates: Vec<(String, Option<i64>, i64)> = sqlx::query_as(
                    "SELECT sale_id, character_id, sold_at FROM finance_sales
                     WHERE workspace_id = $1 AND origin = 'manual' AND type_id = $2 AND quantity = $3
                       AND unit_price = $4 AND (character_id IS NULL OR character_id = $5)
                       AND abs(sold_at - $6) <= $7
                     FOR UPDATE",
                )
                .bind(w)
                .bind(i64::from(t.type_id))
                .bind(quantity)
                .bind(t.unit_price)
                .bind(character)
                .bind(t.date.as_i64())
                .bind(ADOPT_WINDOW_MS)
                .fetch_all(&mut *tx)
                .await?;
                let only = match candidates.as_slice() {
                    [(id, owner, at)]
                        if twins(&mut tx, Side::Sale, w, c, t, *owner, *at).await? == 1 =>
                    {
                        Some(id.clone())
                    }
                    _ => None,
                };
                if let Some(only) = &only {
                    sqlx::query(
                        "UPDATE finance_sales
                         SET origin = 'wallet', adopted = 1, character_id = $1, source_ref = $2,
                             journal_ref = $3, location_id = $4, sold_at = $5,
                             version = version + 1, updated_at = $6
                         WHERE workspace_id = $7 AND sale_id = $8",
                    )
                    .bind(character)
                    .bind(source_ref)
                    .bind(journal_ref)
                    .bind(location)
                    .bind(t.date.as_i64())
                    .bind(now)
                    .bind(w)
                    .bind(only)
                    .execute(&mut *tx)
                    .await?;
                    report.adopted += 1;
                } else {
                    if sales_held >= MAX_RECORDS {
                        return Err(FinanceError::Invalid(IMPORT_LIMIT));
                    }
                    sales_held += 1;
                    sqlx::query(
                        "INSERT INTO finance_sales (sale_id, workspace_id, origin, character_id, source_ref,
                             journal_ref, type_id, quantity, unit_price, location_id, sold_at,
                             version, author, created_at, updated_at)
                         VALUES ($1, $2, 'wallet', $3, $4, $5, $6, $7, $8, $9, $10, 1, 'wallet', $11, $11)",
                    )
                    .bind(new_id())
                    .bind(w)
                    .bind(character)
                    .bind(source_ref)
                    .bind(journal_ref)
                    .bind(i64::from(t.type_id))
                    .bind(quantity)
                    .bind(t.unit_price)
                    .bind(location)
                    .bind(t.date.as_i64())
                    .bind(now)
                    .execute(&mut *tx)
                    .await?;
                    report.sales_new += 1;
                }
            }
        }
        sqlx::query(
            "INSERT INTO finance_sources (workspace_id, character_id, committed_at, observed_at,
                 skipped_invalid, skipped_other)
             VALUES ($1, $2, $3, $4, $5, $6)
             ON CONFLICT (workspace_id, character_id) DO UPDATE
             SET committed_at = EXCLUDED.committed_at, observed_at = EXCLUDED.observed_at,
                 skipped_invalid = EXCLUDED.skipped_invalid, skipped_other = EXCLUDED.skipped_other",
        )
        .bind(w)
        .bind(character)
        .bind(now)
        .bind(c.observed_at.map(UnixMillis::as_i64))
        .bind(i64::from(c.skipped_invalid))
        .bind(i64::from(c.skipped_other))
        .execute(&mut *tx)
        .await?;
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(report)
    }

    /// Everything the workspace holds. Recomputed on every read, so a read that straddles a
    /// commit is corrected by the next one.
    pub async fn snapshot(&self, w: &WorkspaceId) -> Result<Snapshot, FinanceError> {
        let mut conn = self.db.pool().acquire().await?;
        let lots = sqlx::query(
            "SELECT lot_id, origin, adopted, character_id, source_ref, type_id, quantity, unit_cost,
                    fees, location_id, acquired_at, category, note, version, author
             FROM finance_lots WHERE workspace_id = $1 ORDER BY acquired_at, lot_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?
        .iter()
        .map(lot_from)
        .collect::<Result<_, _>>()?;
        let sales = sqlx::query(
            "SELECT sale_id, origin, adopted, character_id, source_ref, journal_ref, type_id, quantity,
                    unit_price, fees_manual, fees_author, fees_at, location_id, sold_at, category, note,
                    version, author
             FROM finance_sales WHERE workspace_id = $1 ORDER BY sold_at, sale_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?
        .iter()
        .map(sale_from)
        .collect::<Result<_, _>>()?;
        let journal = sqlx::query(
            "SELECT character_id, journal_id, ref_type, amount, context_id, context_id_type, entry_at
             FROM finance_journal WHERE workspace_id = $1 ORDER BY entry_at, journal_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?
        .iter()
        .map(journal_from)
        .collect::<Result<_, _>>()?;
        let transfers = sqlx::query(
            "SELECT transfer_id, kind, from_character, to_character, type_id, quantity, amount,
                    moved_at, note, author
             FROM finance_transfers WHERE workspace_id = $1 ORDER BY moved_at, transfer_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?
        .iter()
        .map(transfer_from)
        .collect::<Result<_, _>>()?;
        let sources = sqlx::query(
            "SELECT character_id, committed_at, observed_at, skipped_invalid, skipped_other
             FROM finance_sources WHERE workspace_id = $1 ORDER BY character_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await?
        .iter()
        .map(source_from)
        .collect::<Result<_, _>>()?;
        Ok(Snapshot {
            lots,
            sales,
            journal,
            transfers,
            sources,
        })
    }

    pub async fn classify_lot(
        &self,
        w: &WorkspaceId,
        id: &str,
        category: Category,
        expected_version: u64,
        now: UnixMillis,
    ) -> Result<(), FinanceError> {
        let changed = sqlx::query(
            "UPDATE finance_lots SET category = $1, version = version + 1, updated_at = $2
             WHERE workspace_id = $3 AND lot_id = $4 AND version = $5",
        )
        .bind(category.as_str())
        .bind(now.as_i64())
        .bind(w.as_str())
        .bind(id)
        .bind(int(expected_version, "version")?)
        .execute(self.db.pool())
        .await?
        .rows_affected();
        if changed == 1 {
            return Ok(());
        }
        let exists: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM finance_lots WHERE workspace_id = $1 AND lot_id = $2",
        )
        .bind(w.as_str())
        .bind(id)
        .fetch_optional(self.db.pool())
        .await?;
        Err(if exists.is_some() {
            FinanceError::Conflict
        } else {
            FinanceError::NotFound
        })
    }

    pub async fn classify_sale(
        &self,
        w: &WorkspaceId,
        id: &str,
        category: Category,
        expected_version: u64,
        now: UnixMillis,
    ) -> Result<(), FinanceError> {
        let changed = sqlx::query(
            "UPDATE finance_sales SET category = $1, version = version + 1, updated_at = $2
             WHERE workspace_id = $3 AND sale_id = $4 AND version = $5",
        )
        .bind(category.as_str())
        .bind(now.as_i64())
        .bind(w.as_str())
        .bind(id)
        .bind(int(expected_version, "version")?)
        .execute(self.db.pool())
        .await?
        .rows_affected();
        if changed == 1 {
            return Ok(());
        }
        Err(self.sale_missing_or_changed(w, id).await?)
    }

    async fn sale_missing_or_changed(
        &self,
        w: &WorkspaceId,
        id: &str,
    ) -> Result<FinanceError, FinanceError> {
        let exists: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM finance_sales WHERE workspace_id = $1 AND sale_id = $2",
        )
        .bind(w.as_str())
        .bind(id)
        .fetch_optional(self.db.pool())
        .await?;
        Ok(if exists.is_some() {
            FinanceError::Conflict
        } else {
            FinanceError::NotFound
        })
    }

    /// The pilot's own fee figure for a sale. Kept beside, never over, journal fees.
    pub async fn set_sale_fees(
        &self,
        w: &WorkspaceId,
        id: &str,
        fees: i64,
        expected_version: u64,
        author: &str,
        now: UnixMillis,
    ) -> Result<(), FinanceError> {
        let changed = sqlx::query(
            "UPDATE finance_sales
             SET fees_manual = $1, fees_author = $2, fees_at = $3, version = version + 1, updated_at = $3
             WHERE workspace_id = $4 AND sale_id = $5 AND version = $6",
        )
        .bind(fees)
        .bind(author)
        .bind(now.as_i64())
        .bind(w.as_str())
        .bind(id)
        .bind(int(expected_version, "version")?)
        .execute(self.db.pool())
        .await?
        .rows_affected();
        if changed == 1 {
            return Ok(());
        }
        Err(self.sale_missing_or_changed(w, id).await?)
    }

    pub async fn delete_lot(&self, w: &WorkspaceId, id: &str) -> Result<(), FinanceError> {
        let removed = sqlx::query(
            "DELETE FROM finance_lots WHERE workspace_id = $1 AND lot_id = $2 AND origin = 'manual'",
        )
        .bind(w.as_str())
        .bind(id)
        .execute(self.db.pool())
        .await?
        .rows_affected();
        if removed == 1 {
            return Ok(());
        }
        let exists: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM finance_lots WHERE workspace_id = $1 AND lot_id = $2",
        )
        .bind(w.as_str())
        .bind(id)
        .fetch_optional(self.db.pool())
        .await?;
        Err(if exists.is_some() {
            FinanceError::Invalid(IMPORTED)
        } else {
            FinanceError::NotFound
        })
    }

    pub async fn delete_sale(&self, w: &WorkspaceId, id: &str) -> Result<(), FinanceError> {
        let removed = sqlx::query(
            "DELETE FROM finance_sales WHERE workspace_id = $1 AND sale_id = $2 AND origin = 'manual'",
        )
        .bind(w.as_str())
        .bind(id)
        .execute(self.db.pool())
        .await?
        .rows_affected();
        if removed == 1 {
            return Ok(());
        }
        Err(match self.sale_missing_or_changed(w, id).await? {
            FinanceError::Conflict => FinanceError::Invalid(IMPORTED),
            other => other,
        })
    }

    pub async fn delete_transfer(&self, w: &WorkspaceId, id: &str) -> Result<(), FinanceError> {
        let removed = sqlx::query(
            "DELETE FROM finance_transfers WHERE workspace_id = $1 AND transfer_id = $2",
        )
        .bind(w.as_str())
        .bind(id)
        .execute(self.db.pool())
        .await?
        .rows_affected();
        if removed == 1 {
            Ok(())
        } else {
            Err(FinanceError::NotFound)
        }
    }

    /// Revoked consent or a removed character: imported rows go. A manual record the wallet had
    /// adopted becomes manual again with its classification, so the pilot's work is not lost.
    pub async fn purge_character(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<u64, FinanceError> {
        let character = to_db(character)?;
        let mut tx = self.db.begin().await?;
        lock_workspace(&mut tx, w.as_str()).await?;
        let mut removed = 0;
        removed += sqlx::query(
            "DELETE FROM finance_lots
             WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 0",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        removed += sqlx::query(
            "DELETE FROM finance_sales
             WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 0",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        sqlx::query(
            "UPDATE finance_lots
             SET origin = 'manual', adopted = 0, character_id = NULL, source_ref = NULL,
                 journal_ref = NULL, version = version + 1
             WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 1",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?;
        sqlx::query(
            "UPDATE finance_sales
             SET origin = 'manual', adopted = 0, character_id = NULL, source_ref = NULL,
                 journal_ref = NULL, version = version + 1
             WHERE workspace_id = $1 AND character_id = $2 AND origin = 'wallet' AND adopted = 1",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?;
        removed += sqlx::query(
            "DELETE FROM finance_journal WHERE workspace_id = $1 AND character_id = $2",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        removed += sqlx::query(
            "DELETE FROM finance_sources WHERE workspace_id = $1 AND character_id = $2",
        )
        .bind(w.as_str())
        .bind(character)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(removed)
    }

    /// Account deletion (ADR 0025): everything the workspace owns.
    pub async fn erase_workspace(&self, w: &WorkspaceId) -> Result<u64, FinanceError> {
        let mut tx = self.db.begin().await?;
        lock_workspace(&mut tx, w.as_str()).await?;
        let mut removed = 0;
        removed += sqlx::query("DELETE FROM finance_lots WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        removed += sqlx::query("DELETE FROM finance_sales WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        removed += sqlx::query("DELETE FROM finance_journal WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        removed += sqlx::query("DELETE FROM finance_transfers WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        removed += sqlx::query("DELETE FROM finance_sources WHERE workspace_id = $1")
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(removed)
    }
}
