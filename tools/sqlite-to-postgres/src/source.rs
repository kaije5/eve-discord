//! Source preparation: a private copy of the SQLite snapshot, checked against the shipped
//! migration history, upgraded to the newest version and verified against the data-moving
//! migrations (v11 workspaces, v15 coverage, v18 catalog invalidation).
//!
//! The copy is kept so a retry reuses the workspace ids that migration 11 generated.

use std::collections::BTreeMap;
use std::ffi::OsString;
use std::io::Read;
use std::path::{Path, PathBuf};

use sha2::{Digest, Sha256};
use sqlx::migrate::Migrator;
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePool, SqlitePoolOptions};
use sqlx::Row;

use crate::{ImportError, PreparedSource, SOURCE_VERSION};

pub(crate) static SQLITE_MIGRATIONS: Migrator = sqlx::migrate!("../../migrations");

pub(crate) fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

fn suffixed(path: &Path, suffix: &str) -> PathBuf {
    let mut name: OsString = path.as_os_str().to_owned();
    name.push(suffix);
    PathBuf::from(name)
}

fn record_path(work: &Path) -> PathBuf {
    suffixed(work, ".source-record")
}

/// Opens a prepared work copy read-only. Used by `verify` and the parity check.
pub(crate) async fn open_work(work: &Path) -> Result<SqlitePool, ImportError> {
    if !work.is_file() {
        return Err(ImportError::Source(
            "work copy not found; run the import first".into(),
        ));
    }
    let options = SqliteConnectOptions::new()
        .filename(work)
        .create_if_missing(false)
        .read_only(true)
        .journal_mode(SqliteJournalMode::Delete)
        .foreign_keys(true);
    SqlitePoolOptions::new()
        .max_connections(1)
        .connect_with(options)
        .await
        .map_err(|_| ImportError::Source("work copy is not a readable SQLite database".into()))
}

/// The recorded source checksum and version of a retained work copy.
pub(crate) fn read_record(work: &Path) -> Result<(String, i64), ImportError> {
    let text = std::fs::read_to_string(record_path(work))
        .map_err(|_| ImportError::WorkCopy("no source record next to the work copy".into()))?;
    let mut lines = text.lines();
    let sha = lines.next().unwrap_or_default().to_owned();
    let version = lines
        .next()
        .and_then(|v| v.parse::<i64>().ok())
        .ok_or_else(|| ImportError::WorkCopy("unreadable source record".into()))?;
    if sha.len() != 64 {
        return Err(ImportError::WorkCopy("unreadable source record".into()));
    }
    Ok((sha, version))
}

fn sha256_file(path: &Path) -> Result<String, ImportError> {
    let mut file = std::fs::File::open(path)?;
    let mut hasher = Sha256::new();
    let mut buf = vec![0u8; 1 << 20];
    loop {
        let n = file.read(&mut buf)?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    Ok(hex(&hasher.finalize()))
}

fn reject_sidecars(source: &Path) -> Result<(), ImportError> {
    for suffix in ["-wal", "-journal"] {
        let side = suffixed(source, suffix);
        if std::fs::metadata(&side).is_ok_and(|m| m.len() > 0) {
            return Err(ImportError::Source(format!(
                "a non-empty {suffix} file sits next to the source; supply a self-contained snapshot"
            )));
        }
    }
    Ok(())
}

pub async fn prepare_source(source: &Path, work: &Path) -> Result<PreparedSource, ImportError> {
    if !source.is_file() {
        return Err(ImportError::Source("source file not found".into()));
    }
    // The work path owns two companions. None of the three may be the source, or the
    // partial copy would be deleted or the record would overwrite the snapshot.
    for owned in [
        work.to_path_buf(),
        suffixed(work, ".partial"),
        record_path(work),
    ] {
        let same = match (source.canonicalize(), owned.canonicalize()) {
            (Ok(a), Ok(b)) => a == b,
            _ => source == owned,
        };
        if same {
            return Err(ImportError::Source(
                "the work copy, its .partial file and its .source-record must differ from the source"
                    .into(),
            ));
        }
    }
    reject_sidecars(source)?;

    let source_owned = source.to_path_buf();
    let source_sha256 = tokio::task::spawn_blocking(move || sha256_file(&source_owned))
        .await
        .map_err(|_| ImportError::Io("hash task failed".into()))??;

    if work.exists() {
        // Retry: reuse the upgraded copy, but only for the very same source bytes.
        let (recorded, version) = read_record(work)?;
        if recorded != source_sha256 {
            return Err(ImportError::WorkCopy(
                "the source changed since the work copy was made; use a new work path".into(),
            ));
        }
        let pool = open_rw(work, false).await?;
        let checked = finish_checks(&pool).await;
        pool.close().await;
        checked?;
        return Ok(PreparedSource {
            work_path: work.to_path_buf(),
            source_sha256,
            source_version: version,
        });
    }

    let partial = suffixed(work, ".partial");
    let _ = std::fs::remove_file(&partial);
    let (from, to) = (source.to_path_buf(), partial.clone());
    tokio::task::spawn_blocking(move || std::fs::copy(from, to))
        .await
        .map_err(|_| ImportError::Io("copy task failed".into()))??;

    match upgrade_copy(&partial).await {
        Ok(source_version) => {
            std::fs::write(
                record_path(work),
                format!("{source_sha256}\n{source_version}\n"),
            )?;
            std::fs::rename(&partial, work)?;
            Ok(PreparedSource {
                work_path: work.to_path_buf(),
                source_sha256,
                source_version,
            })
        }
        Err(e) => {
            let _ = std::fs::remove_file(&partial);
            Err(e)
        }
    }
}

async fn open_rw(path: &Path, early: bool) -> Result<SqlitePool, ImportError> {
    let options = SqliteConnectOptions::new()
        .filename(path)
        .create_if_missing(false)
        .journal_mode(SqliteJournalMode::Delete)
        .foreign_keys(true);
    SqlitePoolOptions::new()
        .max_connections(1)
        .connect_with(options)
        .await
        .map_err(|e| {
            if early {
                ImportError::Source("not a readable SQLite database".into())
            } else {
                ImportError::from(e)
            }
        })
}

async fn table_exists(pool: &SqlitePool, name: &str) -> Result<bool, ImportError> {
    let n: i64 =
        sqlx::query_scalar("SELECT count(*) FROM sqlite_master WHERE type='table' AND name = ?")
            .bind(name)
            .fetch_one(pool)
            .await?;
    Ok(n > 0)
}

/// What the data-moving migrations must preserve, read before they run.
#[derive(Default)]
struct PreFacts {
    users: i64,
    characters: BTreeMap<i64, i64>,
    alerts: BTreeMap<i64, Option<i64>>,
}

async fn capture(pool: &SqlitePool, version: i64) -> Result<PreFacts, ImportError> {
    let mut facts = PreFacts::default();
    if version > 0 && version < 11 && table_exists(pool, "accounts_users").await? {
        facts.users = sqlx::query_scalar("SELECT count(*) FROM accounts_users")
            .fetch_one(pool)
            .await?;
        let rows = sqlx::query("SELECT character_id, discord_user_id FROM accounts_characters")
            .fetch_all(pool)
            .await?;
        for r in rows {
            facts.characters.insert(r.try_get(0)?, r.try_get(1)?);
        }
    }
    if (7..15).contains(&version) && table_exists(pool, "market_alerts_alerts").await? {
        let rows = sqlx::query("SELECT alert_id, last_observed_at FROM market_alerts_alerts")
            .fetch_all(pool)
            .await?;
        for r in rows {
            facts.alerts.insert(r.try_get(0)?, r.try_get(1)?);
        }
    }
    Ok(facts)
}

fn data_err(msg: impl Into<String>) -> ImportError {
    ImportError::SourceData(msg.into())
}

async fn verify_backfills(
    pool: &SqlitePool,
    version: i64,
    facts: &PreFacts,
) -> Result<(), ImportError> {
    if version > 0 && version < 11 {
        let workspaces: i64 = sqlx::query_scalar("SELECT count(*) FROM accounts_workspaces")
            .fetch_one(pool)
            .await?;
        let users: i64 = sqlx::query_scalar("SELECT count(*) FROM accounts_users")
            .fetch_one(pool)
            .await?;
        let distinct: i64 =
            sqlx::query_scalar("SELECT count(DISTINCT workspace_id) FROM accounts_users")
                .fetch_one(pool)
                .await?;
        if users != facts.users || workspaces != facts.users || distinct != facts.users {
            return Err(data_err(format!(
                "v11 backfill: {} users before, {users} users, {workspaces} workspaces, {distinct} distinct after",
                facts.users
            )));
        }
        let characters: i64 = sqlx::query_scalar("SELECT count(*) FROM accounts_characters")
            .fetch_one(pool)
            .await?;
        if characters != facts.characters.len() as i64 {
            return Err(data_err(format!(
                "v11 backfill: {} characters before, {characters} after",
                facts.characters.len()
            )));
        }
        for (character, user) in &facts.characters {
            let ok: i64 = sqlx::query_scalar(
                "SELECT count(*) FROM accounts_characters c JOIN accounts_users u
                   ON u.workspace_id = c.workspace_id
                  WHERE c.character_id = ? AND u.discord_user_id = ?",
            )
            .bind(character)
            .bind(user)
            .fetch_one(pool)
            .await?;
            if ok != 1 {
                return Err(data_err(
                    "v11 backfill: a character is not in its user's workspace",
                ));
            }
        }
    }
    if (7..15).contains(&version) {
        for (alert, observed) in &facts.alerts {
            let row = sqlx::query(
                "SELECT covered_observed_at, covered_inputs_valid, covered_baseline_revision
                   FROM market_alerts_alerts WHERE alert_id = ?",
            )
            .bind(alert)
            .fetch_optional(pool)
            .await?
            .ok_or_else(|| data_err("v15 coverage: an alert disappeared"))?;
            let covered: Option<i64> = row.try_get(0)?;
            let valid: Option<i64> = row.try_get(1)?;
            let revision: Option<i64> = row.try_get(2)?;
            let expected = match observed {
                Some(_) => (*observed, Some(1)),
                None => (None, None),
            };
            if (covered, valid) != expected || revision.is_some() {
                return Err(data_err(
                    "v15 coverage: backfill does not match the evaluated state",
                ));
            }
        }
    }
    if version > 0 && version < 18 {
        let left: i64 = sqlx::query_scalar("SELECT count(*) FROM market_data_sde_release")
            .fetch_one(pool)
            .await?;
        if left != 0 {
            return Err(data_err(
                "v18: the catalog release was not invalidated, so volumes would never import",
            ));
        }
    }
    Ok(())
}

/// Checks that hold for any prepared copy, new or reused.
async fn finish_checks(pool: &SqlitePool) -> Result<(), ImportError> {
    let versions = applied_versions(pool).await?;
    let expected: Vec<i64> = SQLITE_MIGRATIONS.iter().map(|m| m.version).collect();
    if versions != expected {
        return Err(ImportError::History(
            "the work copy is not at the newest shipped version".into(),
        ));
    }
    // Validates every stored checksum; a no-op when nothing is pending.
    SQLITE_MIGRATIONS.run(pool).await?;
    let violations = sqlx::query("PRAGMA foreign_key_check")
        .fetch_all(pool)
        .await?;
    if !violations.is_empty() {
        return Err(data_err(format!(
            "{} foreign key violation(s) in the source",
            violations.len()
        )));
    }
    let purge: Option<i64> = sqlx::query_scalar("SELECT next FROM grants_purge_seq WHERE id = 1")
        .fetch_optional(pool)
        .await?;
    let top: i64 = sqlx::query_scalar("SELECT COALESCE(MAX(seq), 0) FROM grants_pending_purges")
        .fetch_one(pool)
        .await?;
    match purge {
        Some(next) if next >= top => Ok(()),
        Some(_) => Err(data_err(
            "grants_purge_seq is behind a pending purge: a stale purge could clear a newer row",
        )),
        None => Err(data_err("grants_purge_seq has no row")),
    }
}

async fn applied_versions(pool: &SqlitePool) -> Result<Vec<i64>, ImportError> {
    if !table_exists(pool, "_sqlx_migrations").await? {
        return Ok(Vec::new());
    }
    let rows = sqlx::query("SELECT version, success FROM _sqlx_migrations ORDER BY version")
        .fetch_all(pool)
        .await?;
    let mut versions = Vec::with_capacity(rows.len());
    for r in rows {
        let version: i64 = r.try_get(0)?;
        let success: bool = r.try_get(1)?;
        if !success {
            return Err(ImportError::History(format!(
                "migration {version} is recorded as not completed"
            )));
        }
        versions.push(version);
    }
    Ok(versions)
}

/// Upgrades the private copy in place and returns the version it started at.
async fn upgrade_copy(copy: &Path) -> Result<i64, ImportError> {
    let pool = open_rw(copy, true).await?;
    let result = async {
        sqlx::query("SELECT count(*) FROM sqlite_master")
            .fetch_one(&pool)
            .await
            .map_err(|_| ImportError::Source("not a readable SQLite database".into()))?;
        let integrity: String = sqlx::query_scalar("PRAGMA integrity_check")
            .fetch_one(&pool)
            .await?;
        if integrity != "ok" {
            return Err(ImportError::Source("SQLite integrity check failed".into()));
        }

        let applied = applied_versions(&pool).await?;
        let known: Vec<i64> = SQLITE_MIGRATIONS.iter().map(|m| m.version).collect();
        if let Some(unknown) = applied.iter().find(|v| !known.contains(v)) {
            return Err(ImportError::History(format!(
                "migration {unknown} is not part of this build (newest supported: {SOURCE_VERSION})"
            )));
        }
        if applied
            .iter()
            .copied()
            .ne(known.iter().copied().take(applied.len()))
        {
            return Err(ImportError::History(
                "applied migrations are not a contiguous prefix of the shipped history".into(),
            ));
        }
        let version = applied.last().copied().unwrap_or(0);
        let facts = capture(&pool, version).await?;

        SQLITE_MIGRATIONS.run(&pool).await?;

        verify_backfills(&pool, version, &facts).await?;
        finish_checks(&pool).await?;
        Ok(version)
    }
    .await;
    pool.close().await;
    result
}
