//! Character contracts (`esi-contracts.read_character_contracts.v1`). A list is complete or it is
//! an error: every page, one `Last-Modified`, one `X-Pages`. Items are read per contract. The
//! bearer token never appears in an error.

use kernel::{EveCharacterId, Isk, TypeId, UnixMillis};
use secrecy::SecretString;
use serde::Deserialize;
use serde_json::value::RawValue;

use super::{days_from_civil, parse_http_date, EsiClient, EsiError, EsiResponse};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiContract {
    pub contract_id: u64,
    /// ESI's `type` as sent (`item_exchange`, `courier`, `auction`, `loan`, `unknown`).
    pub kind: String,
    /// ESI's `status` as sent (`outstanding`, `in_progress`, `finished`, ...).
    pub status: String,
    pub issuer_id: u64,
    pub assignee_id: u64,
    pub acceptor_id: u64,
    pub for_corporation: bool,
    pub start_location_id: Option<u64>,
    pub end_location_id: Option<u64>,
    pub price: Isk,
    pub reward: Isk,
    pub collateral: Isk,
    /// Cubic metres times 1_000_000.
    pub volume_micro_m3: Option<u64>,
    pub days_to_complete: Option<u32>,
    pub title: String,
    pub date_issued: UnixMillis,
    pub date_expired: UnixMillis,
    pub date_accepted: Option<UnixMillis>,
    pub date_completed: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ContractsFetch {
    pub contracts: Vec<EsiContract>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    /// Rows dropped for missing or malformed fields.
    pub skipped_invalid: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiContractItem {
    pub record_id: u64,
    pub type_id: TypeId,
    pub quantity: u64,
    /// `true`: the issuer puts the item in; `false`: the issuer asks for it.
    pub is_included: bool,
    pub is_singleton: bool,
    /// ESI's `raw_quantity`: `-1` a singleton, `-2` a blueprint copy.
    pub raw_quantity: Option<i64>,
}

/// Most pages one character may span; a larger `X-Pages` is treated as a protocol error.
const MAX_PAGES: u32 = 500;
const CONTRACTS_GROUP: &str = "character-contracts";
const ITEMS_GROUP: &str = "character-contract-items";
/// The largest volume taken at face value, in cubic metres (anything beyond is a bad value).
const MAX_VOLUME_M3: f64 = 1.0e9;

#[derive(Deserialize)]
struct RawContract {
    contract_id: u64,
    #[serde(rename = "type")]
    kind: String,
    status: String,
    issuer_id: u64,
    #[serde(default)]
    assignee_id: u64,
    #[serde(default)]
    acceptor_id: u64,
    #[serde(default)]
    for_corporation: bool,
    start_location_id: Option<u64>,
    end_location_id: Option<u64>,
    price: Option<Box<RawValue>>,
    reward: Option<Box<RawValue>>,
    collateral: Option<Box<RawValue>>,
    volume: Option<f64>,
    days_to_complete: Option<u32>,
    #[serde(default)]
    title: String,
    date_issued: String,
    date_expired: String,
    date_accepted: Option<String>,
    date_completed: Option<String>,
}

#[derive(Deserialize)]
struct RawItem {
    record_id: u64,
    type_id: u32,
    quantity: u64,
    is_included: bool,
    #[serde(default)]
    is_singleton: bool,
    raw_quantity: Option<i64>,
}

/// `2026-12-15T05:58:09Z` as a timestamp.
pub(super) fn parse_iso(text: &str) -> Option<UnixMillis> {
    let bytes = text.as_bytes();
    if bytes.len() != 20
        || bytes[4] != b'-'
        || bytes[7] != b'-'
        || bytes[10] != b'T'
        || bytes[13] != b':'
        || bytes[16] != b':'
        || bytes[19] != b'Z'
    {
        return None;
    }
    let number = |from: usize, to: usize| text.get(from..to)?.parse::<i64>().ok();
    let (year, month, day) = (number(0, 4)?, number(5, 7)?, number(8, 10)?);
    let (hour, minute, second) = (number(11, 13)?, number(14, 16)?, number(17, 19)?);
    if !(1..=12).contains(&month)
        || !(1..=31).contains(&day)
        || hour > 23
        || minute > 59
        || second > 59
    {
        return None;
    }
    let days = days_from_civil(year, month, day);
    Some(UnixMillis(
        (days * 86_400 + hour * 3_600 + minute * 60 + second) * 1_000,
    ))
}

fn isk(raw: &Option<Box<RawValue>>) -> Option<Isk> {
    match raw {
        None => Some(Isk::from_hundredths(0)),
        Some(value) => Isk::parse(value.get())
            .ok()
            .filter(|isk| isk.hundredths() >= 0),
    }
}

fn parse_contract(raw: &RawValue) -> Option<EsiContract> {
    let r: RawContract = serde_json::from_str(raw.get()).ok()?;
    let volume_micro_m3 = match r.volume {
        None => None,
        Some(v) if v.is_finite() && (0.0..=MAX_VOLUME_M3).contains(&v) => {
            // Bounded above, so the rounded value fits.
            Some((v * 1_000_000.0).round() as u64)
        }
        Some(_) => return None,
    };
    Some(EsiContract {
        contract_id: r.contract_id,
        kind: r.kind,
        status: r.status,
        issuer_id: r.issuer_id,
        assignee_id: r.assignee_id,
        acceptor_id: r.acceptor_id,
        for_corporation: r.for_corporation,
        start_location_id: r.start_location_id,
        end_location_id: r.end_location_id,
        price: isk(&r.price)?,
        reward: isk(&r.reward)?,
        collateral: isk(&r.collateral)?,
        volume_micro_m3,
        days_to_complete: r.days_to_complete,
        title: r.title,
        date_issued: parse_iso(&r.date_issued)?,
        date_expired: parse_iso(&r.date_expired)?,
        date_accepted: match r.date_accepted {
            Some(text) => Some(parse_iso(&text)?),
            None => None,
        },
        date_completed: match r.date_completed {
            Some(text) => Some(parse_iso(&text)?),
            None => None,
        },
    })
}

fn elements(response: &EsiResponse) -> Result<Vec<Box<RawValue>>, EsiError> {
    serde_json::from_slice(&response.body)
        .map_err(|_| EsiError::Protocol("response is not a JSON array".into()))
}

impl EsiClient {
    /// Every contract of `character`. `Err` unless every page was read consistently.
    pub async fn character_contracts(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<ContractsFetch, EsiError> {
        let path = |page: u32| format!("/characters/{}/contracts?page={page}", character.get());
        let first = self.get_authed(&path(1), CONTRACTS_GROUP, token).await?;
        let last_modified = first.last_modified.clone();
        let pages = first.pages.unwrap_or(1);
        if pages == 0 || pages > MAX_PAGES {
            return Err(EsiError::Protocol("unexpected number of pages".into()));
        }
        let mut contracts = Vec::new();
        let mut skipped_invalid = 0;
        let mut collect = |response: &EsiResponse| -> Result<(), EsiError> {
            for element in elements(response)? {
                match parse_contract(&element) {
                    Some(contract) => contracts.push(contract),
                    None => skipped_invalid += 1,
                }
            }
            Ok(())
        };
        collect(&first)?;
        for page in 2..=pages {
            let next = self.get_authed(&path(page), CONTRACTS_GROUP, token).await?;
            if next.last_modified != last_modified {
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
        Ok(ContractsFetch {
            contracts,
            observed_at: last_modified.as_deref().and_then(parse_http_date),
            expires: first.expires,
            skipped_invalid,
        })
    }

    /// The items of one contract. `None` when ESI answers 404: the items are not available to
    /// this character (a courier has none; some exchanges are hidden).
    pub async fn contract_items(
        &self,
        character: EveCharacterId,
        contract_id: u64,
        token: &SecretString,
    ) -> Result<Option<Vec<EsiContractItem>>, EsiError> {
        let path = format!(
            "/characters/{}/contracts/{contract_id}/items",
            character.get()
        );
        let response = match self.get_authed(&path, ITEMS_GROUP, token).await {
            Ok(response) => response,
            Err(EsiError::Client(404)) => return Ok(None),
            Err(error) => return Err(error),
        };
        let mut items = Vec::new();
        for element in elements(&response)? {
            // One unreadable item makes the list unusable: a partial list would misprice.
            let r: RawItem = serde_json::from_str(element.get())
                .map_err(|_| EsiError::Protocol("contract item is not readable".into()))?;
            items.push(EsiContractItem {
                record_id: r.record_id,
                type_id: TypeId::new(r.type_id),
                quantity: r.quantity,
                is_included: r.is_included,
                is_singleton: r.is_singleton,
                raw_quantity: r.raw_quantity,
            });
        }
        Ok(Some(items))
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;
    use std::time::Duration;

    use kernel::{EveCharacterId, ManualClock, UnixMillis};
    use secrecy::SecretString;
    use url::Url;
    use wiremock::matchers::{header, method, path, query_param};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    use super::*;
    use crate::{EsiClient, EsiConfig, EsiError};

    const LM: &str = "Tue, 15 Dec 2026 14:34:22 GMT";
    const CHARACTER: u64 = 2_112_625_428;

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

    fn token() -> SecretString {
        SecretString::from("tok-secret-123".to_owned())
    }

    fn contract(id: u64, kind: &str, status: &str) -> String {
        format!(
            r#"{{"contract_id":{id},"type":"{kind}","status":"{status}","issuer_id":{CHARACTER},"issuer_corporation_id":9,"assignee_id":0,"acceptor_id":0,"availability":"personal","for_corporation":false,"start_location_id":60003760,"end_location_id":60008494,"price":1500000.5,"reward":250000,"collateral":0,"volume":12500.25,"days_to_complete":3,"title":"t","date_issued":"2026-12-15T05:58:09Z","date_expired":"2026-12-29T05:58:09Z","date_accepted":"2026-12-15T06:00:00Z"}}"#
        )
    }

    fn page(n: u32, pages: u32, lm: &str, rows: &[String]) -> Mock {
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/contracts")))
            .and(query_param("page", n.to_string()))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", pages.to_string().as_str())
                    .insert_header("last-modified", lm)
                    .set_body_string(format!("[{}]", rows.join(","))),
            )
    }

    async fn fetch(client: &EsiClient) -> Result<ContractsFetch, EsiError> {
        client
            .character_contracts(EveCharacterId::new(CHARACTER), &token())
            .await
    }

    #[tokio::test]
    async fn reads_every_page_with_bearer_and_exact_isk() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(header("authorization", "Bearer tok-secret-123"))
            .and(path(format!("/characters/{CHARACTER}/contracts")))
            .and(query_param("page", "1"))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", "2")
                    .insert_header("last-modified", LM)
                    .set_body_string(format!("[{}]", contract(1, "item_exchange", "outstanding"))),
            )
            .mount(&server)
            .await;
        page(2, 2, LM, &[contract(2, "courier", "in_progress")])
            .mount(&server)
            .await;
        let got = fetch(&client(&server)).await.unwrap();
        assert_eq!(got.contracts.len(), 2);
        let first = &got.contracts[0];
        assert_eq!(first.price.hundredths(), 150_000_050);
        assert_eq!(first.reward.hundredths(), 25_000_000);
        assert_eq!(first.volume_micro_m3, Some(12_500_250_000));
        assert_eq!(first.start_location_id, Some(60_003_760));
        assert_eq!(first.days_to_complete, Some(3));
        assert_eq!(first.date_accepted, Some(UnixMillis(1_797_314_400_000)));
        assert_eq!(first.date_completed, None);
        assert!(got.observed_at.is_some());
    }

    #[tokio::test]
    async fn a_page_set_that_changes_is_an_error_and_keeps_nothing() {
        let server = MockServer::start().await;
        page(1, 2, LM, &[contract(1, "item_exchange", "outstanding")])
            .mount(&server)
            .await;
        page(
            2,
            2,
            "Tue, 15 Dec 2026 14:39:22 GMT",
            &[contract(2, "courier", "outstanding")],
        )
        .mount(&server)
        .await;
        assert!(matches!(
            fetch(&client(&server)).await,
            Err(EsiError::Inconsistent(_))
        ));
    }

    #[tokio::test]
    async fn invalid_rows_are_counted_not_guessed() {
        let server = MockServer::start().await;
        page(
            1,
            1,
            LM,
            &[
                contract(1, "item_exchange", "outstanding"),
                r#"{"contract_id":2,"type":"courier"}"#.to_owned(),
            ],
        )
        .mount(&server)
        .await;
        let got = fetch(&client(&server)).await.unwrap();
        assert_eq!((got.contracts.len(), got.skipped_invalid), (1, 1));
    }

    #[tokio::test]
    async fn too_many_pages_is_a_protocol_error() {
        let server = MockServer::start().await;
        page(1, 501, LM, &[]).mount(&server).await;
        assert!(matches!(
            fetch(&client(&server)).await,
            Err(EsiError::Protocol(_))
        ));
    }

    #[tokio::test]
    async fn refused_token_error_never_shows_the_token() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(403))
            .mount(&server)
            .await;
        let err = fetch(&client(&server)).await.unwrap_err();
        assert!(matches!(err, EsiError::Unauthorized(403)));
        assert!(!format!("{err:?}{err}").contains("tok-secret-123"));
    }

    fn items_mock(contract_id: u64, response: ResponseTemplate) -> Mock {
        Mock::given(method("GET"))
            .and(path(format!(
                "/characters/{CHARACTER}/contracts/{contract_id}/items"
            )))
            .respond_with(response)
    }

    #[tokio::test]
    async fn items_are_parsed_with_their_flags() {
        let server = MockServer::start().await;
        items_mock(
            7,
            ResponseTemplate::new(200).set_body_string(
                r#"[{"record_id":1,"type_id":34,"quantity":500,"is_included":true,"is_singleton":false},
                    {"record_id":2,"type_id":999,"quantity":1,"raw_quantity":-2,"is_included":false,"is_singleton":true}]"#,
            ),
        )
        .mount(&server)
        .await;
        let items = client(&server)
            .contract_items(EveCharacterId::new(CHARACTER), 7, &token())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(items.len(), 2);
        assert!(items[0].is_included && !items[0].is_singleton);
        assert_eq!(items[0].quantity, 500);
        assert_eq!(items[1].raw_quantity, Some(-2));
        assert!(!items[1].is_included && items[1].is_singleton);
    }

    #[tokio::test]
    async fn a_404_means_items_are_not_available() {
        let server = MockServer::start().await;
        items_mock(7, ResponseTemplate::new(404))
            .mount(&server)
            .await;
        let got = client(&server)
            .contract_items(EveCharacterId::new(CHARACTER), 7, &token())
            .await
            .unwrap();
        assert_eq!(got, None);
    }

    #[tokio::test]
    async fn other_item_failures_stay_errors() {
        let server = MockServer::start().await;
        items_mock(7, ResponseTemplate::new(503))
            .mount(&server)
            .await;
        let got = client(&server)
            .contract_items(EveCharacterId::new(CHARACTER), 7, &token())
            .await;
        assert!(matches!(got, Err(EsiError::Server(503))));
    }
}
