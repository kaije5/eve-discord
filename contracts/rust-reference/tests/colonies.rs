#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Runs the shared colony cases (`contracts/cases/colonies-*`) against the Rust L02 reference:
//! forecasts and flags, reminder timing and the bounds of a pickup proposal.
mod common;

use std::sync::Arc;
use std::time::Duration;

use colonies::model::{Extractor, Pin, Role, Route};
use colonies::rules::{analyze, reminder_state, ReminderState};
use colonies::{ColoniesService, ColoniesStore, Layout, SchematicBook};
use common::{load, ms, text, u64_of};
use kernel::{
    Basis, ColoniesConsole as _, ColonyError, ColonyFlag, EveCharacterId, ExpectedKind,
    ManualClock, TypeId, UnixMillis, WorkspaceId,
};
use platform_storage::testing::TestDb;
use serde_json::Value;

const CHARACTER: u64 = 2_112_625_428;
const PLANET: u64 = 40_000_001;
const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";

fn type_id(v: &Value, key: &str) -> TypeId {
    TypeId::new(u64_of(v, key).try_into().unwrap())
}

fn num(v: &Value, key: &str) -> u64 {
    text(v, key).parse().unwrap()
}

fn optional_ms(v: &Value, key: &str) -> Option<UnixMillis> {
    v[key].as_str().map(|s| UnixMillis(s.parse().unwrap()))
}

fn contents(v: &Value) -> Option<Vec<(TypeId, u64)>> {
    v["contents"].as_array().map(|list| {
        list.iter()
            .map(|s| (type_id(s, "type_id"), num(s, "amount")))
            .collect()
    })
}

fn pin(v: &Value) -> Pin {
    let role = match text(v, "role") {
        "extractor" => {
            let e = &v["extractor"];
            Role::Extractor(Extractor {
                product: e["product_type_id"]
                    .as_u64()
                    .map(|t| TypeId::new(t.try_into().unwrap())),
                cycle_secs: u64_of(e, "cycle_secs"),
                qty_per_cycle: num(e, "qty_per_cycle"),
                heads: u64_of(e, "heads").try_into().unwrap(),
                install: optional_ms(e, "install_unix_ms"),
                expiry: optional_ms(e, "expiry_unix_ms"),
            })
        }
        "factory" => Role::Factory {
            schematic_id: v["schematic_id"].as_u64().map(|s| s.try_into().unwrap()),
        },
        _ => Role::Other,
    };
    Pin {
        pin_id: num(v, "pin_id"),
        type_id: type_id(v, "type_id"),
        role,
        contents: contents(v),
    }
}

fn layout(v: &Value) -> Layout {
    Layout {
        character: EveCharacterId::new(CHARACTER),
        planet_id: PLANET,
        planet_type: "barren".into(),
        solar_system_id: 30_000_001,
        upgrade_level: 4,
        last_update: UnixMillis(ms(v, "last_update_unix_ms")),
        pins: v["pins"].as_array().unwrap().iter().map(pin).collect(),
        routes: v["routes"]
            .as_array()
            .unwrap()
            .iter()
            .map(|r| Route {
                route_id: num(r, "route_id"),
                source: num(r, "source"),
                destination: num(r, "destination"),
                content_type: type_id(r, "content_type_id"),
                quantity: num(r, "quantity"),
            })
            .collect(),
    }
}

/// The schematics file the operator would supply, rewritten from the case's wire form.
fn book(v: &Value) -> SchematicBook {
    if v.is_null() {
        return SchematicBook::default();
    }
    let number = |x: &Value| x.as_str().unwrap().parse::<u64>().unwrap();
    let stack = |s: &Value| serde_json::json!({"type_id": s["type_id"], "quantity": number(&s["quantity"])});
    let schematics: Vec<Value> = v["schematics"]
        .as_array()
        .unwrap()
        .iter()
        .map(|s| {
            serde_json::json!({
                "schematic_id": s["schematic_id"], "cycle_secs": s["cycle_secs"],
                "inputs": s["inputs"].as_array().unwrap().iter().map(stack).collect::<Vec<_>>(),
                "output": stack(&s["output"]),
            })
        })
        .collect();
    SchematicBook::from_json(
        &serde_json::json!({"version": v["version"], "schematics": schematics}).to_string(),
    )
    .unwrap()
}

fn flag_json(f: &ColonyFlag) -> Value {
    match f {
        ColonyFlag::UnroutedExtractor => serde_json::json!({"kind": "unrouted_extractor"}),
        ColonyFlag::MissingInput(t) => {
            serde_json::json!({"kind": "missing_input", "type_id": t.get()})
        }
        ColonyFlag::UnknownRecipe => serde_json::json!({"kind": "unknown_recipe"}),
        ColonyFlag::StorageUncertain => serde_json::json!({"kind": "storage_uncertain"}),
        ColonyFlag::StaleLayout => serde_json::json!({"kind": "stale_layout"}),
        ColonyFlag::ExtractorExpired => serde_json::json!({"kind": "extractor_expired"}),
    }
}

#[test]
fn shared_forecast_cases() {
    let file = load("colonies-forecast/forecasts.json");
    let cases = file["cases"].as_array().unwrap();
    assert!(!cases.is_empty());
    for case in cases {
        let name = text(case, "name");
        let now = UnixMillis(ms(case, "now_unix_ms"));
        let stale = Duration::from_millis(u64_of(case, "stale_after_ms"));
        let got = analyze(&layout(&case["layout"]), &book(&case["book"]), now, stale);
        let flags: Vec<Value> = got.flags.iter().map(flag_json).collect();
        let forecasts: Vec<Value> = got
            .forecasts
            .iter()
            .map(|f| {
                serde_json::json!({
                    "pin_id": f.pin_id.to_string(),
                    "type_id": f.type_id.get(),
                    "kind": match f.kind { ExpectedKind::Extraction => "extraction", ExpectedKind::Production => "production" },
                    "amount": f.amount.to_string(),
                    "until_unix_ms": f.until.map(|u| u.as_i64().to_string()),
                })
            })
            .collect();
        assert_eq!(
            Value::Array(flags),
            case["expected"]["flags"],
            "{name}: flags"
        );
        assert_eq!(
            Value::Array(forecasts),
            case["expected"]["forecasts"],
            "{name}: forecasts"
        );
    }
}

#[test]
fn shared_reminder_cases() {
    let file = load("colonies-reminders/states.json");
    let now = UnixMillis(1_800_000_000_000);
    for case in file["cases"].as_array().unwrap() {
        let name = text(case, "name");
        let lead = Duration::from_secs(u64_of(case, "lead_secs"));
        let left = case["expiry_in_ms"].as_i64().unwrap();
        let got = match reminder_state(lead, UnixMillis(now.as_i64() + left), now) {
            ReminderState::NotYet => "not_yet",
            ReminderState::Due => "due",
            ReminderState::Lapsed => "lapsed",
        };
        assert_eq!(got, text(case, "expected"), "{name}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn shared_pickup_bound_cases() {
    let file = load("colonies-pickups/bounds.json");
    let w: WorkspaceId = WS.parse().unwrap();
    let character = EveCharacterId::new(CHARACTER);
    for case in file["cases"].as_array().unwrap() {
        let name = text(case, "name");
        let t = TestDb::migrated().await;
        sqlx::query("INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)")
            .bind(WS)
            .execute(t.db.pool())
            .await
            .unwrap();
        let now = UnixMillis(ms(case, "now_unix_ms"));
        let store = ColoniesStore::new(t.db.clone());
        store
            .commit_layouts(&w, character, &[layout(&case["layout"])], now, now)
            .await
            .unwrap();
        let service = ColoniesService::new(
            store,
            Arc::new(book(&case["book"])),
            Arc::new(ManualClock::new(now)),
            true,
            Duration::from_millis(u64_of(case, "stale_after_ms")),
        );
        let got = service
            .propose_pickup(
                &w,
                character,
                PLANET,
                type_id(case, "type_id"),
                num(case, "quantity"),
            )
            .await;
        let got = match got {
            Ok(p) if p.proposed.basis == Basis::Observed => "observed",
            Ok(p) if p.proposed.basis == Basis::Assumed => "assumed",
            Ok(_) => "unknown",
            Err(ColonyError::Invalid) => "invalid",
            Err(e) => panic!("{name}: {e}"),
        };
        assert_eq!(got, text(case, "expected"), "{name}");
    }
}
