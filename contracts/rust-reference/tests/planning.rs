#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Runs the shared planner rule cases (`contracts/cases/planning-rules`) against the Rust L02
//! reference: the exact split of a need into stock, forecast and purchase, goals competing for
//! one pool, received goods that are never counted twice, recipe cycles and the exportable surplus.
mod common;

use std::collections::{HashMap, HashSet};

use common::{load, text, u64_of};
use kernel::{EveCharacterId, GroupKey, LinePolicy, StockSource, TypeId, UnixMillis};
use planning::rules::{self, Forecast, GoalInput, LineInput, Pools};
use serde_json::Value;

const CHARACTER: u64 = 1;

fn type_id(v: &Value, key: &str) -> TypeId {
    TypeId::new(u32::try_from(u64_of(v, key)).unwrap())
}

fn source() -> StockSource {
    StockSource::Character(EveCharacterId::new(CHARACTER))
}

fn group(location_id: u64, t: TypeId) -> GroupKey {
    GroupKey {
        source: source(),
        location_id,
        type_id: t,
    }
}

fn policy(v: &Value) -> LinePolicy {
    match text(v, "policy") {
        "wait" => LinePolicy::Wait,
        "buy" => LinePolicy::Buy,
        other => panic!("policy {other}"),
    }
}

fn due(v: &Value) -> Option<UnixMillis> {
    v.as_i64().map(UnixMillis)
}

#[test]
fn partition_cases() {
    for c in load("planning-rules/rules.json")["partition"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let mut pools = Pools::default();
        for s in c["stock"].as_array().unwrap() {
            pools.stock.insert(
                group(u64_of(s, "location_id"), type_id(s, "type_id")),
                u64_of(s, "available"),
            );
        }
        for f in c["forecast"].as_array().unwrap() {
            pools.forecast.insert(
                type_id(f, "type_id"),
                Forecast {
                    amount: u64_of(f, "amount"),
                    until: due(&f["until"]),
                },
            );
        }
        for g in c["goals"].as_array().unwrap() {
            let goal = GoalInput {
                id: text(g, "id").to_owned(),
                source: source(),
                location_id: u64_of(g, "location_id"),
                consumed: g["consumed"].as_bool().unwrap(),
                lines: g["lines"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|l| LineInput {
                        line_no: u32::try_from(u64_of(l, "line_no")).unwrap(),
                        type_id: type_id(l, "type_id"),
                        quantity: u64_of(l, "quantity"),
                        policy: policy(l),
                        received: u64_of(l, "received"),
                        reserved_by_plan: u64_of(l, "reserved_by_plan"),
                        blocked: l["blocked"].as_bool().unwrap(),
                    })
                    .collect(),
            };
            let got = rules::partition(&mut pools, &goal);
            let want = g["expected"].as_array().unwrap();
            assert_eq!(got.len(), want.len(), "{name}/{}", goal.id);
            for (p, w) in got.iter().zip(want) {
                let at = format!("{name}/{}/line {}", goal.id, p.line_no);
                assert_eq!(u64::from(p.line_no), u64_of(w, "line_no"), "{at}");
                assert_eq!(p.needed_now, u64_of(w, "needed_now"), "{at} needed_now");
                assert_eq!(
                    p.expected_locally,
                    u64_of(w, "expected_locally"),
                    "{at} expected_locally"
                );
                assert_eq!(
                    p.still_to_buy,
                    u64_of(w, "still_to_buy"),
                    "{at} still_to_buy"
                );
                assert_eq!(p.due_at, due(&w["due_at"]), "{at} due_at");
            }
        }
        for s in c["stock_after"].as_array().unwrap() {
            let key = group(u64_of(s, "location_id"), type_id(s, "type_id"));
            assert_eq!(
                pools.stock[&key],
                u64_of(s, "available"),
                "{name} stock_after"
            );
        }
        for f in c["forecast_after"].as_array().unwrap() {
            assert_eq!(
                pools.forecast[&type_id(f, "type_id")].amount,
                u64_of(f, "amount"),
                "{name} forecast_after"
            );
        }
    }
}

#[test]
fn cycle_cases() {
    for c in load("planning-rules/rules.json")["creates_cycle"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let mut edges: HashMap<TypeId, Vec<TypeId>> = HashMap::new();
        for e in c["edges"].as_array().unwrap() {
            let inputs = e["inputs"]
                .as_array()
                .unwrap()
                .iter()
                .map(|t| TypeId::new(u32::try_from(t.as_u64().unwrap()).unwrap()));
            edges
                .entry(type_id(e, "product"))
                .or_default()
                .extend(inputs);
        }
        assert_eq!(
            rules::creates_cycle(&edges, type_id(c, "start")),
            c["expected"].as_bool().unwrap(),
            "{name}"
        );
    }
}

#[test]
fn export_limit_cases() {
    let mut names = HashSet::new();
    for c in load("planning-rules/rules.json")["export_limit"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        assert!(names.insert(name), "duplicate case {name}");
        assert_eq!(
            rules::export_limit(
                c["delivered"].as_u64(),
                u64_of(c, "units"),
                u64_of(c, "exported")
            ),
            u64_of(c, "expected"),
            "{name}"
        );
    }
}
