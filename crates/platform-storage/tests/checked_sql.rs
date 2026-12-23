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

/// A function that builds SQL at run time, which the literal check cannot see.
struct Dynamic {
    file: &'static str,
    function: &'static str,
    /// How many `sqlx::query` calls with a non-literal statement the function holds.
    sites: usize,
    /// Tests that execute every variant of the statement; each name must exist in the workspace.
    tests: &'static [&'static str],
    /// Patterns for the statements the server must have executed, as `pg_stat_statements`
    /// normalizes them (constants become `$n`). `*` matches any text. Together they name every
    /// variant the function can run.
    ran: &'static [&'static str],
}

/// Runtime-built statements and the evidence that they ran. The scan below fails when this list
/// and the sources disagree; [`dynamic_statements_ran_in_the_suite`] fails when the server did not
/// execute a listed statement during the suite.
const DYNAMIC: &[Dynamic] = &[
    // Statements assembled from `format!` of fixed fragments, `concat!` or a macro, or chosen from
    // a fixed array or `match`. Fixed literals chosen at run time are also prepared above.
    Dynamic {
        file: "crates/platform-storage/src/retention.rs",
        function: "prune_jobs",
        sites: 2,
        tests: &["prunes_final_jobs_older_than_the_cutoff_with_their_execution_rows", "prunes_old_final_execution_rows_that_have_no_outbox_row"],
        ran: &[
            "SELECT o.id FROM outbox o WHERE *",
            "DELETE FROM job_executions WHERE idempotency_key IN (SELECT idempotency_key FROM outbox WHERE id = ANY($1))",
            "DELETE FROM outbox WHERE id = ANY($1)",
            "DELETE FROM job_executions WHERE (job_id, attempt) IN (SELECT e.job_id, e.attempt *",
        ],
    },
    Dynamic {
        file: "modules/accounts/src/pg.rs",
        function: "delete_user",
        sites: 1,
        tests: &["delete_user_removes_characters_and_user_row_only_for_that_user"],
        ran: &[
            "SELECT $2::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR UPDATE",
            "DELETE FROM accounts_characters WHERE workspace_id = $1",
            "DELETE FROM accounts_users WHERE workspace_id = $1",
            "DELETE FROM accounts_workspaces WHERE workspace_id = $1",
        ],
    },
    Dynamic {
        file: "modules/contracts/src/pg.rs",
        function: "get",
        sites: 1,
        tests: &["another_workspace_sees_nothing_and_cannot_touch_it"],
        ran: &[
            "SELECT * LEFT JOIN contracts_reviews r ON r.obligation_id = o.obligation_id WHERE o.workspace_id = $1 AND o.obligation_id = $2",
        ],
    },
    Dynamic {
        file: "modules/contracts/src/pg.rs",
        function: "list",
        sites: 1,
        tests: &["an_import_creates_the_obligation_with_its_items"],
        ran: &[
            "SELECT * LEFT JOIN contracts_reviews r ON r.obligation_id = o.obligation_id WHERE o.workspace_id = $1 ORDER BY o.deadline_at NULLS LAST*",
        ],
    },
    Dynamic {
        file: "modules/industry/src/eraser.rs",
        function: "erase_workspace",
        sites: 1,
        tests: &["erasing_a_workspace_also_removes_observations_and_profiles"],
        ran: &[
            "DELETE FROM industry_character_blueprints WHERE workspace_id = $1",
            "DELETE FROM industry_character_jobs WHERE workspace_id = $1",
            "DELETE FROM industry_character_skills WHERE workspace_id = $1",
            "DELETE FROM industry_character_standings WHERE workspace_id = $1",
            "DELETE FROM industry_observation_state WHERE workspace_id = $1",
            "DELETE FROM industry_facility_profiles WHERE workspace_id = $1",
        ],
    },
    Dynamic {
        file: "modules/industry/src/eraser.rs",
        function: "character_removed",
        sites: 1,
        tests: &["removing_a_character_drops_its_observations_but_not_profiles"],
        ran: &[
            "DELETE FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_character_standings WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_observation_state WHERE workspace_id = $1 AND character_id = $2",
        ],
    },
    Dynamic {
        file: "modules/industry/src/fill_store.rs",
        function: "purge_character_sources",
        sites: 1,
        tests: &[
            "skills_and_standings_round_trip_and_purge_is_per_character",
            "removing_a_character_drops_its_observations_but_not_profiles",
        ],
        ran: &[
            "DELETE FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2",
            "DELETE FROM industry_character_standings WHERE workspace_id = $1 AND character_id = $2",
        ],
    },
    Dynamic {
        file: "modules/inventory/src/manual.rs",
        function: "list_manual_in",
        sites: 1,
        tests: &["manual_update_and_delete_are_guarded_by_version"],
        ran: &[
            "SELECT * FROM inventory_manual_stock WHERE workspace_id = $1 ORDER BY location_id, type_id",
        ],
    },
    Dynamic {
        file: "modules/inventory/src/manual.rs",
        function: "update_manual",
        sites: 1,
        tests: &["manual_update_and_delete_are_guarded_by_version"],
        ran: &[
            "UPDATE inventory_manual_stock SET quantity = $1, author = $2, updated_at = $3, version = version + $7 WHERE stock_id = $4 AND workspace_id = $5 AND version = $6 RETURNING *",
        ],
    },
    Dynamic {
        file: "modules/inventory/src/store.rs",
        function: "erase_workspace",
        sites: 1,
        tests: &["erase_workspace_removes_all_tables_and_is_idempotent"],
        ran: &[
            "DELETE FROM inventory_snapshots WHERE workspace_id = $1",
            "DELETE FROM inventory_manual_stock WHERE workspace_id = $1",
            "DELETE FROM inventory_aliases WHERE workspace_id = $1",
            "DELETE FROM inventory_floors WHERE workspace_id = $1",
            "DELETE FROM inventory_reservations WHERE workspace_id = $1",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/eraser.rs",
        function: "erase_workspace",
        sites: 1,
        tests: &["erasing_a_workspace_removes_all_its_rows_and_only_its_rows"],
        ran: &[
            "SELECT trip_id FROM logistics_trips WHERE workspace_id = $1 ORDER BY trip_id FOR UPDATE",
            "DELETE FROM logistics_pending_releases WHERE workspace_id = $1",
            "DELETE FROM logistics_events WHERE workspace_id = $1",
            "DELETE FROM logistics_lines WHERE workspace_id = $1",
            "DELETE FROM logistics_holds WHERE workspace_id = $1",
            "DELETE FROM logistics_trips WHERE workspace_id = $1",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "all_lines",
        sites: 1,
        tests: &["a_new_trip_is_an_empty_draft_at_version_one"],
        ran: &[
            "SELECT * FROM logistics_lines WHERE workspace_id = $1",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "fetch_trip",
        sites: 1,
        tests: &["an_edit_on_a_stale_version_is_a_conflict_and_changes_nothing"],
        ran: &[
            "SELECT * FROM logistics_trips WHERE trip_id = $1 AND workspace_id = $2",
            "SELECT * FROM logistics_trips WHERE trip_id = $1 AND workspace_id = $2 FOR UPDATE",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "line_of_workspace",
        sites: 1,
        tests: &["web_and_discord_confirmations_share_one_state"],
        ran: &[
            "SELECT * FROM logistics_lines WHERE line_id = $1 AND workspace_id = $2",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "line_row",
        sites: 1,
        tests: &["removing_a_line_frees_its_capacity_and_a_hold_in_use_cannot_be_removed"],
        ran: &[
            "SELECT * FROM logistics_lines WHERE line_id = $1 AND trip_id = $2 AND workspace_id = $3",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "lines",
        sites: 1,
        tests: &["removing_a_line_frees_its_capacity_and_a_hold_in_use_cannot_be_removed"],
        ran: &[
            "SELECT * FROM logistics_lines WHERE trip_id = $1 AND workspace_id = $2 ORDER BY created_at, line_id COLLATE \"C\"",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "set_counter",
        sites: 1,
        tests: &["collecting_an_outbound_line_consumes_its_reservation_once"],
        ran: &[
            "UPDATE logistics_lines SET collected = $1, updated_at = $2 WHERE line_id = $3 AND workspace_id = $4 AND collected = $5",
            "UPDATE logistics_lines SET delivered = $1, updated_at = $2 WHERE line_id = $3 AND workspace_id = $4 AND delivered = $5",
            "UPDATE logistics_lines SET returned = $1, updated_at = $2 WHERE line_id = $3 AND workspace_id = $4 AND returned = $5",
            "UPDATE logistics_lines SET lost = $1, updated_at = $2 WHERE line_id = $3 AND workspace_id = $4 AND lost = $5",
        ],
    },
    Dynamic {
        file: "modules/logistics/src/store.rs",
        function: "trip_rows",
        sites: 1,
        tests: &["another_workspace_cannot_see_or_change_a_trip"],
        ran: &[
            "SELECT * FROM logistics_trips WHERE workspace_id = $1 ORDER BY updated_at DESC, trip_id",
        ],
    },
    Dynamic {
        file: "modules/market-alerts/src/erase.rs",
        function: "delete_owner",
        sites: 1,
        tests: &["erase_user_removes_alerts_events_and_notifications_of_only_that_user"],
        ran: &[
            "SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1 ORDER BY alert_id FOR UPDATE",
            "DELETE FROM market_alerts_notifications WHERE event_id IN (SELECT event_id FROM market_alerts_events WHERE alert_id IN (SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1))",
            "DELETE FROM market_alerts_events WHERE alert_id IN (SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1)",
            "DELETE FROM market_alerts_alerts WHERE owner_id = $1",
        ],
    },
    Dynamic {
        file: "modules/market-alerts/src/store.rs",
        function: "active_for_market",
        sites: 1,
        tests: &["price_alert_triggers_once_per_crossing_with_cooldown"],
        ran: &[
            "SELECT * FROM market_alerts_alerts WHERE region_id = $1 AND type_id = $2 AND status = $3 ORDER BY alert_id",
        ],
    },
    Dynamic {
        file: "modules/market-alerts/src/store.rs",
        function: "all_active",
        sites: 1,
        tests: &["reconcile_repairs_demand_after_a_crash_between_the_two_commits"],
        ran: &[
            "SELECT * FROM market_alerts_alerts WHERE status = $1 ORDER BY alert_id",
        ],
    },
    Dynamic {
        file: "modules/market-alerts/src/store.rs",
        function: "by_owner",
        sites: 1,
        tests: &["other_users_cannot_see_or_change_an_alert"],
        ran: &[
            "SELECT * FROM market_alerts_alerts WHERE owner_id = $1 AND status <> $2 ORDER BY alert_id",
        ],
    },
    Dynamic {
        file: "modules/market-alerts/src/store.rs",
        function: "get",
        sites: 1,
        tests: &["pause_resume_and_delete_follow_the_lifecycle_and_the_demand"],
        ran: &[
            "SELECT * FROM market_alerts_alerts WHERE alert_id = $1 ORDER BY alert_id",
        ],
    },
    Dynamic {
        file: "modules/market-data/src/postgres/catalog.rs",
        function: "replace",
        sites: 1,
        tests: &["reimport_replaces_rows"],
        ran: &[
            "DELETE FROM market_data_types",
            "DELETE FROM market_data_regions",
            "DELETE FROM market_data_stations",
            "INSERT INTO market_data_types (type_id, name, name_lower, market_group_id, marketable, volume_micro_m3, category_id) VALUES ($1, $2, $3, $4, $5, $6, $7)",
            "INSERT INTO market_data_regions (region_id, name, name_lower) VALUES ($1, $2, $3)",
            "INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, $2, $3, $4)",
        ],
    },
    Dynamic {
        file: "modules/market-data/src/postgres/subscriptions.rs",
        function: "lock_creation",
        sites: 1,
        tests: &["reconcile_waits_for_a_hold_that_is_still_creating_a_subscription"],
        ran: &[
            "SELECT pg_advisory_xact_lock(hashtextextended($1, $2))",
            "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, $2))",
        ],
    },
];

struct Found {
    file: String,
    function: String,
    /// `Some` for a literal, `None` for a statement built at run time.
    sql: Option<String>,
    /// A literal found in the body of a function that builds statements at run time, not a call
    /// argument.
    from_set: bool,
    /// For a statement built at run time: the string literals of its function, which hold the
    /// fragments the statement is assembled from.
    literals: Vec<String>,
}

/// The function being visited: its name, whether it builds a statement at run time and the
/// string literals in its body.
struct Frame {
    name: String,
    dynamic: bool,
    literals: Vec<String>,
    /// Indices into the output of the run-time-built statements found in this function.
    dynamic_sites: Vec<usize>,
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
            dynamic_sites: Vec::new(),
        });
    }

    /// Leaves a function. When it picks its statement at run time from fixed literals (a `match`,
    /// an array), those literals are checked too: they are the whole set the function can run.
    fn leave(&mut self) {
        let frame = self.frames.pop().expect("frame");
        for &site in &frame.dynamic_sites {
            self.out[site].literals.clone_from(&frame.literals);
        }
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
                    literals: Vec::new(),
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
                    if sql.is_none() {
                        frame.dynamic_sites.push(self.out.len());
                    }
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
                    literals: Vec::new(),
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
        .map(|d| ((d.file.to_owned(), d.function.to_owned()), d.sites))
        .collect();
    assert_eq!(
        actual, listed,
        "runtime-built SQL changed: update DYNAMIC (and name the test that executes it)"
    );
    let sources = all_test_names();
    for Dynamic {
        file,
        function,
        tests,
        ran,
        ..
    } in DYNAMIC
    {
        assert!(!tests.is_empty(), "{file}::{function} has no covering test");
        assert!(
            !ran.is_empty(),
            "{file}::{function} names no executed statement"
        );
        for t in *tests {
            assert!(
                sources.contains(&format!("fn {t}(")),
                "{file}::{function}: covering test {t} does not exist"
            );
        }
    }
}

/// `pattern` matches `text` when `text` starts with the part before the first `*`, ends with the
/// part after the last one and holds the parts between them in order.
fn glob(pattern: &str, text: &str) -> bool {
    let parts: Vec<&str> = pattern.split('*').collect();
    let (first, last) = (parts[0], parts[parts.len() - 1]);
    if parts.len() == 1 {
        return text == pattern;
    }
    if text.len() < first.len() + last.len() || !text.starts_with(first) || !text.ends_with(last) {
        return false;
    }
    let end = text.len() - last.len();
    let mut at = first.len();
    for part in &parts[1..parts.len() - 1] {
        match text[at..end].find(part) {
            Some(i) => at += i + part.len(),
            None => return false,
        }
    }
    true
}

#[test]
fn an_executed_statement_pattern_cannot_be_satisfied_by_another_function() {
    let found = scan();
    for d in DYNAMIC {
        for pattern in d.ran {
            for f in found.iter().filter(|f| !f.from_set) {
                let Some(sql) = &f.sql else { continue };
                if f.file == d.file && f.function == d.function {
                    continue;
                }
                assert!(
                    !glob(pattern, &collapse(sql)),
                    "{}::{}: `{pattern}` also matches the literal statement of {}::{}",
                    d.file,
                    d.function,
                    f.file,
                    f.function
                );
            }
        }
    }
}

/// Run twice around the whole integration suite by `scripts/test-integration.sh`:
/// `DYNAMIC_SQL_STATS=reset` clears the server's statement statistics before it, and this test
/// without the variable checks them after it. The statements built at run time bypass the literal
/// check above, so this is what shows that each of them really ran against PostgreSQL: a covering
/// test that no longer calls its function, or is compiled out, leaves its statement unexecuted
/// and fails here. Needs a disposable server started with
/// `-c shared_preload_libraries=pg_stat_statements -c pg_stat_statements.max=200000
/// -c pg_stat_statements.track_utility=off` (every test database adds its own entries; the
/// statistics outlive the dropped databases). It never runs by itself in a plain `cargo test`.
#[tokio::test]
#[ignore = "run by scripts/test-integration.sh after the whole suite"]
async fn dynamic_statements_ran_in_the_suite() {
    let url = std::env::var("TEST_POSTGRES_URL").expect("set TEST_POSTGRES_URL");
    let mut conn = PgConnection::connect(&url).await.unwrap();
    sqlx::query("CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
        .execute(&mut conn)
        .await
        .expect("pg_stat_statements is not available: start the server with `-c shared_preload_libraries=pg_stat_statements`");
    if std::env::var("DYNAMIC_SQL_STATS").is_ok_and(|v| v == "reset") {
        sqlx::query("SELECT pg_stat_statements_reset()")
            .execute(&mut conn)
            .await
            .unwrap();
        return;
    }
    let dealloc: i64 = sqlx::query_scalar("SELECT dealloc FROM pg_stat_statements_info")
        .fetch_one(&mut conn)
        .await
        .unwrap();
    assert_eq!(
        dealloc, 0,
        "pg_stat_statements evicted {dealloc} entries, so absence proves nothing: raise \
         pg_stat_statements.max"
    );
    let executed: Vec<String> = sqlx::query_scalar(
        "SELECT regexp_replace(query, '\\s+', ' ', 'g') FROM pg_stat_statements",
    )
    .fetch_all(&mut conn)
    .await
    .unwrap();
    assert!(
        executed.len() > 100,
        "only {} statements were recorded: was the statistics reset before the suite and did the \
         suite run?",
        executed.len()
    );
    let mut missing = Vec::new();
    for d in DYNAMIC {
        for pattern in d.ran {
            if !executed.iter().any(|q| glob(pattern, q)) {
                missing.push(format!("{}::{}: {pattern}", d.file, d.function));
            }
        }
    }
    assert!(
        missing.is_empty(),
        "{} runtime-built statements did not run during the suite (covering tests: see DYNAMIC):\n{}",
        missing.len(),
        missing.join("\n")
    );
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
