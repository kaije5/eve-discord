//! Moving rows: typed values, batched inserts, content digests and sequence restoration.
//!
//! Table and column names are interpolated into SQL. They come from the validated models
//! (`model::check_ident`), never from row data, so these are the tool's only dynamic
//! statements. Row values are always bound, and never appear in error messages.

use futures_util::TryStreamExt;
use sha2::{Digest, Sha256};
use sqlx::sqlite::SqliteRow;
use sqlx::{AssertSqlSafe, PgConnection, Row, SqlitePool, TypeInfo, ValueRef};

use crate::model::{quote, PgType, TableModel};
use crate::source::hex;
use crate::{ImportError, SequenceReport, TableReport};

/// PostgreSQL allows 65535 bind parameters per statement.
const MAX_PARAMS: usize = 60_000;
const MAX_ROWS_PER_INSERT: usize = 500;

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum Value {
    Null,
    Int(i64),
    Text(String),
    Blob(Vec<u8>),
}

impl Value {
    fn kind(&self) -> &'static str {
        match self {
            Value::Null => "null",
            Value::Int(_) => "integer",
            Value::Text(_) => "text",
            Value::Blob(_) => "blob",
        }
    }
}

fn select_list(t: &TableModel) -> String {
    t.columns
        .keys()
        .map(|c| quote(c))
        .collect::<Vec<_>>()
        .join(", ")
}

fn sqlite_select(t: &TableModel) -> String {
    let order = t.pk.iter().map(|c| quote(c)).collect::<Vec<_>>().join(", ");
    format!(
        "SELECT {} FROM {} ORDER BY {order}",
        select_list(t),
        quote(&t.name)
    )
}

fn pg_select(t: &TableModel) -> String {
    // Text keys sort bytewise in SQLite; "C" gives PostgreSQL the same order.
    let order =
        t.pk.iter()
            .map(|c| match t.columns[c].ty {
                PgType::Text => format!("{} COLLATE \"C\"", quote(c)),
                _ => quote(c),
            })
            .collect::<Vec<_>>()
            .join(", ");
    format!(
        "SELECT {} FROM {} ORDER BY {order}",
        select_list(t),
        quote(&t.name)
    )
}

fn type_error(table: &str, column: &str, detail: impl Into<String>) -> ImportError {
    ImportError::Type {
        table: table.to_owned(),
        column: column.to_owned(),
        detail: detail.into(),
    }
}

fn read_sqlite_row(t: &TableModel, row: &SqliteRow) -> Result<Vec<Value>, ImportError> {
    let mut out = Vec::with_capacity(t.columns.len());
    for (i, column) in t.columns.keys().enumerate() {
        let raw = row
            .try_get_raw(i)
            .map_err(|_| type_error(&t.name, column, "unreadable value"))?;
        if raw.is_null() {
            out.push(Value::Null);
            continue;
        }
        let kind = raw.type_info().name().to_owned();
        let value = match kind.as_str() {
            "INTEGER" => row.try_get::<i64, _>(i).map(Value::Int),
            "TEXT" => row.try_get::<String, _>(i).map(Value::Text),
            "BLOB" => row.try_get::<Vec<u8>, _>(i).map(Value::Blob),
            other => {
                return Err(type_error(
                    &t.name,
                    column,
                    format!("SQLite stores {other}, which has no PostgreSQL column here"),
                ))
            }
        };
        out.push(value.map_err(|_| type_error(&t.name, column, "undecodable value"))?);
    }
    Ok(out)
}

fn read_pg_row(t: &TableModel, row: &sqlx::postgres::PgRow) -> Result<Vec<Value>, ImportError> {
    let mut out = Vec::with_capacity(t.columns.len());
    for (i, (column, model)) in t.columns.iter().enumerate() {
        let bad = |_| type_error(&t.name, column, "undecodable PostgreSQL value");
        out.push(match model.ty {
            PgType::Int => row
                .try_get::<Option<i64>, _>(i)
                .map_err(bad)?
                .map_or(Value::Null, Value::Int),
            PgType::Text => row
                .try_get::<Option<String>, _>(i)
                .map_err(bad)?
                .map_or(Value::Null, Value::Text),
            PgType::Bytea => row
                .try_get::<Option<Vec<u8>>, _>(i)
                .map_err(bad)?
                .map_or(Value::Null, Value::Blob),
        });
    }
    Ok(out)
}

/// Order-sensitive digest over typed values. Type tags keep `1`, `'1'` and `x'31'` apart.
struct Digester {
    hasher: Sha256,
    rows: u64,
}

impl Digester {
    fn new() -> Self {
        Digester {
            hasher: Sha256::new(),
            rows: 0,
        }
    }

    fn push(&mut self, row: &[Value]) {
        for v in row {
            match v {
                Value::Null => self.hasher.update([0u8]),
                Value::Int(i) => {
                    self.hasher.update([1u8]);
                    self.hasher.update(i.to_be_bytes());
                }
                Value::Text(s) => {
                    self.hasher.update([2u8]);
                    self.hasher.update((s.len() as u64).to_be_bytes());
                    self.hasher.update(s.as_bytes());
                }
                Value::Blob(b) => {
                    self.hasher.update([3u8]);
                    self.hasher.update((b.len() as u64).to_be_bytes());
                    self.hasher.update(b);
                }
            }
        }
        self.hasher.update([0xffu8]);
        self.rows += 1;
    }

    fn finish(self, table: &str) -> TableReport {
        TableReport {
            table: table.to_owned(),
            rows: self.rows,
            digest: hex(&self.hasher.finalize()),
        }
    }
}

pub(crate) async fn sqlite_digest(
    sqlite: &SqlitePool,
    t: &TableModel,
) -> Result<TableReport, ImportError> {
    let mut digest = Digester::new();
    let sql = sqlite_select(t);
    let mut rows = sqlx::query(AssertSqlSafe(sql)).fetch(sqlite);
    while let Some(row) = rows.try_next().await? {
        digest.push(&read_sqlite_row(t, &row)?);
    }
    Ok(digest.finish(&t.name))
}

pub(crate) async fn pg_digest(
    conn: &mut PgConnection,
    t: &TableModel,
) -> Result<TableReport, ImportError> {
    let mut digest = Digester::new();
    let sql = pg_select(t);
    let mut rows = sqlx::query(AssertSqlSafe(sql)).fetch(&mut *conn);
    while let Some(row) = rows.try_next().await? {
        digest.push(&read_pg_row(t, &row)?);
    }
    Ok(digest.finish(&t.name))
}

fn check_value(t: &TableModel, column: &str, ty: PgType, v: &Value) -> Result<(), ImportError> {
    let ok = match (ty, v) {
        (_, Value::Null) => true,
        (PgType::Int, Value::Int(_)) | (PgType::Bytea, Value::Blob(_)) => true,
        // PostgreSQL text cannot hold NUL.
        (PgType::Text, Value::Text(s)) => !s.contains('\0'),
        _ => false,
    };
    if ok {
        Ok(())
    } else {
        Err(type_error(
            &t.name,
            column,
            format!("column is {} but the source holds {}", ty.name(), v.kind()),
        ))
    }
}

async fn flush(
    conn: &mut PgConnection,
    t: &TableModel,
    pending: &mut Vec<Vec<Value>>,
) -> Result<(), ImportError> {
    if pending.is_empty() {
        return Ok(());
    }
    let width = t.columns.len();
    let mut sql = format!(
        "INSERT INTO {} ({}) VALUES ",
        quote(&t.name),
        select_list(t)
    );
    for r in 0..pending.len() {
        if r > 0 {
            sql.push_str(", ");
        }
        sql.push('(');
        for c in 0..width {
            if c > 0 {
                sql.push_str(", ");
            }
            sql.push('$');
            sql.push_str(&(r * width + c + 1).to_string());
        }
        sql.push(')');
    }
    let mut query = sqlx::query(AssertSqlSafe(sql));
    for row in pending.drain(..) {
        for ((_, model), value) in t.columns.iter().zip(row) {
            query = match (model.ty, value) {
                (PgType::Int, Value::Int(v)) => query.bind(Some(v)),
                (PgType::Int, _) => query.bind(None::<i64>),
                (PgType::Text, Value::Text(v)) => query.bind(Some(v)),
                (PgType::Text, _) => query.bind(None::<String>),
                (PgType::Bytea, Value::Blob(v)) => query.bind(Some(v)),
                (PgType::Bytea, _) => query.bind(None::<Vec<u8>>),
            };
        }
    }
    query.execute(&mut *conn).await?;
    Ok(())
}

/// Streams one table from SQLite into PostgreSQL inside the caller's transaction.
pub(crate) async fn load_table(
    sqlite: &SqlitePool,
    conn: &mut PgConnection,
    t: &TableModel,
) -> Result<u64, ImportError> {
    let batch = (MAX_PARAMS / t.columns.len().max(1)).clamp(1, MAX_ROWS_PER_INSERT);
    let mut pending: Vec<Vec<Value>> = Vec::with_capacity(batch);
    let mut total = 0u64;
    let sql = sqlite_select(t);
    let mut rows = sqlx::query(AssertSqlSafe(sql)).fetch(sqlite);
    while let Some(row) = rows.try_next().await? {
        let values = read_sqlite_row(t, &row)?;
        for ((column, model), v) in t.columns.iter().zip(&values) {
            check_value(t, column, model.ty, v)?;
        }
        pending.push(values);
        total += 1;
        if pending.len() >= batch {
            flush(conn, t, &mut pending).await?;
        }
    }
    flush(conn, t, &mut pending).await?;
    Ok(total)
}

/// Highest value SQLite ever allocated: `sqlite_sequence` survives deleting the top row,
/// `MAX` does not.
pub(crate) async fn sqlite_high_water(
    sqlite: &SqlitePool,
    table: &str,
    column: &str,
) -> Result<i64, ImportError> {
    let allocated: Option<i64> =
        sqlx::query_scalar("SELECT seq FROM sqlite_sequence WHERE name = ?")
            .bind(table)
            .fetch_optional(sqlite)
            .await?;
    let sql = format!(
        "SELECT COALESCE(MAX({}), 0) FROM {}",
        quote(column),
        quote(table)
    );
    let max: i64 = sqlx::query_scalar(AssertSqlSafe(sql))
        .fetch_one(sqlite)
        .await?;
    Ok(allocated.unwrap_or(0).max(max))
}

/// Makes the next identity value exceed the SQLite high-water mark. With no history the
/// sequence stays uncalled so the first value is 1.
pub(crate) async fn restore_sequence(
    conn: &mut PgConnection,
    table: &str,
    column: &str,
    high_water: i64,
) -> Result<SequenceReport, ImportError> {
    sqlx::query_scalar::<_, i64>("SELECT setval(pg_get_serial_sequence($1, $2), $3, $4)")
        .bind(quote(table))
        .bind(column)
        .bind(high_water.max(1))
        .bind(high_water > 0)
        .fetch_one(&mut *conn)
        .await?;
    Ok(SequenceReport {
        table: table.to_owned(),
        column: column.to_owned(),
        high_water,
    })
}

/// The last value a PostgreSQL identity sequence handed out, 0 when never used.
pub(crate) async fn pg_sequence_position(
    conn: &mut PgConnection,
    table: &str,
    column: &str,
) -> Result<i64, ImportError> {
    let position: Option<i64> = sqlx::query_scalar(
        "SELECT s.last_value FROM pg_sequences s
          WHERE s.schemaname = current_schema()
            AND (s.schemaname || '.' || s.sequencename) =
                regexp_replace(pg_get_serial_sequence($1, $2), '\"', '', 'g')",
    )
    .bind(quote(table))
    .bind(column)
    .fetch_optional(&mut *conn)
    .await?
    .flatten();
    Ok(position.unwrap_or(0))
}
