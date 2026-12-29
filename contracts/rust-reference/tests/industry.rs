#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Runs the shared industry rule cases (`contracts/cases/industry-rules`) against the Rust L02
//! reference: material rounding, run limits, preview comparison, job status, job time, slots,
//! estimated item value, install cost and NPC fees.
mod common;

use common::{load, text, u64_of};
use industry::rules::cost::{eiv, install_cost, CostError, CostInputs};
use industry::rules::{
    self, compare_preview, fees, job_status, material_need, time, validate_runs, RuleError, Stored,
};
use kernel::{BlueprintKind, JobStatus, PreviewDiff, PreviewLine, TypeId, UnixMillis};
use serde_json::{json, Value};

fn num(v: &Value, key: &str) -> u64 {
    text(v, key).parse().unwrap()
}

fn num_i64(v: &Value, key: &str) -> i64 {
    text(v, key).parse().unwrap()
}

fn level(v: &Value, key: &str) -> u8 {
    u64_of(v, key).try_into().unwrap()
}

fn basis_points(v: &Value, key: &str) -> Vec<u32> {
    v[key]
        .as_array()
        .unwrap()
        .iter()
        .map(|m| m.as_u64().unwrap().try_into().unwrap())
        .collect()
}

fn token(e: RuleError) -> &'static str {
    match e {
        RuleError::ZeroRuns => "zero_runs",
        RuleError::TooManyRuns => "too_many_runs",
        RuleError::RunsExceeded { .. } => "runs_exceeded",
        RuleError::BadMaterialEfficiency => "bad_material_efficiency",
        RuleError::BadModifier => "bad_modifier",
        RuleError::TooManyModifiers => "too_many_modifiers",
        RuleError::OutOfRange => "out_of_range",
    }
}

fn expect_number(case: &Value, name: &str, got: Result<u64, RuleError>) {
    match got {
        Ok(n) => assert_eq!(n.to_string(), text(case, "expected"), "{name}"),
        Err(e) => assert_eq!(token(e), text(case, "error"), "{name}"),
    }
}

#[test]
fn material_need_cases() {
    for c in load("industry-rules/rules.json")["material_need"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let got = material_need(
            num(c, "base"),
            num(c, "runs"),
            level(c, "me_level"),
            &basis_points(c, "modifiers_bp"),
        );
        expect_number(c, name, got);
    }
}

#[test]
fn run_limit_cases() {
    for c in load("industry-rules/rules.json")["validate_runs"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let kind = match text(c, "kind") {
            "original" => BlueprintKind::Original,
            _ => BlueprintKind::Copy,
        };
        let remaining = c["runs_remaining"]
            .as_str()
            .map(|s| s.parse::<u64>().unwrap());
        let got = validate_runs(
            kind,
            remaining,
            num(c, "committed_runs"),
            num(c, "requested"),
        );
        let want = &c["expected"];
        match got {
            Ok(()) => assert_eq!(want, &json!({ "ok": true }), "{name}"),
            Err(RuleError::RunsExceeded { available }) => assert_eq!(
                want,
                &json!({ "error": "runs_exceeded", "available": available.to_string() }),
                "{name}"
            ),
            Err(e) => assert_eq!(want, &json!({ "error": token(e) }), "{name}"),
        }
    }
}

fn type_id(v: &Value) -> TypeId {
    TypeId::new(v.as_str().unwrap().parse().unwrap())
}

fn quantity(v: &Value) -> u64 {
    v.as_str().unwrap().parse().unwrap()
}

fn diff_json(d: &PreviewDiff) -> Value {
    match *d {
        PreviewDiff::Match { type_id, quantity } => {
            json!({ "kind": "match", "type_id": type_id.get(), "quantity": quantity.to_string() })
        }
        PreviewDiff::Differs {
            type_id,
            ours,
            in_game,
        } => {
            json!({ "kind": "differs", "type_id": type_id.get(), "ours": ours.to_string(), "in_game": in_game.to_string() })
        }
        PreviewDiff::NotInPreview { type_id, ours } => {
            json!({ "kind": "not_in_preview", "type_id": type_id.get(), "ours": ours.to_string() })
        }
        PreviewDiff::NotInPlan { type_id, in_game } => {
            json!({ "kind": "not_in_plan", "type_id": type_id.get(), "in_game": in_game.to_string() })
        }
    }
}

#[test]
fn preview_cases() {
    for c in load("industry-rules/rules.json")["preview"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let ours: Vec<(TypeId, u64)> = c["ours"]
            .as_array()
            .unwrap()
            .iter()
            .map(|l| (type_id(&l[0]), quantity(&l[1])))
            .collect();
        let preview: Vec<PreviewLine> = c["preview"]
            .as_array()
            .unwrap()
            .iter()
            .map(|l| PreviewLine {
                type_id: type_id(&l[0]),
                in_game: quantity(&l[1]),
            })
            .collect();
        let got: Vec<Value> = compare_preview(&ours, &preview)
            .iter()
            .map(diff_json)
            .collect();
        assert_eq!(&Value::Array(got), &c["expected"], "{name}");
    }
}

#[test]
fn job_status_cases() {
    for c in load("industry-rules/rules.json")["job_status"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let stored = match text(c, "stored") {
            "reserved" => Stored::Reserved,
            "installed" => Stored::Installed,
            "delivered" => Stored::Delivered,
            _ => Stored::Cancelled,
        };
        let ends = c["ends_at"]
            .as_str()
            .map(|s| UnixMillis(s.parse().unwrap()));
        let got = job_status(stored, ends, UnixMillis(num_i64(c, "now")));
        let word = match got {
            JobStatus::Reserved => "reserved",
            JobStatus::Running => "running",
            JobStatus::Finished => "finished",
            JobStatus::Delivered => "delivered",
            JobStatus::Cancelled => "cancelled",
        };
        assert_eq!(word, text(c, "expected"), "{name}");
    }
}

#[test]
fn job_time_cases() {
    for c in load("industry-rules/rules.json")["job_seconds"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let got = time::job_seconds(
            num(c, "base_seconds"),
            level(c, "te_level"),
            &basis_points(c, "facility_bp"),
            level(c, "industry"),
            level(c, "advanced_industry"),
        );
        expect_number(c, name, got);
    }
}

#[test]
fn slot_cases() {
    for c in load("industry-rules/rules.json")["slots"]
        .as_array()
        .unwrap()
    {
        let got = time::slots(
            level(c, "mass_production"),
            level(c, "advanced_mass_production"),
        );
        assert_eq!(u64::from(got), u64_of(c, "expected"), "{}", text(c, "name"));
    }
}

#[test]
fn estimated_item_value_cases() {
    for c in load("industry-rules/rules.json")["eiv"].as_array().unwrap() {
        let name = text(c, "name");
        let lines: Vec<(u64, Option<u64>)> = c["lines"]
            .as_array()
            .unwrap()
            .iter()
            .map(|l| (quantity(&l[0]), l[1].as_str().map(|p| p.parse().unwrap())))
            .collect();
        let want = &c["expected"];
        match eiv(&lines, num(c, "runs")) {
            Ok(v) => assert_eq!(want, &json!({ "hundredths": v.to_string() }), "{name}"),
            Err(missing) => assert_eq!(want, &json!({ "missing": missing }), "{name}"),
        }
    }
}

#[test]
fn install_cost_cases() {
    for c in load("industry-rules/rules.json")["install_cost"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let inputs = CostInputs {
            cost_index_ppb: u64_of(c, "cost_index_ppb"),
            job_cost_bonus_bp: u64_of(c, "job_cost_bonus_bp").try_into().unwrap(),
            facility_tax_bp: u64_of(c, "facility_tax_bp").try_into().unwrap(),
            surcharge_bp: u64_of(c, "surcharge_bp").try_into().unwrap(),
        };
        match install_cost(text(c, "eiv_hundredths").parse().unwrap(), &inputs) {
            Ok(v) => assert_eq!(v.to_string(), text(c, "expected_hundredths"), "{name}"),
            Err(CostError::BadInput) => assert_eq!("bad_input", text(c, "error"), "{name}"),
            Err(CostError::TooLarge) => assert_eq!("too_large", text(c, "error"), "{name}"),
        }
    }
}

#[test]
fn fee_cases() {
    let all = load("industry-rules/rules.json");
    for c in all["fees"]["sales_tax"].as_array().unwrap() {
        let got = fees::sales_tax_bp(level(c, "accounting"));
        assert_eq!(
            u64::from(got),
            u64_of(c, "expected_bp"),
            "{}",
            text(c, "name")
        );
    }
    for c in all["fees"]["broker_fee"].as_array().unwrap() {
        let got = fees::broker_fee_bp(
            level(c, "broker_relations"),
            c["faction_milli"].as_i64().unwrap().try_into().unwrap(),
            c["corp_milli"].as_i64().unwrap().try_into().unwrap(),
        );
        assert_eq!(
            u64::from(got),
            u64_of(c, "expected_bp"),
            "{}",
            text(c, "name")
        );
    }
}

#[test]
fn the_caps_the_cases_assume_are_the_rules_caps() {
    assert_eq!(rules::MAX_JOB_RUNS, 1_000_000);
    assert_eq!(rules::MAX_MODIFIERS, 4);
    assert_eq!(rules::MAX_BASE_QUANTITY, 1_000_000_000);
}
