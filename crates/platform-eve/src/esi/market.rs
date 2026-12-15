//! Market endpoints. A fetch is complete or it is an error: every page, one `Last-Modified`,
//! one `X-Pages`. Prices are parsed from the JSON number text, never through `f64`.

use kernel::{Isk, RegionId, TypeId, UnixMillis};
use serde::Deserialize;
use serde_json::value::RawValue;

use super::{days_from_civil, parse_http_date, EsiClient, EsiError, EsiResponse};

/// Most pages one market may span; a larger `X-Pages` is treated as a protocol error.
const MAX_PAGES: u32 = 50;
const ORDERS_GROUP: &str = "market-order";
const HISTORY_GROUP: &str = "market-history";

/// How far a buy order reaches.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum OrderRange {
    Station,
    SolarSystem,
    Region,
    Jumps(u8),
}

impl OrderRange {
    fn parse(text: &str) -> Option<OrderRange> {
        match text {
            "station" => Some(Self::Station),
            "solarsystem" => Some(Self::SolarSystem),
            "region" => Some(Self::Region),
            jumps => jumps.parse().ok().map(Self::Jumps),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiOrder {
    pub order_id: u64,
    pub location_id: u64,
    pub is_buy_order: bool,
    pub price: Isk,
    pub volume_remain: u32,
    pub min_volume: u32,
    pub range: OrderRange,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OrdersFetch {
    pub orders: Vec<EsiOrder>,
    pub last_modified: String,
    /// `last_modified` as a timestamp: when ESI generated this order book.
    pub observed_at: UnixMillis,
    pub etag: Option<String>,
    pub expires: Option<UnixMillis>,
    /// Orders dropped for an unusable price or range.
    pub skipped_invalid: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum OrdersResult {
    Complete(OrdersFetch),
    NotModified { expires: Option<UnixMillis> },
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HistoryDay {
    /// `YYYY-MM-DD`, validated.
    pub date: String,
    /// Days since 1970-01-01 (UTC).
    pub epoch_day: i32,
    pub average: Isk,
    pub volume: u64,
    pub order_count: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum HistoryResult {
    Fresh {
        days: Vec<HistoryDay>,
        etag: Option<String>,
        expires: Option<UnixMillis>,
        skipped_invalid: u32,
    },
    NotModified {
        expires: Option<UnixMillis>,
    },
}

#[derive(Deserialize)]
struct RawOrder {
    order_id: u64,
    location_id: u64,
    is_buy_order: bool,
    price: Box<RawValue>,
    volume_remain: u32,
    min_volume: u32,
    range: String,
}

#[derive(Deserialize)]
struct RawDay {
    date: String,
    average: Box<RawValue>,
    volume: u64,
    order_count: u32,
}

fn parse_order(raw: &RawValue) -> Option<EsiOrder> {
    let raw: RawOrder = serde_json::from_str(raw.get()).ok()?;
    let price = Isk::parse(raw.price.get())
        .ok()
        .filter(|p| p.hundredths() > 0)?;
    Some(EsiOrder {
        order_id: raw.order_id,
        location_id: raw.location_id,
        is_buy_order: raw.is_buy_order,
        price,
        volume_remain: raw.volume_remain,
        min_volume: raw.min_volume,
        range: OrderRange::parse(&raw.range)?,
    })
}

fn parse_day(raw: &RawValue) -> Option<HistoryDay> {
    let raw: RawDay = serde_json::from_str(raw.get()).ok()?;
    let mut parts = raw.date.split('-');
    let year: i64 = parts.next()?.parse().ok()?;
    let month: i64 = parts.next()?.parse().ok()?;
    let day: i64 = parts.next()?.parse().ok()?;
    if parts.next().is_some() || raw.date.len() != 10 || !valid_date(year, month, day) {
        return None;
    }
    Some(HistoryDay {
        epoch_day: i32::try_from(days_from_civil(year, month, day)).ok()?,
        date: raw.date,
        average: Isk::parse(raw.average.get()).ok()?,
        volume: raw.volume,
        order_count: raw.order_count,
    })
}

fn valid_date(year: i64, month: i64, day: i64) -> bool {
    let leap = (year % 4 == 0 && year % 100 != 0) || year % 400 == 0;
    let max = match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 if leap => 29,
        2 => 28,
        _ => return false,
    };
    (1970..=9999).contains(&year) && (1..=max).contains(&day)
}

fn protocol(message: &str) -> EsiError {
    EsiError::Protocol(message.to_owned())
}

fn elements(response: &EsiResponse) -> Result<Vec<Box<RawValue>>, EsiError> {
    serde_json::from_slice(&response.body).map_err(|_| protocol("response is not a JSON array"))
}

impl EsiClient {
    /// All orders for one item in one region. `Err` unless every page was read consistently.
    pub async fn market_orders(
        &self,
        region: RegionId,
        type_id: TypeId,
        if_none_match: Option<&str>,
    ) -> Result<OrdersResult, EsiError> {
        let path = |page: u32| {
            format!(
                "/markets/{}/orders?type_id={}&order_type=all&page={page}",
                region.get(),
                type_id.get()
            )
        };
        let first = self.get(&path(1), ORDERS_GROUP, if_none_match).await?;
        if first.status == 304 {
            return Ok(OrdersResult::NotModified {
                expires: first.expires,
            });
        }
        let last_modified = first
            .last_modified
            .clone()
            .ok_or_else(|| protocol("orders response has no Last-Modified"))?;
        let observed_at = parse_http_date(&last_modified)
            .ok_or_else(|| protocol("Last-Modified is not a valid date"))?;
        let pages = first.pages.unwrap_or(1);
        if pages == 0 || pages > MAX_PAGES {
            return Err(protocol("unexpected number of pages"));
        }
        let mut orders = Vec::new();
        let mut skipped_invalid = 0;
        let mut collect = |response: &EsiResponse| -> Result<(), EsiError> {
            for element in elements(response)? {
                match parse_order(&element) {
                    Some(order) => orders.push(order),
                    None => skipped_invalid += 1,
                }
            }
            Ok(())
        };
        collect(&first)?;
        for page in 2..=pages {
            let next = self.get(&path(page), ORDERS_GROUP, None).await?;
            if next.status != 200 {
                return Err(protocol("page did not return 200"));
            }
            if next.last_modified.as_deref() != Some(last_modified.as_str()) {
                return Err(EsiError::Inconsistent(
                    "Last-Modified changed between pages".into(),
                ));
            }
            if next.pages.unwrap_or(1) != pages {
                return Err(EsiError::Inconsistent(
                    "X-Pages changed between pages".into(),
                ));
            }
            collect(&next)?;
        }
        Ok(OrdersResult::Complete(OrdersFetch {
            orders,
            last_modified,
            observed_at,
            etag: first.etag,
            expires: first.expires,
            skipped_invalid,
        }))
    }

    /// Daily history for one item in one region.
    pub async fn market_history(
        &self,
        region: RegionId,
        type_id: TypeId,
        if_none_match: Option<&str>,
    ) -> Result<HistoryResult, EsiError> {
        let path = format!(
            "/markets/{}/history?type_id={}",
            region.get(),
            type_id.get()
        );
        let response = self.get(&path, HISTORY_GROUP, if_none_match).await?;
        if response.status == 304 {
            return Ok(HistoryResult::NotModified {
                expires: response.expires,
            });
        }
        let mut days = Vec::new();
        let mut skipped_invalid = 0;
        for element in elements(&response)? {
            match parse_day(&element) {
                Some(day) => days.push(day),
                None => skipped_invalid += 1,
            }
        }
        Ok(HistoryResult::Fresh {
            days,
            etag: response.etag,
            expires: response.expires,
            skipped_invalid,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::esi::EsiConfig;
    use kernel::ManualClock;
    use std::sync::Arc;
    use std::time::Duration;
    use url::Url;
    use wiremock::matchers::{method, path, query_param};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    const FORGE: u32 = 10_000_002;
    const LM: &str = "Tue, 15 Dec 2026 14:34:22 GMT";

    fn client(server: &MockServer) -> EsiClient {
        EsiClient::new(
            EsiConfig {
                base_url: Url::parse(&server.uri()).unwrap(),
                user_agent: "test".into(),
                compatibility_date: "2026-12-01".into(),
                timeout: Duration::from_secs(5),
                token_reserve: 0,
                max_body_bytes: 1 << 20,
            },
            Arc::new(ManualClock::new(UnixMillis(1_000_000))),
        )
        .unwrap()
    }

    fn fixture(name: &str) -> String {
        let p = format!("{}/tests/fixtures/esi/{name}", env!("CARGO_MANIFEST_DIR"));
        std::fs::read_to_string(p).unwrap()
    }

    fn order(id: u64, price: &str, range: &str) -> String {
        format!(
            r#"{{"order_id":{id},"location_id":60003760,"is_buy_order":false,"price":{price},"volume_remain":5,"min_volume":1,"range":"{range}","type_id":34,"system_id":30000142,"issued":"2026-12-15T05:58:09Z","duration":7,"volume_total":10}}"#
        )
    }

    fn page(page: u32, pages: u32, lm: &str, body: &str) -> Mock {
        Mock::given(method("GET"))
            .and(path(format!("/markets/{FORGE}/orders")))
            .and(query_param("page", page.to_string()))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", pages.to_string().as_str())
                    .insert_header("last-modified", lm)
                    .insert_header("etag", "\"e1\"")
                    .insert_header("expires", "Tue, 15 Dec 2026 14:39:22 GMT")
                    .set_body_string(body),
            )
    }

    async fn fetch(client: &EsiClient) -> Result<OrdersResult, EsiError> {
        client
            .market_orders(RegionId::new(FORGE), TypeId::new(34), None)
            .await
    }

    #[tokio::test]
    async fn fetches_all_pages_in_order() {
        let server = MockServer::start().await;
        page(1, 2, LM, &format!("[{}]", order(1, "3.8", "region")))
            .mount(&server)
            .await;
        page(2, 2, LM, &format!("[{}]", order(2, "3.9", "region")))
            .mount(&server)
            .await;
        let OrdersResult::Complete(done) = fetch(&client(&server)).await.unwrap() else {
            panic!("expected complete");
        };
        let ids: Vec<u64> = done.orders.iter().map(|o| o.order_id).collect();
        assert_eq!(ids, vec![1, 2]);
        assert_eq!(done.last_modified, LM);
        assert_eq!(done.observed_at, UnixMillis(1_797_345_262_000));
        assert_eq!(done.etag.as_deref(), Some("\"e1\""));
        assert_eq!(done.skipped_invalid, 0);
        assert_eq!(done.orders[0].price, Isk::from_hundredths(380));
    }

    #[tokio::test]
    async fn real_sample_parses() {
        let server = MockServer::start().await;
        page(1, 1, LM, &fixture("orders_tritanium.json"))
            .mount(&server)
            .await;
        let OrdersResult::Complete(done) = fetch(&client(&server)).await.unwrap() else {
            panic!("expected complete");
        };
        assert_eq!(done.orders.len(), 6);
        assert_eq!(done.skipped_invalid, 0);
        assert_eq!(done.orders.iter().filter(|o| o.is_buy_order).count(), 3);
    }

    #[tokio::test]
    async fn discards_when_a_page_fails() {
        let server = MockServer::start().await;
        page(1, 3, LM, &format!("[{}]", order(1, "3.8", "region")))
            .mount(&server)
            .await;
        page(2, 3, LM, &format!("[{}]", order(2, "3.9", "region")))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(query_param("page", "3"))
            .respond_with(ResponseTemplate::new(503))
            .mount(&server)
            .await;
        assert_eq!(
            fetch(&client(&server)).await.unwrap_err(),
            EsiError::Server(503)
        );
    }

    #[tokio::test]
    async fn discards_when_last_modified_differs_between_pages() {
        let server = MockServer::start().await;
        page(1, 2, LM, "[]").mount(&server).await;
        page(2, 2, "Tue, 15 Dec 2026 14:35:00 GMT", "[]")
            .mount(&server)
            .await;
        assert!(matches!(
            fetch(&client(&server)).await.unwrap_err(),
            EsiError::Inconsistent(_)
        ));
    }

    #[test]
    fn a_page_set_that_changed_mid_fetch_is_transient() {
        assert_eq!(
            EsiError::Inconsistent("x".into()).category(),
            kernel::ErrorCategory::TransientInfra
        );
    }

    #[tokio::test]
    async fn discards_when_x_pages_changes() {
        let server = MockServer::start().await;
        page(1, 2, LM, "[]").mount(&server).await;
        page(2, 3, LM, "[]").mount(&server).await;
        assert!(matches!(
            fetch(&client(&server)).await.unwrap_err(),
            EsiError::Inconsistent(_)
        ));
    }

    #[tokio::test]
    async fn too_many_pages_is_a_protocol_error() {
        let server = MockServer::start().await;
        page(1, 51, LM, "[]").mount(&server).await;
        assert!(matches!(
            fetch(&client(&server)).await.unwrap_err(),
            EsiError::Protocol(_)
        ));
    }

    #[tokio::test]
    async fn drops_orders_with_bad_prices() {
        let server = MockServer::start().await;
        let body = format!(
            "[{},{},{},{},{},{}]",
            order(1, "3.8", "region"),
            order(2, "3.801", "region"),
            order(3, "-1.0", "region"),
            order(4, "0", "region"),
            order(5, "1e3", "region"),
            order(6, "4.0", "sideways"),
        );
        page(1, 1, LM, &body).mount(&server).await;
        let OrdersResult::Complete(done) = fetch(&client(&server)).await.unwrap() else {
            panic!("expected complete");
        };
        assert_eq!(done.orders.len(), 1);
        assert_eq!(done.skipped_invalid, 5);
    }

    #[tokio::test]
    async fn maps_range_values() {
        let server = MockServer::start().await;
        let body = format!(
            "[{},{},{},{},{}]",
            order(1, "1", "station"),
            order(2, "1", "solarsystem"),
            order(3, "1", "region"),
            order(4, "1", "5"),
            order(5, "1", "40"),
        );
        page(1, 1, LM, &body).mount(&server).await;
        let OrdersResult::Complete(done) = fetch(&client(&server)).await.unwrap() else {
            panic!("expected complete");
        };
        let ranges: Vec<OrderRange> = done.orders.iter().map(|o| o.range).collect();
        assert_eq!(
            ranges,
            vec![
                OrderRange::Station,
                OrderRange::SolarSystem,
                OrderRange::Region,
                OrderRange::Jumps(5),
                OrderRange::Jumps(40)
            ]
        );
    }

    #[tokio::test]
    async fn empty_result_is_complete_with_no_orders() {
        let server = MockServer::start().await;
        page(1, 1, LM, "[]").mount(&server).await;
        let OrdersResult::Complete(done) = fetch(&client(&server)).await.unwrap() else {
            panic!("expected complete");
        };
        assert!(done.orders.is_empty());
    }

    #[tokio::test]
    async fn not_modified_maps_to_not_modified() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(
                ResponseTemplate::new(304)
                    .insert_header("expires", "Tue, 15 Dec 2026 14:39:22 GMT"),
            )
            .mount(&server)
            .await;
        let result = client(&server)
            .market_orders(RegionId::new(FORGE), TypeId::new(34), Some("\"e1\""))
            .await
            .unwrap();
        assert_eq!(
            result,
            OrdersResult::NotModified {
                expires: Some(UnixMillis(1_797_345_562_000))
            }
        );
    }

    #[tokio::test]
    async fn missing_last_modified_is_a_protocol_error() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(200).set_body_string("[]"))
            .mount(&server)
            .await;
        assert!(matches!(
            fetch(&client(&server)).await.unwrap_err(),
            EsiError::Protocol(_)
        ));
    }

    #[tokio::test]
    async fn history_parses_rows_and_skips_bad_ones() {
        let server = MockServer::start().await;
        let body = r#"[
            {"average":4.21,"date":"2026-12-01","highest":4.3,"lowest":4.1,"order_count":10,"volume":1000},
            {"average":4.21,"date":"2026-02-30","highest":4.3,"lowest":4.1,"order_count":10,"volume":1000},
            {"average":4.211,"date":"2026-12-02","highest":4.3,"lowest":4.1,"order_count":10,"volume":1000},
            {"average":4.0,"date":"not-a-date","highest":4.3,"lowest":4.1,"order_count":10,"volume":1000}
        ]"#;
        Mock::given(method("GET"))
            .and(path(format!("/markets/{FORGE}/history")))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("etag", "W/\"h1\"")
                    .insert_header("expires", "Wed, 16 Dec 2026 11:05:00 GMT")
                    .set_body_string(body),
            )
            .mount(&server)
            .await;
        let HistoryResult::Fresh {
            days,
            etag,
            skipped_invalid,
            ..
        } = client(&server)
            .market_history(RegionId::new(FORGE), TypeId::new(34), None)
            .await
            .unwrap()
        else {
            panic!("expected fresh");
        };
        assert_eq!(days.len(), 1);
        assert_eq!(days[0].date, "2026-12-01");
        assert_eq!(days[0].epoch_day, 20_788);
        assert_eq!(days[0].average, Isk::from_hundredths(421));
        assert_eq!(skipped_invalid, 3);
        assert_eq!(etag.as_deref(), Some("W/\"h1\""));
    }

    #[tokio::test]
    async fn real_history_sample_parses() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(
                ResponseTemplate::new(200).set_body_string(fixture("history_tritanium.json")),
            )
            .mount(&server)
            .await;
        let HistoryResult::Fresh {
            days,
            skipped_invalid,
            ..
        } = client(&server)
            .market_history(RegionId::new(FORGE), TypeId::new(34), None)
            .await
            .unwrap()
        else {
            panic!("expected fresh");
        };
        assert_eq!(days.len(), 5);
        assert_eq!(skipped_invalid, 0);
    }
}
