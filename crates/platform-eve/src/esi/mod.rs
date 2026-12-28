//! ESI client: pinned headers, a shared rate budget, conditional requests and bounded bodies.
//! It sends one request per call and never retries; callers decide (jobs retry with the error's
//! `retry_after`).

mod assets;
mod budget;
mod contracts;
mod error;
mod industry;
mod market;
mod planets;
mod stats;
mod wallet;

use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, UnixMillis};
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use reqwest::redirect::Policy;
use secrecy::{ExposeSecret, SecretString};
use url::Url;

use crate::body::{read_limited, BodyError};

pub use assets::{AssetLocationType, AssetsFetch, EsiAsset};
pub use budget::{Permit, RateBudget};
pub use contracts::{ContractsFetch, EsiContract, EsiContractItem};
pub use error::EsiError;
pub use industry::{
    BlueprintsFetch, EsiBlueprint, EsiCostIndex, EsiJob, EsiPrice, EsiStanding, JobsFetch,
    PricesFetch, SkillsFetch, StandingsFetch, SystemsFetch,
};
pub use market::{EsiOrder, HistoryDay, HistoryResult, OrderRange, OrdersFetch, OrdersResult};
pub use planets::{EsiExtractor, EsiLayout, EsiPin, EsiPlanetSummary, EsiRoute, PlanetsFetch};
pub use stats::{EsiOutcome, EsiStats};
pub use wallet::{EsiJournalEntry, EsiWalletTransaction, JournalFetch, TransactionsFetch};

/// Settings for [`EsiClient`].
#[derive(Debug, Clone)]
pub struct EsiConfig {
    /// `https://esi.evetech.net` in production.
    pub base_url: Url,
    /// App name, version and contact; ESI may ban generic agents.
    pub user_agent: String,
    /// `X-Compatibility-Date`, `YYYY-MM-DD`.
    pub compatibility_date: String,
    pub timeout: Duration,
    /// Tokens kept unused in every rate-limit group.
    pub token_reserve: u32,
    pub max_body_bytes: u64,
}

/// What ESI answered. A `304` has an empty body.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiResponse {
    pub status: u16,
    pub body: Vec<u8>,
    pub etag: Option<String>,
    pub last_modified: Option<String>,
    pub expires: Option<UnixMillis>,
    pub pages: Option<u32>,
}

pub struct EsiClient {
    base: Url,
    http: reqwest::Client,
    clock: Arc<dyn Clock>,
    budget: Arc<RateBudget>,
    stats: Arc<EsiStats>,
    max_body: usize,
}

fn header_string(headers: &HeaderMap, name: &str) -> Option<String> {
    headers
        .get(name)
        .and_then(|v| v.to_str().ok())
        .map(str::to_owned)
}

fn header_u32(headers: &HeaderMap, name: &str) -> Option<u32> {
    header_string(headers, name).and_then(|v| v.trim().parse().ok())
}

/// Days since 1970-01-01 for a proleptic Gregorian date (Howard Hinnant's algorithm).
pub(crate) fn days_from_civil(year: i64, month: i64, day: i64) -> i64 {
    let y = if month <= 2 { year - 1 } else { year };
    let era = y.div_euclid(400);
    let yoe = y - era * 400;
    let mp = (month + 9) % 12;
    let doy = (153 * mp + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// Parses an IMF-fixdate such as `Tue, 15 Dec 2026 14:39:22 GMT`.
pub(crate) fn parse_http_date(text: &str) -> Option<UnixMillis> {
    let parts: Vec<&str> = text.split_whitespace().collect();
    let [_, day, month, year, time, "GMT"] = parts.as_slice() else {
        return None;
    };
    let day: i64 = day.parse().ok()?;
    let year: i64 = year.parse().ok()?;
    let month = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ]
    .iter()
    .position(|m| m == month)?;
    let month = i64::try_from(month).ok()? + 1;
    let mut clock = time.split(':');
    let hour: i64 = clock.next()?.parse().ok()?;
    let minute: i64 = clock.next()?.parse().ok()?;
    let second: i64 = clock.next()?.parse().ok()?;
    if clock.next().is_some() || !(1..=31).contains(&day) || hour > 23 || minute > 59 || second > 60
    {
        return None;
    }
    let days = days_from_civil(year, month, day);
    Some(UnixMillis(
        (days * 86_400 + hour * 3_600 + minute * 60 + second) * 1_000,
    ))
}

impl EsiClient {
    pub fn new(config: EsiConfig, clock: Arc<dyn Clock>) -> Result<EsiClient, EsiError> {
        let mut headers = HeaderMap::new();
        headers.insert(
            HeaderName::from_static("x-compatibility-date"),
            HeaderValue::from_str(&config.compatibility_date)
                .map_err(|_| EsiError::Protocol("invalid compatibility date".into()))?,
        );
        let http = reqwest::Client::builder()
            .user_agent(&config.user_agent)
            .default_headers(headers)
            .timeout(config.timeout)
            .redirect(Policy::none())
            .build()
            .map_err(|_| EsiError::Transport)?;
        let budget = Arc::new(RateBudget::new(clock.clone(), config.token_reserve));
        Ok(EsiClient {
            base: config.base_url,
            http,
            clock,
            budget,
            stats: Arc::new(EsiStats::default()),
            max_body: usize::try_from(config.max_body_bytes).unwrap_or(usize::MAX),
        })
    }

    /// The shared budget, for callers that want to inspect or pre-check it.
    #[must_use]
    pub fn budget(&self) -> Arc<RateBudget> {
        Arc::clone(&self.budget)
    }

    /// Request counters by group and outcome, for metrics.
    #[must_use]
    pub fn stats(&self) -> Arc<EsiStats> {
        Arc::clone(&self.stats)
    }

    fn url_for(&self, path_and_query: &str) -> Result<Url, EsiError> {
        let bad = || EsiError::Protocol("invalid request path".into());
        if !path_and_query.starts_with('/')
            || path_and_query.starts_with("//")
            || path_and_query.contains("..")
            || path_and_query.contains("://")
            || path_and_query.contains('\\')
        {
            return Err(bad());
        }
        let url = self.base.join(path_and_query).map_err(|_| bad())?;
        if url.origin() != self.base.origin() {
            return Err(bad());
        }
        Ok(url)
    }

    /// Sends one GET. `group` names the rate-limit group the route belongs to
    /// (`market-order`, `market-history`).
    pub async fn get(
        &self,
        path_and_query: &str,
        group: &str,
        if_none_match: Option<&str>,
    ) -> Result<EsiResponse, EsiError> {
        let result = self
            .get_inner(path_and_query, group, if_none_match, None)
            .await;
        self.stats.record(group, &result, self.clock.now());
        result
    }

    /// Like [`EsiClient::get`] with a bearer token. The header is marked sensitive so it never
    /// shows in `Debug` output; 401 and 403 are [`EsiError::Unauthorized`].
    pub async fn get_authed(
        &self,
        path_and_query: &str,
        group: &str,
        token: &SecretString,
    ) -> Result<EsiResponse, EsiError> {
        let result = self
            .get_inner(path_and_query, group, None, Some(token))
            .await;
        self.stats.record(group, &result, self.clock.now());
        result
    }

    async fn get_inner(
        &self,
        path_and_query: &str,
        group: &str,
        if_none_match: Option<&str>,
        bearer: Option<&SecretString>,
    ) -> Result<EsiResponse, EsiError> {
        let url = self.url_for(path_and_query)?;
        if let Permit::WaitUntil(until) = self.budget.acquire(group) {
            let wait_ms = u64::try_from(until.as_i64() - self.clock.now().as_i64()).unwrap_or(0);
            return Err(EsiError::Throttled {
                retry_after: Duration::from_millis(wait_ms.max(1_000)),
            });
        }
        let mut request = self.http.get(url);
        if let Some(etag) = if_none_match {
            request = request.header("If-None-Match", etag);
        }
        if let Some(token) = bearer {
            let mut value = HeaderValue::from_str(&format!("Bearer {}", token.expose_secret()))
                .map_err(|_| EsiError::Protocol("invalid access token".into()))?;
            value.set_sensitive(true);
            request = request.header("Authorization", value);
        }
        let response = request.send().await.map_err(|e| {
            if e.is_timeout() {
                EsiError::Timeout
            } else {
                EsiError::Transport
            }
        })?;
        let status = response.status().as_u16();
        let headers = response.headers().clone();
        if let Some(remaining) = header_u32(&headers, "x-ratelimit-remaining") {
            self.budget.record(group, remaining);
        }
        if let (Some(remain), Some(reset)) = (
            header_u32(&headers, "x-esi-error-limit-remain"),
            header_u32(&headers, "x-esi-error-limit-reset"),
        ) {
            self.budget
                .record_error_limit(remain, Duration::from_secs(u64::from(reset)));
        }
        match status {
            429 | 420 => {
                let retry_after = header_u32(&headers, "retry-after")
                    .map(|s| Duration::from_secs(u64::from(s)))
                    .unwrap_or(Duration::from_secs(60));
                let until = self.clock.now().plus(retry_after);
                if status == 420 {
                    self.budget.block_all_until(until);
                } else {
                    self.budget.block_until(group, until);
                }
                Err(EsiError::RateLimited {
                    retry_after: Some(retry_after),
                })
            }
            500..=599 => Err(EsiError::Server(status)),
            304 => Ok(self.build(status, Vec::new(), &headers)),
            200..=299 => {
                let body = read_limited(response, self.max_body)
                    .await
                    .map_err(|e| match e {
                        BodyError::TooLarge => EsiError::TooLarge,
                        BodyError::CutOff => EsiError::Transport,
                    })?;
                Ok(self.build(status, body, &headers))
            }
            401 | 403 => Err(EsiError::Unauthorized(status)),
            _ => Err(EsiError::Client(status)),
        }
    }

    fn build(&self, status: u16, body: Vec<u8>, headers: &HeaderMap) -> EsiResponse {
        EsiResponse {
            status,
            body,
            etag: header_string(headers, "etag"),
            last_modified: header_string(headers, "last-modified"),
            expires: header_string(headers, "expires").and_then(|v| parse_http_date(&v)),
            pages: header_u32(headers, "x-pages"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::ManualClock;
    use wiremock::matchers::{header, method, path};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    fn client(server: &MockServer, reserve: u32, max_body: u64) -> (Arc<ManualClock>, EsiClient) {
        let clock = Arc::new(ManualClock::new(UnixMillis(1_000_000)));
        let client = EsiClient::new(
            EsiConfig {
                base_url: Url::parse(&server.uri()).unwrap(),
                user_agent: "eve-companion-test/0.1 (contact@example.invalid)".into(),
                compatibility_date: "2026-12-01".into(),
                timeout: Duration::from_secs(5),
                token_reserve: reserve,
                max_body_bytes: max_body,
            },
            clock.clone(),
        )
        .unwrap();
        (clock, client)
    }

    #[test]
    fn http_dates_parse() {
        assert_eq!(
            parse_http_date("Tue, 15 Dec 2026 14:39:22 GMT"),
            Some(UnixMillis(1_797_345_562_000))
        );
        assert_eq!(
            parse_http_date("Thu, 01 Jan 1970 00:00:00 GMT"),
            Some(UnixMillis(0))
        );
        assert_eq!(parse_http_date("garbage"), None);
        assert_eq!(parse_http_date("Tue, 15 Foo 2026 14:39:22 GMT"), None);
        assert_eq!(parse_http_date("Tue, 15 Dec 2026 25:39:22 GMT"), None);
    }

    #[tokio::test]
    async fn sends_user_agent_and_compat_date() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/x"))
            .and(header(
                "user-agent",
                "eve-companion-test/0.1 (contact@example.invalid)",
            ))
            .and(header("x-compatibility-date", "2026-12-01"))
            .respond_with(ResponseTemplate::new(200).set_body_string("[]"))
            .expect(1)
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 1 << 20);
        let r = client.get("/x", "g", None).await.unwrap();
        assert_eq!(r.status, 200);
        assert_eq!(r.body, b"[]");
    }

    #[tokio::test]
    async fn parses_cache_and_page_headers() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("etag", "\"abc\"")
                    .insert_header("last-modified", "Tue, 15 Dec 2026 14:34:22 GMT")
                    .insert_header("expires", "Tue, 15 Dec 2026 14:39:22 GMT")
                    .insert_header("x-pages", "3")
                    .set_body_string("[]"),
            )
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 1 << 20);
        let r = client.get("/x", "g", None).await.unwrap();
        assert_eq!(r.etag.as_deref(), Some("\"abc\""));
        assert_eq!(
            r.last_modified.as_deref(),
            Some("Tue, 15 Dec 2026 14:34:22 GMT")
        );
        assert_eq!(r.expires, Some(UnixMillis(1_797_345_562_000)));
        assert_eq!(r.pages, Some(3));
    }

    #[tokio::test]
    async fn stats_count_outcomes_per_group() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(header("if-none-match", "\"abc\""))
            .respond_with(ResponseTemplate::new(304))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(200).set_body_string("[]"))
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 1 << 20);
        client.get("/x", "market-order", None).await.unwrap();
        client
            .get("/x", "market-order", Some("\"abc\""))
            .await
            .unwrap();
        assert_eq!(
            client.stats().snapshot(),
            vec![
                ("market-order".to_owned(), EsiOutcome::Ok, 1),
                ("market-order".to_owned(), EsiOutcome::NotModified, 1),
            ]
        );
    }

    #[tokio::test]
    async fn last_success_follows_the_clock_and_ignores_failures() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/ok"))
            .respond_with(ResponseTemplate::new(200).set_body_string("[]"))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path("/gone"))
            .respond_with(ResponseTemplate::new(500))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path("/same"))
            .respond_with(ResponseTemplate::new(304))
            .mount(&server)
            .await;
        let (clock, client) = client(&server, 0, 1 << 20);
        assert_eq!(client.stats().last_success(), None);
        client.get("/gone", "g", None).await.unwrap_err();
        assert_eq!(
            client.stats().last_success(),
            None,
            "an error is not a success"
        );
        client.get("/ok", "g", None).await.unwrap();
        assert_eq!(client.stats().last_success(), Some(UnixMillis(1_000_000)));
        clock.advance(Duration::from_secs(60));
        client.get("/gone", "g", None).await.unwrap_err();
        assert_eq!(client.stats().last_success(), Some(UnixMillis(1_000_000)));
        client.get("/same", "g", Some("\"e\"")).await.unwrap();
        assert_eq!(client.stats().last_success(), Some(UnixMillis(1_060_000)));
    }

    #[tokio::test]
    async fn not_modified_is_returned_not_an_error() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(header("if-none-match", "\"abc\""))
            .respond_with(ResponseTemplate::new(304).insert_header("etag", "\"abc\""))
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 1 << 20);
        let r = client.get("/x", "g", Some("\"abc\"")).await.unwrap();
        assert_eq!(r.status, 304);
        assert!(r.body.is_empty());
    }

    #[tokio::test]
    async fn too_many_requests_blocks_group_until_retry_after() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(429).insert_header("retry-after", "30"))
            .expect(1)
            .mount(&server)
            .await;
        let (clock, client) = client(&server, 0, 1 << 20);
        let err = client.get("/x", "market-order", None).await.unwrap_err();
        assert_eq!(
            err,
            EsiError::RateLimited {
                retry_after: Some(Duration::from_secs(30))
            }
        );
        // Blocked: no second request reaches the server (`expect(1)` above).
        let again = client.get("/x", "market-order", None).await.unwrap_err();
        assert!(matches!(again, EsiError::Throttled { .. }));
        // Other groups are unaffected until the block ends.
        clock.advance(Duration::from_secs(31));
        assert_eq!(client.budget().permit("market-order"), Permit::Go);
    }

    #[tokio::test]
    async fn budget_below_reserve_defers_without_a_request() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-ratelimit-remaining", "500")
                    .set_body_string("[]"),
            )
            .expect(1)
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 600, 1 << 20);
        client.get("/x", "market-order", None).await.unwrap();
        let err = client.get("/x", "market-order", None).await.unwrap_err();
        assert_eq!(err.category(), kernel::ErrorCategory::RateLimited);
        assert!(err.retry_after().is_some());
    }

    #[tokio::test]
    async fn low_error_limit_blocks_every_group() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-esi-error-limit-remain", "5")
                    .insert_header("x-esi-error-limit-reset", "20")
                    .set_body_string("[]"),
            )
            .expect(1)
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 1 << 20);
        client.get("/x", "a", None).await.unwrap();
        assert!(matches!(
            client.get("/x", "b", None).await.unwrap_err(),
            EsiError::Throttled { .. }
        ));
    }

    #[tokio::test]
    async fn server_errors_are_transient_client_errors_permanent() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/boom"))
            .respond_with(ResponseTemplate::new(503))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path("/gone"))
            .respond_with(ResponseTemplate::new(404))
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 1 << 20);
        let boom = client.get("/boom", "g", None).await.unwrap_err();
        assert_eq!(boom, EsiError::Server(503));
        assert_eq!(boom.category(), kernel::ErrorCategory::TransientInfra);
        let gone = client.get("/gone", "g", None).await.unwrap_err();
        assert_eq!(gone, EsiError::Client(404));
        assert_eq!(gone.category(), kernel::ErrorCategory::PermanentInfra);
    }

    #[tokio::test]
    async fn oversized_body_rejected() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(200).set_body_string("x".repeat(500)))
            .mount(&server)
            .await;
        let (_c, client) = client(&server, 0, 100);
        assert_eq!(
            client.get("/x", "g", None).await.unwrap_err(),
            EsiError::TooLarge
        );
    }

    #[tokio::test]
    async fn path_must_be_relative() {
        let server = MockServer::start().await;
        let (_c, client) = client(&server, 0, 1 << 20);
        for bad in [
            "http://evil.example/x",
            "//evil.example/x",
            "/a/../b",
            "x",
            "/a\\b",
            "",
        ] {
            assert!(
                matches!(client.get(bad, "g", None).await, Err(EsiError::Protocol(_))),
                "{bad}"
            );
        }
    }
}
