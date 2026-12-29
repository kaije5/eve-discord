#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Runs the shared trip rule cases (`contracts/cases/logistics-rules`) against the Rust L02
//! reference: what fits a hold, what a hold accepts, the age of an exit report, which routes need a
//! fresh exit, the derived trip phase and open custody.
mod common;

use std::time::Duration;

use common::{load, text, u64_of};
use kernel::{ExitState, Leg, RouteNote, TripPhase, TypeId, UnixMillis};
use logistics::rules::{self, LineState};
use serde_json::Value;

fn number(v: &Value, key: &str) -> u64 {
    text(v, key).parse().unwrap()
}

fn lines(v: &Value) -> Vec<LineState> {
    v["lines"]
        .as_array()
        .unwrap()
        .iter()
        .map(|l| LineState {
            leg: match text(l, "leg") {
                "outbound" => Leg::Outbound,
                "return" => Leg::Return,
                other => panic!("leg {other}"),
            },
            quantity: u64_of(l, "quantity"),
            allocated: l["allocated"].as_bool().unwrap(),
            collected: u64_of(l, "collected"),
            delivered: u64_of(l, "delivered"),
            returned: u64_of(l, "returned"),
            lost: u64_of(l, "lost"),
        })
        .collect()
}

fn note(v: &Value) -> RouteNote {
    let n = |key: &str| v[key].as_u64().map(|n| u32::try_from(n).unwrap());
    RouteNote {
        gate_jumps: n("gate_jumps"),
        wormhole_crossings: n("wormhole_crossings"),
    }
}

fn phase_name(p: TripPhase) -> &'static str {
    match p {
        TripPhase::Draft => "draft",
        TripPhase::Allocated => "allocated",
        TripPhase::PartiallyPickedUp => "partially_picked_up",
        TripPhase::InTransit => "in_transit",
        TripPhase::PartiallyDelivered => "partially_delivered",
        TripPhase::Reconciled => "reconciled",
        TripPhase::Cancelled => "cancelled",
    }
}

#[test]
fn fit_cases() {
    for c in load("logistics-rules/rules.json")["fit"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let got = rules::fit(
            number(c, "capacity"),
            number(c, "used"),
            number(c, "unit_volume"),
        );
        let want = c["expected"].as_str().map(|s| s.parse::<u64>().unwrap());
        assert_eq!(got, want, "{name}");
    }
}

#[test]
fn hold_accepts_cases() {
    for c in load("logistics-rules/rules.json")["hold_accepts"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let list: Option<Vec<TypeId>> = c["accepted"].as_array().map(|a| {
            a.iter()
                .map(|t| TypeId::new(u32::try_from(t.as_u64().unwrap()).unwrap()))
                .collect()
        });
        let t = TypeId::new(u32::try_from(u64_of(c, "type_id")).unwrap());
        assert_eq!(
            rules::hold_accepts(list.as_deref(), t),
            c["expected"].as_bool().unwrap(),
            "{name}"
        );
    }
}

#[test]
fn exit_state_cases() {
    for c in load("logistics-rules/rules.json")["exit_state"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let got = rules::exit_state(
            UnixMillis(text(c, "reported_at").parse().unwrap()),
            UnixMillis(text(c, "now").parse().unwrap()),
            Duration::from_secs(u64_of(c, "limit_secs")),
        );
        let want = match text(c, "expected") {
            "fresh" => ExitState::Fresh,
            "stale" => ExitState::Stale,
            other => panic!("state {other}"),
        };
        assert_eq!(got, want, "{name}");
    }
}

#[test]
fn needs_fresh_exit_cases() {
    for c in load("logistics-rules/rules.json")["needs_fresh_exit"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        assert_eq!(
            rules::needs_fresh_exit(note(&c["outbound"]), note(&c["inbound"])),
            c["expected"].as_bool().unwrap(),
            "{name}"
        );
    }
}

#[test]
fn trip_phase_cases() {
    for c in load("logistics-rules/rules.json")["trip_phase"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let got = rules::trip_phase(c["cancelled"].as_bool().unwrap(), &lines(c));
        assert_eq!(phase_name(got), text(c, "expected"), "{name}");
    }
}

#[test]
fn custody_open_cases() {
    for c in load("logistics-rules/rules.json")["custody_open"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        assert_eq!(
            rules::custody_open(&lines(c)),
            c["expected"].as_bool().unwrap(),
            "{name}"
        );
    }
}
