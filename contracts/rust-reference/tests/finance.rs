//! Runs the shared finance cases (`contracts/cases/finance-settlement`, `finance-wallet`) against
//! the Rust L02 module. The settlement and reconciliation cases are pure; the wallet scenarios need
//! `TEST_POSTGRES_URL` (a disposable server), like every database test of this repository.
#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use common::{load, text, u64_of};
use finance::{
    rows, settle, Category, FinanceError, JournalKind, JournalRow, Lot, LotRow, NewLot, NewSale,
    Origin, PgFinanceStore, Reason, Sale, SaleRow, SaleStatus, Snapshot, WalletCommit,
    WalletJournal, WalletTransaction,
};
use kernel::{EveCharacterId, UnixMillis, WorkspaceId};
use platform_storage::testing::TestDb;
use serde_json::{json, Value};

fn int(v: &Value, key: &str) -> i64 {
    text(v, key).parse().unwrap()
}

fn opt_int(v: &Value, key: &str) -> Option<i64> {
    v[key].as_str().map(|t| t.parse().unwrap())
}

#[test]
fn settlement_cases() {
    let file = load("finance-settlement/settlement.json");
    for c in file["settle"].as_array().unwrap() {
        let name = text(c, "name");
        let lots: Vec<LotRow> = c["lots"]
            .as_array()
            .unwrap()
            .iter()
            .map(|l| LotRow {
                id: text(l, "id").into(),
                type_id: u64_of(l, "type_id").try_into().unwrap(),
                quantity: u64_of(l, "quantity"),
                unit_cost: opt_int(l, "unit_cost"),
                fees: int(l, "fees"),
                acquired_at: int(l, "acquired_at"),
            })
            .collect();
        let sales: Vec<SaleRow> = c["sales"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| SaleRow {
                id: text(s, "id").into(),
                type_id: u64_of(s, "type_id").try_into().unwrap(),
                quantity: u64_of(s, "quantity"),
                unit_price: int(s, "unit_price"),
                fees: opt_int(s, "fees"),
                journal_mismatch: s["journal_mismatch"].as_bool().unwrap(),
                sold_at: int(s, "sold_at"),
            })
            .collect();
        let got = settle(&lots, &sales);
        let want = c["sales_expected"].as_array().unwrap();
        assert_eq!(got.sales.len(), want.len(), "{name}");
        for (g, w) in got.sales.iter().zip(want) {
            let (status, reason, profit) = match g.status {
                SaleStatus::Realized { profit } => ("realized", None, Some(profit.to_string())),
                SaleStatus::Unresolved(r) => (
                    "unresolved",
                    Some(match r {
                        Reason::JournalMismatch => "journal_mismatch",
                        Reason::BasisUnknown => "basis_unknown",
                        Reason::FeesUnreconciled => "fees_unreconciled",
                    }),
                    None,
                ),
            };
            assert_eq!(text(w, "id"), g.id, "{name}");
            assert_eq!(text(w, "status"), status, "{name} {}", g.id);
            assert_eq!(w["reason"].as_str(), reason, "{name} {}", g.id);
            assert_eq!(w["profit"].as_str(), profit.as_deref(), "{name} {}", g.id);
            assert_eq!(text(w, "gross"), g.gross.to_string(), "{name} {}", g.id);
            assert_eq!(text(w, "basis"), g.basis.to_string(), "{name} {}", g.id);
            assert_eq!(u64_of(w, "unknown_quantity"), g.unknown_quantity, "{name}");
        }
        let want_unsold = c["unsold"].as_array().unwrap();
        assert_eq!(got.unsold.len(), want_unsold.len(), "{name}");
        for (g, w) in got.unsold.iter().zip(want_unsold) {
            assert_eq!(text(w, "lot_id"), g.lot_id, "{name}");
            assert_eq!(u64_of(w, "remaining"), g.remaining, "{name}");
            assert_eq!(text(w, "basis"), g.basis.to_string(), "{name}");
            assert_eq!(w["cost_known"].as_bool().unwrap(), g.cost_known, "{name}");
        }
        assert_eq!(
            text(c, "realized_total"),
            got.realized_total.to_string(),
            "{name}"
        );
        assert_eq!(
            text(c, "unresolved_gross"),
            got.unresolved_gross.to_string(),
            "{name}"
        );
    }
}

fn character(v: &Value, key: &str) -> Option<EveCharacterId> {
    v[key]
        .as_str()
        .map(|t| EveCharacterId::new(t.parse().unwrap()))
}

fn journal_kind(t: &str) -> JournalKind {
    JournalKind::parse(t).unwrap()
}

#[test]
fn reconciliation_cases() {
    let file = load("finance-settlement/settlement.json");
    for c in file["reconcile"].as_array().unwrap() {
        let name = text(c, "name");
        let snap = Snapshot {
            lots: c["lots"]
                .as_array()
                .unwrap()
                .iter()
                .map(|l| Lot {
                    id: text(l, "id").into(),
                    origin: Origin::parse(text(l, "origin")).unwrap(),
                    adopted: false,
                    character: character(l, "character_id"),
                    source_ref: opt_int(l, "source_ref").map(|v| v as u64),
                    type_id: u64_of(l, "type_id").try_into().unwrap(),
                    quantity: u64_of(l, "quantity"),
                    unit_cost: opt_int(l, "unit_cost"),
                    fees: int(l, "fees"),
                    location_id: None,
                    acquired_at: UnixMillis(int(l, "acquired_at")),
                    category: Category::Unclassified,
                    note: String::new(),
                    version: 1,
                    author: "x".into(),
                })
                .collect(),
            sales: c["sales"]
                .as_array()
                .unwrap()
                .iter()
                .map(|s| Sale {
                    id: text(s, "id").into(),
                    origin: Origin::parse(text(s, "origin")).unwrap(),
                    adopted: false,
                    character: character(s, "character_id"),
                    source_ref: opt_int(s, "source_ref").map(|v| v as u64),
                    journal_ref: opt_int(s, "journal_ref").map(|v| v as u64),
                    type_id: u64_of(s, "type_id").try_into().unwrap(),
                    quantity: u64_of(s, "quantity"),
                    unit_price: int(s, "unit_price"),
                    fees_manual: opt_int(s, "fees_manual"),
                    fees_author: None,
                    fees_at: None,
                    location_id: None,
                    sold_at: UnixMillis(10),
                    category: Category::Unclassified,
                    note: String::new(),
                    version: 1,
                    author: "x".into(),
                })
                .collect(),
            journal: c["journal"]
                .as_array()
                .unwrap()
                .iter()
                .map(|j| JournalRow {
                    character: character(j, "character_id").unwrap(),
                    journal_id: int(j, "journal_id") as u64,
                    kind: journal_kind(text(j, "kind")),
                    amount: int(j, "amount"),
                    context_id: opt_int(j, "context_id").map(|v| v as u64),
                    context_id_type: j["context_id_type"].as_str().map(str::to_owned),
                    entry_at: UnixMillis(10),
                })
                .collect(),
            ..Snapshot::default()
        };
        let (lots, sales) = rows(&snap);
        let want_lots = c["lots_expected"].as_array().unwrap();
        assert_eq!(lots.len(), want_lots.len(), "{name}");
        for (g, w) in lots.iter().zip(want_lots) {
            assert_eq!(text(w, "id"), g.id, "{name}");
            assert_eq!(text(w, "fees"), g.fees.to_string(), "{name}");
        }
        let want_sales = c["sales_expected"].as_array().unwrap();
        assert_eq!(sales.len(), want_sales.len(), "{name}");
        for (g, w) in sales.iter().zip(want_sales) {
            assert_eq!(text(w, "id"), g.id, "{name}");
            assert_eq!(
                w["fees"].as_str().map(str::to_owned),
                g.fees.map(|f| f.to_string()),
                "{name}"
            );
            assert_eq!(
                w["journal_mismatch"].as_bool().unwrap(),
                g.journal_mismatch,
                "{name}"
            );
        }
    }
}

const WS_A: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const WS_B: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const TRIT: u32 = 34;
const JITA: u64 = 60_003_760;

fn ws_raw(name: &str) -> &'static str {
    if name == "a" {
        WS_A
    } else {
        WS_B
    }
}

fn ws(name: &str) -> WorkspaceId {
    ws_raw(name).parse().unwrap()
}

fn commit_of(step: &Value) -> WalletCommit {
    let tx = |t: &Value| WalletTransaction {
        transaction_id: u64_of(t, "id"),
        journal_ref_id: u64_of(t, "journal_ref"),
        type_id: t["type_id"]
            .as_u64()
            .map_or(TRIT, |v| v.try_into().unwrap()),
        quantity: t["quantity"].as_u64().unwrap_or(40),
        unit_price: opt_int(t, "unit_price").unwrap_or(800),
        is_buy: t["is_buy"].as_bool().unwrap(),
        location_id: JITA,
        date: UnixMillis(int(t, "at")),
    };
    let jr = |j: &Value| WalletJournal {
        journal_id: u64_of(j, "id"),
        kind: journal_kind(text(j, "kind")),
        amount: int(j, "amount"),
        context_id: j["context"].as_u64(),
        context_id_type: j["context"]
            .as_u64()
            .map(|_| "market_transaction_id".to_owned()),
        date: UnixMillis(int(step, "now") - 86_400_000),
    };
    WalletCommit {
        workspace: ws(text(step, "workspace")),
        character: character(step, "character").unwrap(),
        now: UnixMillis(int(step, "now")),
        observed_at: Some(UnixMillis(int(step, "now") - 5_000)),
        skipped_invalid: 0,
        skipped_other: 0,
        transactions: step["transactions"]
            .as_array()
            .unwrap()
            .iter()
            .map(tx)
            .collect(),
        journal: step["journal"].as_array().unwrap().iter().map(jr).collect(),
    }
}

fn lot_json(l: &Lot) -> Value {
    json!({
        "origin": l.origin.as_str(), "adopted": i64::from(l.adopted),
        "character_id": l.character.map(|c| c.get().to_string()),
        "source_ref": l.source_ref.map(|v| v.to_string()),
        "category": l.category.as_str(), "fees": l.fees.to_string(),
        "unit_cost": l.unit_cost.map(|v| v.to_string()), "quantity": l.quantity,
        "at": l.acquired_at.as_i64().to_string(),
    })
}

fn sale_json(s: &Sale) -> Value {
    json!({
        "origin": s.origin.as_str(), "adopted": i64::from(s.adopted),
        "character_id": s.character.map(|c| c.get().to_string()),
        "source_ref": s.source_ref.map(|v| v.to_string()),
        "journal_ref": s.journal_ref.map(|v| v.to_string()),
        "category": s.category.as_str(), "fees_manual": s.fees_manual.map(|v| v.to_string()),
        "unit_price": s.unit_price.to_string(), "quantity": s.quantity,
        "at": s.sold_at.as_i64().to_string(),
    })
}

fn canon(list: Vec<Value>) -> Vec<String> {
    let mut out: Vec<String> = list.iter().map(Value::to_string).collect();
    out.sort();
    out
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn wallet_scenarios() {
    let file = load("finance-wallet/scenarios.json");
    for sc in file["scenarios"].as_array().unwrap() {
        let name = text(sc, "name");
        let t = TestDb::migrated().await;
        for w in [WS_A, WS_B] {
            sqlx::query("INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)")
                .bind(w)
                .execute(t.db.pool())
                .await
                .unwrap();
        }
        let store = PgFinanceStore::new(t.db.clone());
        let now = UnixMillis(1_000 * 86_400_000);
        for step in sc["steps"].as_array().unwrap() {
            match text(step, "op") {
                "add_lot" => {
                    store
                        .add_lot(&NewLot {
                            workspace: ws(text(step, "workspace")),
                            character: None,
                            type_id: TRIT,
                            quantity: u64_of(step, "quantity"),
                            unit_cost: opt_int(step, "unit_cost"),
                            fees: int(step, "fees"),
                            location_id: Some(JITA),
                            acquired_at: UnixMillis(int(step, "at")),
                            category: Category::Unclassified,
                            note: String::new(),
                            author: "pilot".into(),
                            now,
                        })
                        .await
                        .unwrap();
                }
                "add_sale" => {
                    store
                        .add_sale(&NewSale {
                            workspace: ws(text(step, "workspace")),
                            character: None,
                            type_id: TRIT,
                            quantity: u64_of(step, "quantity"),
                            unit_price: int(step, "unit_price"),
                            fees: opt_int(step, "fees"),
                            location_id: Some(JITA),
                            sold_at: UnixMillis(int(step, "at")),
                            category: Category::parse(text(step, "category")).unwrap(),
                            note: String::new(),
                            author: "pilot".into(),
                            now,
                        })
                        .await
                        .unwrap();
                }
                "commit" => {
                    let got = store.commit_wallet(&commit_of(step)).await;
                    match (step["error"].as_str(), got) {
                        (None, Ok(r)) => {
                            let have = [
                                r.lots_new,
                                r.sales_new,
                                r.journal_new,
                                r.duplicates,
                                r.adopted,
                            ];
                            let want: Vec<u32> = [
                                "lots_new",
                                "sales_new",
                                "journal_new",
                                "duplicates",
                                "adopted",
                            ]
                            .iter()
                            .map(|k| u64_of(&step["expect"], k).try_into().unwrap())
                            .collect();
                            assert_eq!(have.to_vec(), want, "{name}: {step}");
                        }
                        (Some("not_found"), Err(FinanceError::NotFound))
                        | (Some("invalid"), Err(FinanceError::Invalid(_))) => {}
                        (want, got) => panic!("{name}: wanted {want:?}, got {got:?}"),
                    }
                }
                "purge" => {
                    store
                        .purge_character(
                            &ws(text(step, "workspace")),
                            character(step, "character").unwrap(),
                        )
                        .await
                        .unwrap();
                }
                "erase" => {
                    store
                        .erase_workspace(&ws(text(step, "workspace")))
                        .await
                        .unwrap();
                }
                "delete_workspace" => {
                    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
                        .bind(ws_raw(text(step, "workspace")))
                        .execute(t.db.pool())
                        .await
                        .unwrap();
                }
                "fill_sales" => {
                    sqlx::query(
                        "INSERT INTO finance_sales (sale_id, workspace_id, origin, type_id, quantity, unit_price,
                             sold_at, version, author, created_at, updated_at)
                         SELECT lpad(to_hex(n), 32, '0'), $1, 'manual', 34, 1, 1, 0, 1, 'pilot', 0, 0
                         FROM generate_series(1, $2) AS n",
                    )
                    .bind(ws_raw(text(step, "workspace")))
                    .bind(i64::try_from(u64_of(step, "count")).unwrap())
                    .execute(t.db.pool())
                    .await
                    .unwrap();
                }
                other => panic!("{name}: unknown step {other}"),
            }
        }
        for (w, want) in sc["final"].as_object().unwrap() {
            let snap = store.snapshot(&ws(w)).await.unwrap();
            assert_eq!(
                canon(snap.lots.iter().map(lot_json).collect()),
                canon(want["lots"].as_array().unwrap().clone()),
                "{name}: lots of {w}"
            );
            match want["sales"].as_str() {
                Some(count) => assert_eq!(
                    snap.sales.len(),
                    count
                        .strip_prefix("count:")
                        .unwrap()
                        .parse::<usize>()
                        .unwrap(),
                    "{name}"
                ),
                None => assert_eq!(
                    canon(snap.sales.iter().map(sale_json).collect()),
                    canon(want["sales"].as_array().unwrap().clone()),
                    "{name}: sales of {w}"
                ),
            }
            assert_eq!(
                snap.journal.len() as u64,
                u64_of(want, "journal"),
                "{name}: journal of {w}"
            );
            assert_eq!(
                snap.sources.len() as u64,
                u64_of(want, "sources"),
                "{name}: sources of {w}"
            );
        }
    }
}
