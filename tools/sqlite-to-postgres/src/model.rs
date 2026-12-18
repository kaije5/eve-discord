//! Structural model of both databases and the parity check between them.
//!
//! The importer moves data by column name using these models, so the check that they agree
//! is a precondition of loading, not an afterthought. It covers tables, column types and
//! nullability, primary keys, foreign keys with their delete actions, unique constraints,
//! named indexes (including partial ones), identity columns and triggers. CHECK constraints
//! and trigger bodies are exercised by `scripts/check-postgres-schema.sh` instead.

use std::collections::{BTreeMap, BTreeSet};

use sqlx::{PgConnection, Row, SqlitePool};

use crate::ImportError;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum PgType {
    Int,
    Text,
    Bytea,
}

impl PgType {
    pub(crate) fn name(self) -> &'static str {
        match self {
            PgType::Int => "bigint",
            PgType::Text => "text",
            PgType::Bytea => "bytea",
        }
    }
}

#[derive(Debug, Clone)]
pub(crate) struct ColumnModel {
    pub ty: PgType,
    pub not_null: bool,
}

#[derive(Debug, Clone, Default)]
pub(crate) struct TableModel {
    pub name: String,
    /// Sorted by name: the canonical column order for loading and digests.
    pub columns: BTreeMap<String, ColumnModel>,
    pub pk: Vec<String>,
    pub fks: BTreeSet<String>,
    pub parents: BTreeSet<String>,
    pub uniques: BTreeSet<Vec<String>>,
    pub indexes: BTreeMap<String, String>,
}

/// A SQLite foreign key as listed: (parent, ON DELETE, child columns, parent columns or NULL).
type RawFk = (String, String, Vec<String>, Vec<Option<String>>);

#[derive(Debug, Clone, Default)]
pub(crate) struct SchemaModel {
    pub tables: BTreeMap<String, TableModel>,
    pub identity: BTreeSet<(String, String)>,
    pub triggers: BTreeSet<String>,
}

/// Identifiers are interpolated into SQL; both databases are the operator's own, but a
/// surprising name must fail loudly rather than be quoted around.
pub(crate) fn check_ident(name: &str) -> Result<(), ImportError> {
    if !name.is_empty() && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_') {
        Ok(())
    } else {
        Err(ImportError::Schema(
            "unexpected identifier in a table or column name".into(),
        ))
    }
}

pub(crate) fn quote(name: &str) -> String {
    format!("\"{name}\"")
}

fn sqlite_type(table: &str, column: &str, declared: &str) -> Result<PgType, ImportError> {
    match declared.to_ascii_uppercase().as_str() {
        "INTEGER" => Ok(PgType::Int),
        "TEXT" => Ok(PgType::Text),
        "BLOB" => Ok(PgType::Bytea),
        other => Err(ImportError::Schema(format!(
            "unsupported SQLite type {other} in {table}.{column}"
        ))),
    }
}

fn delete_action(code: &str) -> &'static str {
    match code {
        "a" => "NO ACTION",
        "r" => "RESTRICT",
        "c" => "CASCADE",
        "n" => "SET NULL",
        _ => "SET DEFAULT",
    }
}

fn fk_text(from: &[String], parent: &str, to: &[String], on_delete: &str) -> String {
    format!(
        "{} -> {parent}({}) ON DELETE {on_delete}",
        from.join(","),
        to.join(",")
    )
}

/// Reduces a partial-index condition to a dialect-neutral token string: lower case, no
/// whitespace, parentheses or casts, and PostgreSQL's `= ANY (ARRAY[..])` as `IN`.
fn normalize_condition(raw: &str) -> String {
    let mut s = raw.to_ascii_lowercase();
    for cast in ["::text", "::bigint"] {
        s = s.replace(cast, "");
    }
    s.retain(|c| !c.is_whitespace() && c != '(' && c != ')');
    s.replace("=anyarray[", "in").replace(']', "")
}

fn index_text(unique: bool, condition: Option<&str>, cols: &[String]) -> String {
    format!(
        "unique={unique} where={} cols={}",
        condition.map_or_else(String::new, normalize_condition),
        cols.join(",")
    )
}

pub(crate) async fn sqlite_model(pool: &SqlitePool) -> Result<SchemaModel, ImportError> {
    let mut model = SchemaModel::default();
    let mut raw_fks: BTreeMap<String, Vec<RawFk>> = BTreeMap::new();
    let tables = sqlx::query(
        "SELECT name, sql FROM sqlite_master WHERE type = 'table'
           AND name NOT LIKE 'sqlite_%' AND name <> '_sqlx_migrations' ORDER BY name",
    )
    .fetch_all(pool)
    .await?;

    for row in &tables {
        let name: String = row.try_get(0)?;
        let sql: String = row.try_get(1)?;
        check_ident(&name)?;
        let mut t = TableModel {
            name: name.clone(),
            ..TableModel::default()
        };

        let cols = sqlx::query(
            "SELECT name, type, \"notnull\", pk FROM pragma_table_info(?) ORDER BY cid",
        )
        .bind(&name)
        .fetch_all(pool)
        .await?;
        let mut pk: Vec<(i64, String)> = Vec::new();
        for c in cols {
            let cname: String = c.try_get(0)?;
            let declared: String = c.try_get(1)?;
            let not_null: i64 = c.try_get(2)?;
            let pk_pos: i64 = c.try_get(3)?;
            check_ident(&cname)?;
            if pk_pos > 0 {
                pk.push((pk_pos, cname.clone()));
            }
            t.columns.insert(
                cname.clone(),
                ColumnModel {
                    ty: sqlite_type(&name, &cname, &declared)?,
                    // A primary key is implicitly NOT NULL in PostgreSQL.
                    not_null: not_null != 0 || pk_pos > 0,
                },
            );
        }
        pk.sort();
        t.pk = pk.into_iter().map(|(_, c)| c).collect();
        if t.pk.is_empty() {
            return Err(ImportError::Schema(format!("{name} has no primary key")));
        }
        if sql.to_ascii_uppercase().contains("AUTOINCREMENT") {
            if let [only] = t.pk.as_slice() {
                model.identity.insert((name.clone(), only.clone()));
            }
        }

        // Foreign keys: group the per-column rows by constraint id.
        let fks = sqlx::query(
            "SELECT id, seq, \"table\", \"from\", \"to\", on_delete
               FROM pragma_foreign_key_list(?) ORDER BY id, seq",
        )
        .bind(&name)
        .fetch_all(pool)
        .await?;
        let mut grouped: BTreeMap<i64, RawFk> = BTreeMap::new();
        for f in fks {
            let id: i64 = f.try_get(0)?;
            let parent: String = f.try_get(2)?;
            let from: String = f.try_get(3)?;
            let to: Option<String> = f.try_get(4)?;
            let on_delete: String = f.try_get(5)?;
            let entry = grouped
                .entry(id)
                .or_insert((parent, on_delete, Vec::new(), Vec::new()));
            entry.2.push(from);
            entry.3.push(to);
        }
        for (parent, on_delete, from, to) in grouped.into_values() {
            t.parents.insert(parent.clone());
            raw_fks
                .entry(name.clone())
                .or_default()
                .push((parent, on_delete, from, to));
        }

        // Unique constraints and explicit indexes.
        let indexes =
            sqlx::query("SELECT name, \"unique\", origin, partial FROM pragma_index_list(?)")
                .bind(&name)
                .fetch_all(pool)
                .await?;
        for i in indexes {
            let iname: String = i.try_get(0)?;
            let unique: i64 = i.try_get(1)?;
            let origin: String = i.try_get(2)?;
            let partial: i64 = i.try_get(3)?;
            let cols: Vec<String> =
                sqlx::query_scalar("SELECT name FROM pragma_index_info(?) ORDER BY seqno")
                    .bind(&iname)
                    .fetch_all(pool)
                    .await?;
            match origin.as_str() {
                "c" => {
                    let condition = if partial != 0 {
                        let sql: String =
                            sqlx::query_scalar("SELECT sql FROM sqlite_master WHERE name = ?")
                                .bind(&iname)
                                .fetch_one(pool)
                                .await?;
                        let at = sql.to_ascii_uppercase().find(" WHERE ").ok_or_else(|| {
                            ImportError::Schema(format!("cannot read the condition of {iname}"))
                        })?;
                        Some(sql[at + 7..].to_owned())
                    } else {
                        None
                    };
                    t.indexes
                        .insert(iname, index_text(unique != 0, condition.as_deref(), &cols));
                }
                "u" => {
                    t.uniques.insert(cols);
                }
                _ => {}
            }
        }
        model.tables.insert(name, t);
    }

    // Resolve implicit foreign-key targets (`to` NULL) to the parent's primary key.
    let pks: BTreeMap<String, Vec<String>> = model
        .tables
        .iter()
        .map(|(n, t)| (n.clone(), t.pk.clone()))
        .collect();
    for (table, fks) in raw_fks {
        let Some(t) = model.tables.get_mut(&table) else {
            continue;
        };
        for (parent, on_delete, from, to) in fks {
            let target: Vec<String> = if to.iter().all(Option::is_some) {
                to.into_iter().flatten().collect()
            } else {
                pks.get(&parent).cloned().unwrap_or_default()
            };
            t.fks.insert(fk_text(&from, &parent, &target, &on_delete));
        }
    }

    let triggers: Vec<String> =
        sqlx::query_scalar("SELECT name FROM sqlite_master WHERE type = 'trigger'")
            .fetch_all(pool)
            .await?;
    model.triggers = triggers.into_iter().collect();
    Ok(model)
}

pub(crate) async fn pg_model(conn: &mut PgConnection) -> Result<SchemaModel, ImportError> {
    let mut model = SchemaModel::default();
    let tables: Vec<String> = sqlx::query_scalar(
        "SELECT table_name::text FROM information_schema.tables
          WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'
            AND table_name <> '_sqlx_migrations' ORDER BY table_name",
    )
    .fetch_all(&mut *conn)
    .await?;
    for name in tables {
        check_ident(&name)?;
        model.tables.insert(
            name.clone(),
            TableModel {
                name,
                ..TableModel::default()
            },
        );
    }

    let cols = sqlx::query(
        "SELECT table_name::text, column_name::text, data_type::text, is_nullable::text,
                is_identity::text
           FROM information_schema.columns WHERE table_schema = current_schema()",
    )
    .fetch_all(&mut *conn)
    .await?;
    for c in cols {
        let table: String = c.try_get(0)?;
        let Some(t) = model.tables.get_mut(&table) else {
            continue;
        };
        let column: String = c.try_get(1)?;
        let data_type: String = c.try_get(2)?;
        let nullable: String = c.try_get(3)?;
        let identity: String = c.try_get(4)?;
        check_ident(&column)?;
        let ty = match data_type.as_str() {
            "bigint" => PgType::Int,
            "text" => PgType::Text,
            "bytea" => PgType::Bytea,
            other => {
                return Err(ImportError::Schema(format!(
                    "unsupported PostgreSQL type {other} in {table}.{column}"
                )))
            }
        };
        if identity == "YES" {
            model.identity.insert((table.clone(), column.clone()));
        }
        t.columns.insert(
            column,
            ColumnModel {
                ty,
                not_null: nullable == "NO",
            },
        );
    }

    let pks = sqlx::query(
        "SELECT t.relname::text, (SELECT array_agg(a.attname::text ORDER BY k.ord)
                  FROM unnest(string_to_array(ix.indkey::text, ' ')::int2[])
                       WITH ORDINALITY k(attnum, ord)
                  JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum)
           FROM pg_index ix JOIN pg_class t ON t.oid = ix.indrelid
           JOIN pg_namespace n ON n.oid = t.relnamespace
          WHERE ix.indisprimary AND n.nspname = current_schema()",
    )
    .fetch_all(&mut *conn)
    .await?;
    for r in pks {
        let table: String = r.try_get(0)?;
        let cols: Vec<String> = r.try_get(1)?;
        if let Some(t) = model.tables.get_mut(&table) {
            t.pk = cols;
        }
    }

    let fks = sqlx::query(
        "SELECT cl.relname::text, pcl.relname::text, c.confdeltype::text,
                (SELECT array_agg(a.attname::text ORDER BY k.ord)
                   FROM unnest(c.conkey) WITH ORDINALITY k(attnum, ord)
                   JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum),
                (SELECT array_agg(a.attname::text ORDER BY k.ord)
                   FROM unnest(c.confkey) WITH ORDINALITY k(attnum, ord)
                   JOIN pg_attribute a ON a.attrelid = c.confrelid AND a.attnum = k.attnum)
           FROM pg_constraint c
           JOIN pg_class cl ON cl.oid = c.conrelid
           JOIN pg_class pcl ON pcl.oid = c.confrelid
           JOIN pg_namespace n ON n.oid = cl.relnamespace
          WHERE c.contype = 'f' AND n.nspname = current_schema()",
    )
    .fetch_all(&mut *conn)
    .await?;
    for r in fks {
        let table: String = r.try_get(0)?;
        let parent: String = r.try_get(1)?;
        let action: String = r.try_get(2)?;
        let from: Vec<String> = r.try_get(3)?;
        let to: Vec<String> = r.try_get(4)?;
        if let Some(t) = model.tables.get_mut(&table) {
            t.parents.insert(parent.clone());
            t.fks
                .insert(fk_text(&from, &parent, &to, delete_action(&action)));
        }
    }

    let indexes = sqlx::query(
        "SELECT t.relname::text, i.relname::text, ix.indisunique, pg_get_expr(ix.indpred, ix.indrelid),
                (SELECT c.contype::text FROM pg_constraint c
                  WHERE c.conindid = ix.indexrelid AND c.contype IN ('p', 'u') LIMIT 1),
                (SELECT array_agg(a.attname::text ORDER BY k.ord)
                   FROM unnest(string_to_array(ix.indkey::text, ' ')::int2[])
                        WITH ORDINALITY k(attnum, ord)
                   JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum)
           FROM pg_index ix
           JOIN pg_class t ON t.oid = ix.indrelid
           JOIN pg_class i ON i.oid = ix.indexrelid
           JOIN pg_namespace n ON n.oid = t.relnamespace
          WHERE n.nspname = current_schema()",
    )
    .fetch_all(&mut *conn)
    .await?;
    for r in indexes {
        let table: String = r.try_get(0)?;
        let name: String = r.try_get(1)?;
        let unique: bool = r.try_get(2)?;
        let condition: Option<String> = r.try_get(3)?;
        let constraint: Option<String> = r.try_get(4)?;
        let cols: Vec<String> = r.try_get(5)?;
        let Some(t) = model.tables.get_mut(&table) else {
            continue;
        };
        match constraint.as_deref() {
            Some("p") => {}
            Some(_) => {
                t.uniques.insert(cols);
            }
            None => {
                t.indexes
                    .insert(name, index_text(unique, condition.as_deref(), &cols));
            }
        }
    }

    let triggers: Vec<String> = sqlx::query_scalar(
        "SELECT t.tgname::text FROM pg_trigger t
           JOIN pg_class c ON c.oid = t.tgrelid
           JOIN pg_namespace n ON n.oid = c.relnamespace
          WHERE NOT t.tgisinternal AND n.nspname = current_schema()",
    )
    .fetch_all(&mut *conn)
    .await?;
    model.triggers = triggers.into_iter().collect();
    Ok(model)
}

/// Every difference between the two models, empty when they agree.
pub(crate) fn diff(sqlite: &SchemaModel, pg: &SchemaModel) -> Vec<String> {
    let mut out = Vec::new();
    for name in sqlite.tables.keys().filter(|n| !pg.tables.contains_key(*n)) {
        out.push(format!("table {name} is missing in PostgreSQL"));
    }
    for name in pg.tables.keys().filter(|n| !sqlite.tables.contains_key(*n)) {
        out.push(format!("table {name} exists only in PostgreSQL"));
    }
    for (name, s) in &sqlite.tables {
        let Some(p) = pg.tables.get(name) else {
            continue;
        };
        let s_cols: BTreeSet<&String> = s.columns.keys().collect();
        let p_cols: BTreeSet<&String> = p.columns.keys().collect();
        for c in s_cols.difference(&p_cols) {
            out.push(format!("{name}.{c} is missing in PostgreSQL"));
        }
        for c in p_cols.difference(&s_cols) {
            out.push(format!("{name}.{c} exists only in PostgreSQL"));
        }
        for (c, sc) in &s.columns {
            if let Some(pc) = p.columns.get(c) {
                if sc.ty != pc.ty {
                    out.push(format!(
                        "{name}.{c}: SQLite maps to {}, PostgreSQL has {}",
                        sc.ty.name(),
                        pc.ty.name()
                    ));
                }
                if sc.not_null != pc.not_null {
                    out.push(format!("{name}.{c}: NOT NULL differs"));
                }
            }
        }
        if s.pk != p.pk {
            out.push(format!("{name}: primary key differs"));
        }
        for fk in s.fks.symmetric_difference(&p.fks) {
            out.push(format!("{name}: foreign key differs ({fk})"));
        }
        for u in s.uniques.symmetric_difference(&p.uniques) {
            out.push(format!(
                "{name}: unique constraint differs ({})",
                u.join(",")
            ));
        }
        let s_idx: BTreeSet<_> = s.indexes.iter().collect();
        let p_idx: BTreeSet<_> = p.indexes.iter().collect();
        for (idx, _) in s_idx.symmetric_difference(&p_idx) {
            out.push(format!("{name}: index {idx} differs or is missing"));
        }
    }
    for (t, c) in sqlite.identity.symmetric_difference(&pg.identity) {
        out.push(format!("identity column differs on {t}.{c}"));
    }
    for t in sqlite.triggers.symmetric_difference(&pg.triggers) {
        out.push(format!("trigger {t} differs or is missing"));
    }
    out
}

/// Parents before children; ties broken by name so reports are stable.
pub(crate) fn load_order(model: &SchemaModel) -> Result<Vec<String>, ImportError> {
    let mut done: Vec<String> = Vec::with_capacity(model.tables.len());
    let mut remaining: BTreeSet<&String> = model.tables.keys().collect();
    while !remaining.is_empty() {
        let ready: Vec<&String> = remaining
            .iter()
            .copied()
            .filter(|n| {
                model.tables[*n]
                    .parents
                    .iter()
                    .all(|p| *p == **n || done.contains(p))
            })
            .collect();
        if ready.is_empty() {
            return Err(ImportError::Schema(
                "foreign keys form a cycle; cannot order the load".into(),
            ));
        }
        for n in ready {
            remaining.remove(n);
            done.push(n.clone());
        }
    }
    Ok(done)
}
