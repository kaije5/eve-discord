#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use common::{load, text, u64_of};
use finance::{settle, LotRow, Reason, SaleRow, SaleStatus};
use industry::rules::cost::{install_cost, CostInputs};
use kernel::{Isk, MoneyError};
use market_data::domain::{baseline, HistoryDayInput, UnixDay};

fn signed(h: i64) -> String {
    let sign = if h < 0 { "-" } else { "" };
    format!(
        "{sign}{}.{:02}",
        h.unsigned_abs() / 100,
        h.unsigned_abs() % 100
    )
}

#[test]
fn parse_price_cases() {
    for c in load("money/isk.json")["parse_price"].as_array().unwrap() {
        let text_in = text(c, "text");
        match (Isk::parse(text_in), c["error"].as_str()) {
            (Ok(p), None) => assert_eq!(
                p.hundredths().to_string(),
                text(c, "hundredths"),
                "{text_in:?}"
            ),
            (Err(e), Some(want)) => {
                let name = match e {
                    MoneyError::Empty => "empty",
                    MoneyError::Negative => "negative",
                    MoneyError::TooPrecise => "too_precise",
                    MoneyError::Overflow => "overflow",
                    MoneyError::Invalid => "invalid",
                };
                assert_eq!(name, want, "{text_in:?}");
            }
            (got, want) => panic!("{text_in:?}: got {got:?}, case says {want:?}"),
        }
    }
}

fn isk(v: &serde_json::Value, key: &str) -> i64 {
    Isk::parse(text(v, key)).unwrap().hundredths()
}

#[test]
fn lot_fee_allocation_cases() {
    for c in load("money/isk.json")["lot_fee_allocation"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let unit = isk(c, "unit_cost");
        let lot = LotRow {
            id: "l".into(),
            type_id: 34,
            quantity: u64_of(c, "quantity"),
            unit_cost: Some(unit),
            fees: isk(c, "lot_fee"),
            acquired_at: 1,
        };
        let takes: Vec<u64> = c["takes"]
            .as_array()
            .unwrap()
            .iter()
            .map(|t| t.as_u64().unwrap())
            .collect();
        // Each take is one sale at a price far above cost; its cost is gross minus profit.
        let price = 1_000_000_i64;
        let sales: Vec<SaleRow> = takes
            .iter()
            .enumerate()
            .map(|(i, q)| SaleRow {
                id: format!("s{i}"),
                type_id: 34,
                quantity: *q,
                unit_price: price,
                fees: Some(0),
                journal_mismatch: false,
                sold_at: 10 + i64::try_from(i).unwrap(),
            })
            .collect();
        let settled = settle(&[lot], &sales);
        let costs: Vec<String> = takes
            .iter()
            .zip(&settled.sales)
            .map(|(q, s)| match s.status {
                SaleStatus::Realized { profit } => {
                    signed(price * i64::try_from(*q).unwrap() - profit)
                }
                SaleStatus::Unresolved(r) => panic!("{name}: unresolved {r:?}"),
            })
            .collect();
        let want: Vec<&str> = c["costs"]
            .as_array()
            .unwrap()
            .iter()
            .map(|x| x.as_str().unwrap())
            .collect();
        assert_eq!(costs, want, "{name}");
    }
}

#[test]
fn realized_result_cases() {
    for c in load("money/isk.json")["realized"].as_array().unwrap() {
        let name = text(c, "name");
        let lot = LotRow {
            id: "l".into(),
            type_id: 34,
            quantity: 1,
            unit_cost: c["basis"].as_str().map(|_| isk(c, "basis")),
            fees: 0,
            acquired_at: 1,
        };
        let sale = SaleRow {
            id: "s".into(),
            type_id: 34,
            quantity: 1,
            unit_price: isk(c, "sale"),
            fees: c["fees"].as_str().map(|_| isk(c, "fees")),
            journal_mismatch: false,
            sold_at: 10,
        };
        let settled = settle(&[lot], &[sale]);
        let (status, profit) = match settled.sales[0].status {
            SaleStatus::Realized { profit } => ("realized", Some(signed(profit))),
            SaleStatus::Unresolved(Reason::BasisUnknown) => ("unresolved_basis", None),
            SaleStatus::Unresolved(Reason::FeesUnreconciled) => ("unresolved_fees", None),
            SaleStatus::Unresolved(Reason::JournalMismatch) => ("journal_mismatch", None),
        };
        assert_eq!(status, text(c, "status"), "{name}");
        assert_eq!(profit.as_deref(), c["profit"].as_str(), "{name}");
    }
}

#[test]
fn weighted_baseline_cases() {
    for c in load("money/isk.json")["weighted_baseline"]
        .as_array()
        .unwrap()
    {
        let name = text(c, "name");
        let days: Vec<HistoryDayInput> = c["days"]
            .as_array()
            .unwrap()
            .iter()
            .enumerate()
            .map(|(i, d)| HistoryDayInput {
                day: UnixDay(i32::try_from(i).unwrap() + 1),
                average: Isk::parse(text(d, "average")).unwrap(),
                volume: u64_of(d, "volume"),
            })
            .collect();
        let n = u32::try_from(days.len()).unwrap();
        let got = baseline(&days, UnixDay(i32::try_from(n).unwrap() + 1), n)
            .map(|b| b.average.to_string());
        assert_eq!(got.as_deref(), c["expected"].as_str(), "{name}");
    }
}

#[test]
fn install_cost_cases() {
    for c in load("money/isk.json")["install_cost"].as_array().unwrap() {
        let name = text(c, "name");
        let inputs = CostInputs {
            cost_index_ppb: u64_of(c, "cost_index_ppb"),
            job_cost_bonus_bp: u64_of(c, "job_cost_bonus_bp").try_into().unwrap(),
            facility_tax_bp: u64_of(c, "facility_tax_bp").try_into().unwrap(),
            surcharge_bp: u64_of(c, "surcharge_bp").try_into().unwrap(),
        };
        let got = install_cost(text(c, "eiv_hundredths").parse().unwrap(), &inputs).unwrap();
        assert_eq!(got.to_string(), text(c, "expected_hundredths"), "{name}");
    }
}
