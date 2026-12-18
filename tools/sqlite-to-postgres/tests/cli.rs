#![allow(clippy::unwrap_used, clippy::expect_used)]
//! The command line: argument handling, secret redaction and an end-to-end import.

mod common;

use std::process::{Command, Output};

use common::{seeded_v23, TestPg};

const BIN: &str = env!("CARGO_BIN_EXE_sqlite-to-postgres");

fn run(args: &[&str], url: Option<&str>) -> Output {
    let mut cmd = Command::new(BIN);
    cmd.args(args).env_remove("POSTGRES_TARGET_URL");
    if let Some(url) = url {
        cmd.env("POSTGRES_TARGET_URL", url);
    }
    cmd.output().unwrap()
}

fn text(o: &Output) -> String {
    format!(
        "{}{}",
        String::from_utf8_lossy(&o.stdout),
        String::from_utf8_lossy(&o.stderr)
    )
}

#[test]
fn unknown_command_and_missing_arguments_print_usage() {
    let o = run(&[], None);
    assert!(!o.status.success());
    assert!(text(&o).contains("usage:"));

    let o = run(&["import", "--work", "w.db"], Some("postgres://u:p@h/d"));
    assert!(!o.status.success());
    assert!(text(&o).contains("--source is required"));
}

#[test]
fn missing_or_malformed_target_is_reported_without_echoing_it() {
    let o = run(&["verify", "--work", "w.db"], None);
    assert!(!o.status.success());
    assert!(text(&o).contains("POSTGRES_TARGET_URL is not set"));

    let secret = "hunter2-do-not-print";
    let o = run(
        &["verify", "--work", "w.db"],
        Some(&format!("not a url {secret}")),
    );
    assert!(!o.status.success());
    let out = text(&o);
    assert!(
        out.contains("not a valid PostgreSQL connection string"),
        "{out}"
    );
    assert!(!out.contains(secret), "{out}");
}

#[test]
#[ignore = "needs TEST_POSTGRES_URL"]
fn import_verify_and_parity_run_end_to_end_without_printing_secrets() {
    let dir = tempfile::tempdir().unwrap();
    let rt = tokio::runtime::Runtime::new().unwrap();
    let source = rt.block_on(seeded_v23(dir.path(), "src.db"));
    let pg = rt.block_on(TestPg::create());
    // Keep the supplied credentials and swap only the database name.
    let base = std::env::var("TEST_POSTGRES_URL").unwrap();
    let url = {
        let mut u = url::Url::parse(&base).unwrap();
        u.set_path(&format!("/{}", pg.options.get_database().unwrap()));
        u.to_string()
    };
    let work = dir.path().join("work.db");
    let (source, work) = (source.to_str().unwrap(), work.to_str().unwrap());

    let o = run(&["import", "--source", source, "--work", work], Some(&url));
    let out = text(&o);
    assert!(o.status.success(), "{out}");
    assert!(out.contains("verified 50 tables"), "{out}");
    assert!(out.contains("sequence outbox.id high-water 3"), "{out}");
    if let Some(password) = url::Url::parse(&url).unwrap().password() {
        assert!(!out.contains(password), "{out}");
    }

    let o = run(&["verify", "--work", work], Some(&url));
    assert!(o.status.success(), "{}", text(&o));
    let o = run(&["parity", "--work", work], Some(&url));
    assert!(o.status.success(), "{}", text(&o));
    assert!(text(&o).contains("schema parity holds"));

    // A second import into the same target is refused with a non-zero exit.
    let o = run(
        &["import", "--source", source, "--work", &format!("{work}.2")],
        Some(&url),
    );
    assert!(!o.status.success());
    assert!(text(&o).contains("target rejected"), "{}", text(&o));

    rt.block_on(pg.cleanup());
}
