#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use common::{load, ms, text, u64_of};
use kernel::{EveCharacterId, GroupKey, StockSource, TypeId, UnixMillis};
use serde_json::Value;

pub fn group(v: &Value) -> GroupKey {
    let source = match text(v, "source") {
        "manual" => StockSource::Manual,
        other => StockSource::Character(EveCharacterId::new(
            other.strip_prefix("character:").unwrap().parse().unwrap(),
        )),
    };
    GroupKey {
        source,
        location_id: text(v, "location_id").parse().unwrap(),
        type_id: TypeId::new(u64_of(v, "type_id").try_into().unwrap()),
    }
}

#[test]
fn shared_availability_cases() {
    let file = load("inventory-availability/availability.json");
    let cases = file["cases"].as_array().unwrap();
    assert!(!cases.is_empty());
    for case in cases {
        let name = text(case, "name");
        let states: Vec<_> = case["groups"]
            .as_array()
            .unwrap()
            .iter()
            .map(|g| inventory::GroupState {
                key: group(&g["group"]),
                eligible: u64_of(g, "eligible"),
                observed_at: UnixMillis(ms(g, "observed_at_unix_ms")),
                active_reserved: u64_of(g, "active_reserved"),
                consumed_pending: u64_of(g, "consumed_pending"),
            })
            .collect();
        let rows = inventory::compute(states, u64_of(case, "floor"));
        let expected = case["expected"].as_array().unwrap();
        assert_eq!(rows.len(), expected.len(), "{name}");
        for want in expected {
            let key = group(&want["group"]);
            let (_, got) = rows
                .iter()
                .find(|(k, _)| *k == key)
                .unwrap_or_else(|| panic!("{name}: no row"));
            let got = [
                got.eligible,
                got.reserved,
                got.floor,
                got.available,
                got.deficit,
            ];
            let wanted =
                ["eligible", "reserved", "floor", "available", "deficit"].map(|k| u64_of(want, k));
            assert_eq!(got, wanted, "{name}");
        }
    }
}
