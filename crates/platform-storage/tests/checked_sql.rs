#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Checked SQL (ADR 0033). Every SQL string literal passed to `sqlx::query`, `query_as` or
//! `query_scalar` in production code is prepared against a freshly migrated database: a
//! misspelled table or column, a wrong placeholder count or a type the server rejects fails here
//! instead of in production. The result (parameter and column types of each statement) is
//! compared with the committed manifest `sql/checked-queries.json`, so a schema change that
//! alters a statement's shape shows up in review as a manifest diff.
//!
//! Statements built at run time are listed in [`DYNAMIC`] with the integration test that executes
//! each of them; a new unlisted one, or a listed test that no longer exists, fails this test.
//!
//! Regenerate the manifest after an intended change:
//! `UPDATE_SQL_MANIFEST=1 TEST_POSTGRES_URL=... cargo test -p platform-storage --test checked_sql
//! -- --include-ignored`.

use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::path::{Path, PathBuf};

use platform_storage::testing::TestDb;
use sha2::{Digest, Sha256};
use sqlx::{Column, Connection, Executor, PgConnection, SqlSafeStr, Statement, TypeInfo};
use syn::visit::Visit;

/// SQLite-only sources that read the migration source file; their SQL is not PostgreSQL.
const SQLITE_FILES: &[&str] = &["crates/platform-storage/src/backup.rs"];

/// Runtime-built statements: `(file, function, number of sites, covering tests)`. A covering test
/// is the name of a test function that executes every variant of the statement against
/// PostgreSQL; each name must exist in the workspace.
const DYNAMIC: &[(&str, &str, usize, &[&str])] = &[
    // Statements assembled from `format!` of fixed fragments, `concat!` or a macro, or chosen from
    // a fixed array or `match`. Fixed literals chosen at run time are also prepared above.
    (
        "crates/platform-storage/src/retention.rs",
        "prune_jobs",
        2,
        &[
            "prunes_final_jobs_older_than_the_cutoff_with_their_execution_rows",
            "prunes_old_final_execution_rows_that_have_no_outbox_row",
        ],
    ),
    (
        "modules/accounts/src/sqlite.rs",
        "delete_user",
        1,
        &["delete_user_removes_characters_and_user_row_only_for_that_user"],
    ),
    (
        "modules/contracts/src/sqlite.rs",
        "get",
        1,
        &["another_workspace_sees_nothing_and_cannot_touch_it"],
    ),
    (
        "modules/contracts/src/sqlite.rs",
        "list",
        1,
        &["an_import_creates_the_obligation_with_its_items"],
    ),
    (
        "modules/inventory/src/manual.rs",
        "list_manual_in",
        1,
        &["manual_update_and_delete_are_guarded_by_version"],
    ),
    (
        "modules/inventory/src/manual.rs",
        "update_manual",
        1,
        &["manual_update_and_delete_are_guarded_by_version"],
    ),
    (
        "modules/inventory/src/store.rs",
        "erase_workspace",
        1,
        &["erase_workspace_removes_all_tables_and_is_idempotent"],
    ),
    (
        "modules/logistics/src/eraser.rs",
        "erase_workspace",
        1,
        &["erasing_a_workspace_removes_all_its_rows_and_only_its_rows"],
    ),
    (
        "modules/logistics/src/store.rs",
        "all_lines",
        1,
        &["a_new_trip_is_an_empty_draft_at_version_one"],
    ),
    (
        "modules/logistics/src/store.rs",
        "fetch_trip",
        1,
        &["an_edit_on_a_stale_version_is_a_conflict_and_changes_nothing"],
    ),
    (
        "modules/logistics/src/store.rs",
        "line_of_workspace",
        1,
        &["web_and_discord_confirmations_share_one_state"],
    ),
    (
        "modules/logistics/src/store.rs",
        "line_row",
        1,
        &["removing_a_line_frees_its_capacity_and_a_hold_in_use_cannot_be_removed"],
    ),
    (
        "modules/logistics/src/store.rs",
        "lines",
        1,
        &["removing_a_line_frees_its_capacity_and_a_hold_in_use_cannot_be_removed"],
    ),
    (
        "modules/logistics/src/store.rs",
        "set_counter",
        1,
        &["collecting_an_outbound_line_consumes_its_reservation_once"],
    ),
    (
        "modules/logistics/src/store.rs",
        "trip_rows",
        1,
        &["another_workspace_cannot_see_or_change_a_trip"],
    ),
    (
        "modules/market-alerts/src/erase.rs",
        "delete_owner",
        1,
        &["erase_user_removes_alerts_events_and_notifications_of_only_that_user"],
    ),
    (
        "modules/market-alerts/src/store.rs",
        "active_for_market",
        1,
        &["price_alert_triggers_once_per_crossing_with_cooldown"],
    ),
    (
        "modules/market-alerts/src/store.rs",
        "all_active",
        1,
        &["reconcile_repairs_demand_after_a_crash_between_the_two_commits"],
    ),
    (
        "modules/market-alerts/src/store.rs",
        "by_owner",
        1,
        &["other_users_cannot_see_or_change_an_alert"],
    ),
    (
        "modules/market-alerts/src/store.rs",
        "get",
        1,
        &["pause_resume_and_delete_follow_the_lifecycle_and_the_demand"],
    ),
    (
        "modules/market-data/src/postgres/catalog.rs",
        "replace",
        1,
        &["reimport_replaces_rows"],
    ),
    (
        "modules/market-data/src/postgres/subscriptions.rs",
        "lock_creation",
        1,
        &["reconcile_waits_for_a_hold_that_is_still_creating_a_subscription"],
    ),
];

struct Found {
    file: String,
    function: String,
    /// `Some` for a literal, `None` for a statement built at run time.
    sql: Option<String>,
    /// A literal found in the body of a function that builds statements at run time, not a call
    /// argument.
    from_set: bool,
}

/// The function being visited: its name, whether it builds a statement at run time and the
/// string literals in its body.
struct Frame {
    name: String,
    dynamic: bool,
    literals: Vec<String>,
}

struct Scan<'a> {
    file: &'a str,
    frames: Vec<Frame>,
    out: &'a mut Vec<Found>,
}

/// A literal that is a whole statement: starts with a SQL verb and has no `format!` hole.
fn looks_like_statement(text: &str) -> bool {
    let t = text.trim_start();
    ["SELECT ", "INSERT ", "UPDATE ", "DELETE ", "WITH "]
        .iter()
        .any(|verb| t.starts_with(verb))
        && !text.contains('{')
}

impl Scan<'_> {
    fn enter(&mut self, name: &syn::Ident) {
        self.frames.push(Frame {
            name: name.to_string(),
            dynamic: false,
            literals: Vec::new(),
        });
    }

    /// Leaves a function. When it picks its statement at run time from fixed literals (a `match`,
    /// an array), those literals are checked too: they are the whole set the function can run.
    fn leave(&mut self) {
        let frame = self.frames.pop().expect("frame");
        if frame.dynamic {
            for text in frame
                .literals
                .into_iter()
                .filter(|t| looks_like_statement(t))
            {
                self.out.push(Found {
                    file: self.file.to_owned(),
                    function: frame.name.clone(),
                    sql: Some(text),
                    from_set: true,
                });
            }
        }
    }
}

fn is_cfg_test(attrs: &[syn::Attribute]) -> bool {
    attrs.iter().any(|a| {
        a.path().is_ident("cfg")
            && a.meta
                .require_list()
                .is_ok_and(|l| l.tokens.to_string() == "test")
    })
}

impl<'ast> Visit<'ast> for Scan<'_> {
    fn visit_item_mod(&mut self, node: &'ast syn::ItemMod) {
        if !is_cfg_test(&node.attrs) {
            syn::visit::visit_item_mod(self, node);
        }
    }

    fn visit_item_fn(&mut self, node: &'ast syn::ItemFn) {
        if is_cfg_test(&node.attrs) {
            return;
        }
        self.enter(&node.sig.ident);
        syn::visit::visit_item_fn(self, node);
        self.leave();
    }

    fn visit_impl_item_fn(&mut self, node: &'ast syn::ImplItemFn) {
        if is_cfg_test(&node.attrs) {
            return;
        }
        self.enter(&node.sig.ident);
        syn::visit::visit_impl_item_fn(self, node);
        self.leave();
    }

    fn visit_expr_call(&mut self, node: &'ast syn::ExprCall) {
        if let syn::Expr::Path(p) = &*node.func {
            let names: Vec<String> = p
                .path
                .segments
                .iter()
                .map(|s| s.ident.to_string())
                .collect();
            let is_query = names.len() >= 2
                && names[names.len() - 2] == "sqlx"
                && matches!(
                    names[names.len() - 1].as_str(),
                    "query" | "query_as" | "query_scalar"
                );
            if is_query {
                let sql = match node.args.first() {
                    Some(syn::Expr::Lit(l)) => match &l.lit {
                        syn::Lit::Str(s) => Some(s.value()),
                        _ => None,
                    },
                    _ => None,
                };
                if let Some(frame) = self.frames.last_mut() {
                    frame.dynamic |= sql.is_none();
                }
                self.out.push(Found {
                    file: self.file.to_owned(),
                    function: self
                        .frames
                        .last()
                        .map(|f| f.name.clone())
                        .unwrap_or_default(),
                    sql,
                    from_set: false,
                });
            }
        }
        syn::visit::visit_expr_call(self, node);
    }

    fn visit_lit_str(&mut self, node: &'ast syn::LitStr) {
        if let Some(frame) = self.frames.last_mut() {
            frame.literals.push(node.value());
        }
    }
}

fn workspace_root() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR"))
        .ancestors()
        .nth(2)
        .expect("workspace root")
        .to_path_buf()
}

fn rust_files(dir: &Path, out: &mut Vec<PathBuf>) {
    let Ok(entries) = std::fs::read_dir(dir) else {
        return;
    };
    for entry in entries.flatten() {
        let path = entry.path();
        let name = entry.file_name().to_string_lossy().into_owned();
        if path.is_dir() {
            if name != "tests" {
                rust_files(&path, out);
            }
        } else if name.ends_with(".rs")
            && !name.ends_with("_tests.rs")
            && !matches!(name.as_str(), "tests.rs" | "testkit.rs" | "testing.rs")
        {
            out.push(path);
        }
    }
}

/// Every production SQL call site of the workspace crates, modules and the application.
fn scan() -> Vec<Found> {
    let root = workspace_root();
    let mut roots = vec![root.join("apps/companion/src")];
    for group in ["crates", "modules"] {
        for entry in std::fs::read_dir(root.join(group)).unwrap().flatten() {
            roots.push(entry.path().join("src"));
        }
    }
    let mut files = Vec::new();
    for r in roots {
        rust_files(&r, &mut files);
    }
    files.sort();
    let mut out = Vec::new();
    for path in files {
        let rel = path
            .strip_prefix(&root)
            .unwrap()
            .to_string_lossy()
            .replace('\\', "/");
        if SQLITE_FILES.contains(&rel.as_str()) {
            continue;
        }
        let source = std::fs::read_to_string(&path).unwrap();
        let tree = syn::parse_file(&source).unwrap_or_else(|e| panic!("parse {rel}: {e}"));
        Scan {
            file: &rel,
            frames: Vec::new(),
            out: &mut out,
        }
        .visit_file(&tree);
    }
    out
}

fn collapse(sql: &str) -> String {
    sql.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn digest(sql: &str) -> String {
    let hash = Sha256::digest(collapse(sql).as_bytes());
    hash.iter().take(8).fold(String::new(), |mut s, b| {
        let _ = write!(s, "{b:02x}");
        s
    })
}

fn all_test_names() -> String {
    let root = workspace_root();
    let mut files = Vec::new();
    for dir in ["apps", "crates", "modules"] {
        collect_all(&root.join(dir), &mut files);
    }
    files
        .iter()
        .filter_map(|f| std::fs::read_to_string(f).ok())
        .collect::<Vec<_>>()
        .join("\n")
}

fn collect_all(dir: &Path, out: &mut Vec<PathBuf>) {
    let Ok(entries) = std::fs::read_dir(dir) else {
        return;
    };
    for entry in entries.flatten() {
        let path = entry.path();
        let name = entry.file_name().to_string_lossy().into_owned();
        if path.is_dir() {
            if !matches!(name.as_str(), "node_modules" | "target" | "dist") {
                collect_all(&path, out);
            }
        } else if name.ends_with(".rs") {
            out.push(path);
        }
    }
}

#[test]
fn every_runtime_built_statement_is_listed_and_covered() {
    let found = scan();
    let mut actual: BTreeMap<(String, String), usize> = BTreeMap::new();
    for f in found.iter().filter(|f| f.sql.is_none() && !f.from_set) {
        *actual
            .entry((f.file.clone(), f.function.clone()))
            .or_default() += 1;
    }
    let listed: BTreeMap<(String, String), usize> = DYNAMIC
        .iter()
        .map(|(f, func, n, _)| (((*f).to_owned(), (*func).to_owned()), *n))
        .collect();
    assert_eq!(
        actual, listed,
        "runtime-built SQL changed: update DYNAMIC (and name the test that executes it)"
    );
    let sources = all_test_names();
    for (file, function, _, tests) in DYNAMIC {
        assert!(!tests.is_empty(), "{file}::{function} has no covering test");
        for t in *tests {
            assert!(
                sources.contains(&format!("fn {t}(")),
                "{file}::{function}: covering test {t} does not exist"
            );
        }
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn every_literal_statement_prepares_and_matches_the_manifest() {
    let found = scan();
    let mut distinct: BTreeMap<String, String> = BTreeMap::new();
    let mut sites: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for f in &found {
        if let Some(sql) = &f.sql {
            let key = digest(sql);
            distinct.entry(key.clone()).or_insert_with(|| collapse(sql));
            sites
                .entry(key)
                .or_default()
                .push(format!("{}::{}", f.file, f.function));
        }
    }
    assert!(
        distinct.len() > 100,
        "scanner found {} statements",
        distinct.len()
    );

    let test_db = TestDb::migrated().await;
    use secrecy::ExposeSecret;
    let mut conn = PgConnection::connect(test_db.url().expose_secret())
        .await
        .unwrap();
    let mut manifest = serde_json::Map::new();
    let mut failures = Vec::new();
    for (key, sql) in &distinct {
        match conn
            .prepare(sqlx::AssertSqlSafe(sql.clone()).into_sql_str())
            .await
        {
            Ok(statement) => {
                let params: Vec<String> = match statement.parameters() {
                    Some(sqlx::Either::Left(types)) => {
                        types.iter().map(|t| t.name().to_owned()).collect()
                    }
                    Some(sqlx::Either::Right(n)) => vec!["?".to_owned(); n],
                    None => Vec::new(),
                };
                let columns: Vec<String> = statement
                    .columns()
                    .iter()
                    .map(|c| format!("{}:{}", c.name(), c.type_info().name()))
                    .collect();
                let head: String = sql.chars().take(90).collect();
                manifest.insert(
                    key.clone(),
                    serde_json::json!({ "sql": head, "params": params, "columns": columns }),
                );
            }
            Err(e) => failures.push(format!("{}\n    {sql}\n    {e}", sites[key].join(", "))),
        }
    }
    assert!(
        failures.is_empty(),
        "{} statements do not prepare against the migrated schema:\n{}",
        failures.len(),
        failures.join("\n")
    );

    let path = workspace_root().join("sql/checked-queries.json");
    let rendered =
        serde_json::to_string_pretty(&serde_json::Value::Object(manifest)).unwrap() + "\n";
    if std::env::var_os("UPDATE_SQL_MANIFEST").is_some() {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(&path, rendered).unwrap();
        return;
    }
    let committed = std::fs::read_to_string(&path)
        .expect("sql/checked-queries.json is missing: run with UPDATE_SQL_MANIFEST=1");
    assert!(
        committed == rendered,
        "sql/checked-queries.json is out of date: a statement was added, changed or now has a \
         different shape. Review the change, then regenerate with UPDATE_SQL_MANIFEST=1"
    );
}
