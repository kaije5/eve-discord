#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use common::{load, text, u64_of};
use kernel::{Freshness, Isk, PriceSide, Scope, UnixMillis};
use market_data::domain::{aggregate, freshness, price_in_scope, OrderInput};

#[test]
fn shared_market_quote_cases() {
    let file = load("market-quote/quotes.json");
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
        let scope = match text(case, "scope") {
            "region" => Scope::Region,
            "npc_stations" => Scope::NpcStations,
            other => Scope::Location(other.strip_prefix("location:").unwrap().parse().unwrap()),
        };
        let side = match text(case, "side") {
            "sell" => PriceSide::Sell,
            _ => PriceSide::Buy,
        };
        // Mirrors MarketReader::observation: no snapshot means no price, no time, Unavailable.
        let observed = case["observed_at_unix_ms"]
            .as_str()
            .map(|s| UnixMillis(s.parse().unwrap()));
        let now = UnixMillis(text(case, "now_unix_ms").parse().unwrap());
        let limit = Duration::from_millis(u64_of(case, "freshness_limit_ms"));
        let (price, fresh) = match observed {
            None => (None, Freshness::Unavailable),
            Some(_) => (
                price_in_scope(&aggregate(&orders), scope, side),
                freshness(observed, now, limit),
            ),
        };
        let want = &case["expected"];
        assert_eq!(
            price.map(|p| p.to_string()),
            want["price"].as_str().map(str::to_owned),
            "{name}: price"
        );
        assert_eq!(
            observed.map(|o| o.as_i64().to_string()),
            want["observed_at_unix_ms"].as_str().map(str::to_owned),
            "{name}: observed"
        );
        let (kind, age) = match fresh {
            Freshness::Fresh => ("fresh", None),
            Freshness::Stale { age } => ("stale", Some(u64::try_from(age.as_millis()).unwrap())),
            Freshness::Unavailable => ("unavailable", None),
        };
        assert_eq!(kind, text(want, "freshness"), "{name}: freshness");
        assert_eq!(age, want["age_ms"].as_u64(), "{name}: age");
    }
}
