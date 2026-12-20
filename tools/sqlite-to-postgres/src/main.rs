//! Command line for the one-shot SQLite to PostgreSQL transfer (ADR 0033).
//!
//! ```text
//! POSTGRES_TARGET_URL=postgres://... sqlite-to-postgres import --source SNAPSHOT --work COPY
//! POSTGRES_TARGET_URL=postgres://... sqlite-to-postgres verify --work COPY
//! POSTGRES_TARGET_URL=postgres://... sqlite-to-postgres parity --work COPY
//! ```
//!
//! The URL comes from the environment so it never lands in shell history or a process list,
//! and it is never printed. Output is counts and digests only.

use std::path::PathBuf;
use std::process::ExitCode;
use std::str::FromStr;

use sqlite_to_postgres::{check_schema_parity, import, verify, ImportConfig, ImportError, Report};
use sqlx::postgres::PgConnectOptions;

const URL_VAR: &str = "POSTGRES_TARGET_URL";

const USAGE: &str = "usage:
  sqlite-to-postgres import --source SNAPSHOT --work COPY
  sqlite-to-postgres verify --work COPY
  sqlite-to-postgres parity --work COPY
The target comes from POSTGRES_TARGET_URL. SNAPSHOT must be a self-contained, verified copy
of the SQLite database (no -wal file). COPY is the private upgraded copy; keep it for retries.";

fn flag(args: &[String], name: &str) -> Option<PathBuf> {
    args.iter()
        .position(|a| a == name)
        .and_then(|i| args.get(i + 1))
        .map(PathBuf::from)
}

fn target() -> Result<PgConnectOptions, String> {
    let url = std::env::var(URL_VAR).map_err(|_| format!("{URL_VAR} is not set"))?;
    // The parse error is deliberately not echoed: it can quote part of the URL.
    PgConnectOptions::from_str(&url)
        .map(|o| o.application_name("sqlite-to-postgres"))
        .map_err(|_| format!("{URL_VAR} is not a valid PostgreSQL connection string"))
}

fn print_report(report: &Report) {
    println!("source sha256 {}", report.source_sha256);
    println!("source version {}", report.source_version);
    for t in &report.tables {
        println!("table {} rows {} digest {}", t.table, t.rows, t.digest);
    }
    for s in &report.sequences {
        println!(
            "sequence {}.{} high-water {}",
            s.table, s.column, s.high_water
        );
    }
    let rows: u64 = report.tables.iter().map(|t| t.rows).sum();
    println!("verified {} tables, {rows} rows", report.tables.len());
}

async fn run(args: Vec<String>) -> Result<(), String> {
    let command = args.first().map_or("", String::as_str);
    let fail = |e: ImportError| e.to_string();
    match command {
        "import" => {
            let source = flag(&args, "--source").ok_or("--source is required")?;
            let work = flag(&args, "--work").ok_or("--work is required")?;
            let config = ImportConfig {
                source,
                work,
                target: target()?,
            };
            print_report(&import(&config).await.map_err(fail)?);
            Ok(())
        }
        "verify" => {
            let work = flag(&args, "--work").ok_or("--work is required")?;
            print_report(&verify(&work, &target()?).await.map_err(fail)?);
            Ok(())
        }
        "parity" => {
            let work = flag(&args, "--work").ok_or("--work is required")?;
            check_schema_parity(&work, &target()?).await.map_err(fail)?;
            println!("schema parity holds");
            Ok(())
        }
        _ => Err(USAGE.to_owned()),
    }
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    match run(args).await {
        Ok(()) => ExitCode::SUCCESS,
        Err(message) => {
            eprintln!("{message}");
            ExitCode::FAILURE
        }
    }
}
