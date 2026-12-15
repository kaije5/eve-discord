//! Opt-in live checks against public ESI and the SDE. Run with
//! `LIVE_ESI=1 cargo test -p platform-eve --test live_esi -- --ignored --nocapture`.
//! Only public endpoints and a generic client name are used; no credentials.

#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::collections::BTreeMap;

const UA: &str = "eve-companion-live-test/0.1";
const COMPAT: &str = "2026-12-01";
const ORDERS: &str =
    "https://esi.evetech.net/markets/10000002/orders?type_id=34&order_type=all&page=1";

fn enabled() -> bool {
    std::env::var("LIVE_ESI").is_ok_and(|v| v == "1")
}

fn client() -> reqwest::Client {
    reqwest::Client::builder().user_agent(UA).build().unwrap()
}

#[tokio::test]
#[ignore = "live network; set LIVE_ESI=1"]
async fn etag_returns_304_and_cost() {
    if !enabled() {
        return;
    }
    let c = client();
    let first = c
        .get(ORDERS)
        .header("X-Compatibility-Date", COMPAT)
        .send()
        .await
        .unwrap();
    assert_eq!(first.status(), 200);
    let etag = first.headers()["etag"].to_str().unwrap().to_owned();
    let used1 = first.headers()["x-ratelimit-used"]
        .to_str()
        .unwrap()
        .to_owned();
    let second = c
        .get(ORDERS)
        .header("X-Compatibility-Date", COMPAT)
        .header("If-None-Match", &etag)
        .send()
        .await
        .unwrap();
    assert_eq!(second.status(), 304);
    let used2 = second.headers()["x-ratelimit-used"]
        .to_str()
        .unwrap()
        .to_owned();
    println!(
        "200 cost {used1}, 304 cost {used2}, 304 headers carry expires: {}",
        second.headers().contains_key("expires")
    );
    assert_eq!(used2, "1");
}

#[tokio::test]
#[ignore = "live network; set LIVE_ESI=1"]
async fn range_and_min_volume_values() {
    if !enabled() {
        return;
    }
    let c = client();
    let mut ranges: BTreeMap<String, u32> = BTreeMap::new();
    let mut min_volumes_over_one = 0;
    for type_id in [34, 35, 36] {
        let url = format!("https://esi.evetech.net/markets/10000002/orders?type_id={type_id}&order_type=all&page=1");
        let orders: Vec<serde_json::Value> = c
            .get(url)
            .header("X-Compatibility-Date", COMPAT)
            .send()
            .await
            .unwrap()
            .json()
            .await
            .unwrap();
        for o in &orders {
            let key = format!("{}:{}", o["is_buy_order"], o["range"]);
            *ranges.entry(key).or_default() += 1;
            if o["is_buy_order"] == true && o["min_volume"].as_u64().unwrap() > 1 {
                min_volumes_over_one += 1;
            }
            if o["is_buy_order"] == false {
                assert_eq!(o["min_volume"], 1, "sell orders carry min_volume 1");
            }
        }
    }
    println!("ranges: {ranges:?}; buy orders with min_volume > 1: {min_volumes_over_one}");
}

#[tokio::test]
#[ignore = "live network; set LIVE_ESI=1"]
async fn history_headers_and_rows() {
    if !enabled() {
        return;
    }
    let r = client()
        .get("https://esi.evetech.net/markets/10000002/history?type_id=34")
        .header("X-Compatibility-Date", COMPAT)
        .send()
        .await
        .unwrap();
    assert_eq!(r.status(), 200);
    assert!(r.headers().contains_key("expires"));
    let days: Vec<serde_json::Value> = r.json().await.unwrap();
    assert!(days.len() > 300);
    for key in ["average", "date", "order_count", "volume"] {
        assert!(days[0].get(key).is_some(), "missing {key}");
    }
}

#[tokio::test]
#[ignore = "live network; set LIVE_ESI=1"]
async fn sde_release_index_and_tables() {
    if !enabled() {
        return;
    }
    let c = client();
    let latest = reqwest::Client::builder()
        .user_agent(UA)
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .unwrap()
        .get("https://sde.evetech.net/tranquility/latest/")
        .send()
        .await
        .unwrap();
    assert_eq!(latest.status(), 302);
    let location = latest.headers()["location"].to_str().unwrap().to_owned();
    let index: serde_json::Value = c
        .get(format!("https://sde.evetech.net{location}"))
        .send()
        .await
        .unwrap()
        .json()
        .await
        .unwrap();
    assert!(index["release"].is_string());
    for table in [
        "types",
        "mapRegions",
        "mapSolarSystems",
        "npcStations",
        "npcCorporations",
        "stationOperations",
    ] {
        let t = &index["tables"][table];
        assert!(
            t["version"].as_str().is_some_and(|v| v.len() == 64),
            "{table} version"
        );
        assert!(t["jsonl"]["url"].is_string(), "{table} url");
    }
}
