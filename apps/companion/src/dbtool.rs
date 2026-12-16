//! Offline database commands of the binary: `companion db backup|verify|restore`.
//!
//! They need no configuration and no secrets, only file paths, so they run in a throw-away
//! container next to the data volume (see docs/operations/backup-restore.md). The image has no
//! `sqlite3`, which is why these live here.

use std::path::Path;

use platform_storage::backup::{self, BackupError, VerifyReport};

const USAGE: &str = "usage: companion db backup <database> <new-backup-file>\n       \
companion db verify <database-or-backup>\n       \
companion db restore <backup-file> <new-database-path>";

/// Runs a `db` command (`args` follow the word `db`). Returns the text to print.
pub async fn run(args: &[String]) -> Result<String, String> {
    let paths: Vec<&Path> = args.iter().skip(1).map(Path::new).collect();
    match (args.first().map(String::as_str), paths.as_slice()) {
        (Some("backup"), [source, dest]) => backup::create(source, dest)
            .await
            .map(|r| format!("backup written to {}\n{}", dest.display(), describe(&r)))
            .map_err(explain),
        (Some("verify"), [path]) => backup::verify(path)
            .await
            .map(|r| format!("{} is sound\n{}", path.display(), describe(&r)))
            .map_err(explain),
        (Some("restore"), [from, to]) => backup::restore(from, to)
            .await
            .map(|r| format!("restored to {}\n{}", to.display(), describe(&r)))
            .map_err(explain),
        _ => Err(USAGE.to_owned()),
    }
}

fn explain(error: BackupError) -> String {
    error.to_string()
}

fn describe(report: &VerifyReport) -> String {
    let mut out = format!(
        "migrations applied: {}, pending: {}\n",
        report.migrations_applied, report.migrations_pending
    );
    for (table, rows) in &report.rows {
        out.push_str(&format!("rows {table}: {rows}\n"));
    }
    out
}
