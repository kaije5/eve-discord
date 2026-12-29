#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Runs the shared contracts cases (`contracts/cases/contracts-*`, `market-depth`) against the
//! Rust L02 reference: pure contract rules, appraisal against order ladders, and the reduction
//! of an order book to its price ladders.
mod common;

use std::time::Duration;

use common::{load, text, u64_of};
use contracts::{
    appraise, deadline, normalize_status, perspective, phase, side_of, ContractKind, ItemKind,
    LineInput, LineStatus, Phase, Role, Side, Status,
};
use kernel::{DepthLevel, DepthQuote, DepthState, Freshness, Isk, TypeId, UnixMillis};
use market_data::domain::{ladders, OrderInput};
use serde_json::Value;

fn status_name(s: Status) -> &'static str {
    match s {
        Status::Outstanding => "outstanding",
        Status::InProgress => "in_progress",
        Status::Finished => "finished",
        Status::Closed => "closed",
    }
}

fn status_of(text: &str) -> Status {
    match text {
        "outstanding" => Status::Outstanding,
        "in_progress" => Status::InProgress,
        "finished" => Status::Finished,
        "closed" => Status::Closed,
        other => panic!("unknown status {other}"),
    }
}

fn role_of(text: &str) -> Role {
    match text {
        "issuer" => Role::Issuer,
        "assignee" => Role::Assignee,
        "acceptor" => Role::Acceptor,
        other => panic!("unknown role {other}"),
    }
}

fn side_name(s: Side) -> &'static str {
    match s {
        Side::Give => "give",
        Side::Receive => "receive",
    }
}

fn big(v: &Value, key: &str) -> i64 {
    text(v, key).parse().unwrap()
}

fn opt_ms(v: &Value, key: &str) -> Option<UnixMillis> {
    v[key].as_str().map(|s| UnixMillis(s.parse().unwrap()))
}

#[test]
fn shared_contract_rules() {
    let file = load("contracts-rules/rules.json");
    for case in file["statuses"].as_array().unwrap() {
        let got = normalize_status(text(case, "raw")).map(status_name);
        assert_eq!(got, case["status"].as_str(), "status of {case}");
    }
    for case in file["perspectives"].as_array().unwrap() {
        let got = perspective(
            role_of(text(case, "role")),
            big(case, "price"),
            big(case, "reward"),
        );
        assert_eq!(got.isk_in, big(case, "isk_in"), "{case}");
        assert_eq!(got.isk_out, big(case, "isk_out"), "{case}");
    }
    for case in file["sides"].as_array().unwrap() {
        let got = side_of(
            role_of(text(case, "role")),
            case["included"].as_bool().unwrap(),
        );
        assert_eq!(side_name(got), text(case, "side"), "{case}");
    }
    for case in file["deadlines"].as_array().unwrap() {
        let kind = match text(case, "kind") {
            "courier" => ContractKind::Courier,
            _ => ContractKind::ItemExchange,
        };
        let days = case["days_to_complete"]
            .as_u64()
            .map(|d| u32::try_from(d).unwrap());
        let got = deadline(
            kind,
            status_of(text(case, "status")),
            UnixMillis(big(case, "expires_unix_ms")),
            opt_ms(case, "accepted_unix_ms"),
            days,
        );
        assert_eq!(
            got,
            opt_ms(case, "deadline_unix_ms"),
            "{}",
            text(case, "name")
        );
    }
    for case in file["phases"].as_array().unwrap() {
        let got = phase(
            status_of(text(case, "status")),
            opt_ms(case, "deadline_unix_ms"),
            UnixMillis(big(case, "now_unix_ms")),
        );
        let name = match got {
            Phase::Open => "open",
            Phase::Expired => "expired",
            Phase::InProgress => "in_progress",
            Phase::Overdue => "overdue",
            Phase::Settled => "settled",
            Phase::Closed => "closed",
        };
        assert_eq!(name, text(case, "phase"), "{}", text(case, "name"));
    }
}

fn levels(v: &Value) -> Vec<DepthLevel> {
    v.as_array()
        .unwrap()
        .iter()
        .map(|l| DepthLevel {
            price: Isk::parse(text(l, "price")).unwrap(),
            volume: text(l, "volume").parse().unwrap(),
        })
        .collect()
}

fn quote(v: &Value) -> DepthQuote {
    let state = match text(v, "state") {
        "quoted" => DepthState::Quoted,
        "not_collected" => DepthState::NotCollected,
        _ => DepthState::UnknownLocation,
    };
    if state != DepthState::Quoted {
        return DepthQuote::without_prices(state);
    }
    DepthQuote {
        state,
        observed_at: opt_ms(v, "observed_at_unix_ms"),
        freshness: match text(v, "freshness") {
            "fresh" => Freshness::Fresh,
            _ => Freshness::Stale {
                age: Duration::from_secs(7_200),
            },
        },
        asks: levels(&v["asks"]),
        bids: levels(&v["bids"]),
        asks_truncated: v["asks_truncated"].as_bool().unwrap(),
        bids_truncated: v["bids_truncated"].as_bool().unwrap(),
    }
}

fn line_status(s: LineStatus) -> &'static str {
    match s {
        LineStatus::Priced => "priced",
        LineStatus::Partial => "partial",
        LineStatus::Stale => "stale",
        LineStatus::NoOrders => "no_orders",
        LineStatus::NotCollected => "not_collected",
        LineStatus::UnknownLocation => "unknown_location",
        LineStatus::Unpriced => "unpriced",
    }
}

#[test]
fn shared_appraisal_cases() {
    let file = load("contracts-appraisal/appraisal.json");
    for case in file["cases"].as_array().unwrap() {
        let name = text(case, "name");
        let lines: Vec<(LineInput, DepthQuote)> = case["lines"]
            .as_array()
            .unwrap()
            .iter()
            .map(|l| {
                (
                    LineInput {
                        type_id: TypeId::new(u64_of(l, "type_id").try_into().unwrap()),
                        quantity: text(l, "quantity").parse().unwrap(),
                        side: match text(l, "side") {
                            "give" => Side::Give,
                            _ => Side::Receive,
                        },
                        kind: match text(l, "kind") {
                            "stack" => ItemKind::Stack,
                            "singleton" => ItemKind::Singleton,
                            _ => ItemKind::BlueprintCopy,
                        },
                    },
                    quote(&l["quote"]),
                )
            })
            .collect();
        let got = appraise(&lines, big(case, "isk_in"), big(case, "isk_out"));
        let want = &case["expected"];
        let want_lines = want["lines"].as_array().unwrap();
        assert_eq!(got.lines.len(), want_lines.len(), "{name}: line count");
        for (g, w) in got.lines.iter().zip(want_lines) {
            assert_eq!(line_status(g.status), text(w, "status"), "{name}");
            let basis = match g.basis {
                contracts::Basis::Bid => "bid",
                contracts::Basis::Ask => "ask",
            };
            assert_eq!(basis, text(w, "basis"), "{name}");
            assert_eq!(
                g.priced_quantity,
                text(w, "priced_quantity").parse::<u64>().unwrap(),
                "{name}"
            );
            assert_eq!(g.value, big(w, "value"), "{name}");
            assert_eq!(g.ladder_cut, w["ladder_cut"].as_bool().unwrap(), "{name}");
            assert_eq!(g.observed_at, opt_ms(w, "observed_at_unix_ms"), "{name}");
        }
        assert_eq!(
            got.receive_liquidation,
            big(want, "receive_liquidation"),
            "{name}"
        );
        assert_eq!(
            got.give_replacement,
            big(want, "give_replacement"),
            "{name}"
        );
        assert_eq!(got.complete, want["complete"].as_bool().unwrap(), "{name}");
        assert_eq!(
            got.net_estimate.map(|n| n.to_string()),
            want["net_estimate"].as_str().map(str::to_owned),
            "{name}"
        );
    }
}

#[test]
fn shared_ladder_cases() {
    let file = load("market-depth/ladders.json");
    assert_eq!(u64_of(&file, "max_levels"), 10);
    for case in file["cases"].as_array().unwrap() {
        let name = text(case, "name");
        let orders: Vec<OrderInput> = case["orders"]
            .as_array()
            .unwrap()
            .iter()
            .map(|o| OrderInput {
                location_id: text(o, "location_id").parse().unwrap(),
                is_buy: o["is_buy"].as_bool().unwrap(),
                price: Isk::parse(text(o, "price")).unwrap(),
                volume_remain: u64_of(o, "volume_remain").try_into().unwrap(),
                min_volume: u64_of(o, "min_volume").try_into().unwrap(),
            })
            .collect();
        let got = ladders(&orders);
        let want = case["expected"].as_array().unwrap();
        assert_eq!(got.len(), want.len(), "{name}: locations");
        for (g, w) in got.iter().zip(want) {
            assert_eq!(
                g.location_id,
                text(w, "location_id").parse::<u64>().unwrap(),
                "{name}"
            );
            for (side, mine, theirs, cut) in [
                ("asks", &g.asks, &w["asks"], g.asks_truncated),
                ("bids", &g.bids, &w["bids"], g.bids_truncated),
            ] {
                let theirs = theirs.as_array().unwrap();
                assert_eq!(mine.len(), theirs.len(), "{name}: {side}");
                for (m, t) in mine.iter().zip(theirs) {
                    assert_eq!(
                        m.price,
                        Isk::parse(text(t, "price")).unwrap(),
                        "{name}: {side}"
                    );
                    assert_eq!(
                        m.volume,
                        text(t, "volume").parse::<u64>().unwrap(),
                        "{name}: {side}"
                    );
                }
                assert_eq!(
                    cut,
                    w[format!("{side}_truncated")].as_bool().unwrap(),
                    "{name}: {side} cut"
                );
            }
        }
    }
}
