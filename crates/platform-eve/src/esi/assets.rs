//! Character assets (`esi-assets.read_assets.v1`). A fetch is complete or it is an error: every
//! page, one `Last-Modified`, one `X-Pages`. The bearer token never appears in an error.

use kernel::{EveCharacterId, TypeId, UnixMillis};
use secrecy::SecretString;
use serde::Deserialize;
use serde_json::value::RawValue;

use super::{parse_http_date, EsiClient, EsiError, EsiResponse};

/// Most pages one character may span; a larger `X-Pages` is treated as a protocol error.
const MAX_PAGES: u32 = 500;
const ASSETS_GROUP: &str = "character-assets";

/// What a row's `location_id` refers to.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AssetLocationType {
    Station,
    SolarSystem,
    /// Another asset: a container, ship or the like.
    Item,
    /// A structure or anything else the character may not be able to name.
    Other,
}

impl AssetLocationType {
    fn parse(text: &str) -> Self {
        match text {
            "station" => Self::Station,
            "solar_system" => Self::SolarSystem,
            "item" => Self::Item,
            _ => Self::Other,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiAsset {
    pub item_id: u64,
    pub type_id: TypeId,
    pub quantity: u64,
    pub location_id: u64,
    pub location_type: AssetLocationType,
    /// ESI's `location_flag` as sent (`Hangar`, `Cargo`, `HiSlot0`, ...); unknown values are kept.
    pub location_flag: String,
    pub is_singleton: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AssetsFetch {
    pub assets: Vec<EsiAsset>,
    pub last_modified: Option<String>,
    /// `last_modified` as a timestamp: when ESI generated this list.
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    /// Rows dropped for missing or malformed fields.
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawAsset {
    item_id: u64,
    type_id: u32,
    quantity: u64,
    location_id: u64,
    location_type: String,
    location_flag: String,
    is_singleton: bool,
}

fn parse_asset(raw: &RawValue) -> Option<EsiAsset> {
    let r: RawAsset = serde_json::from_str(raw.get()).ok()?;
    Some(EsiAsset {
        item_id: r.item_id,
        type_id: TypeId::new(r.type_id),
        quantity: r.quantity,
        location_id: r.location_id,
        location_type: AssetLocationType::parse(&r.location_type),
        location_flag: r.location_flag,
        is_singleton: r.is_singleton,
    })
}

fn elements(response: &EsiResponse) -> Result<Vec<Box<RawValue>>, EsiError> {
    serde_json::from_slice(&response.body)
        .map_err(|_| EsiError::Protocol("response is not a JSON array".into()))
}

impl EsiClient {
    /// Every asset of `character`. `Err` unless every page was read consistently.
    pub async fn character_assets(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<AssetsFetch, EsiError> {
        let path = |page: u32| format!("/characters/{}/assets?page={page}", character.get());
        let first = self.get_authed(&path(1), ASSETS_GROUP, token).await?;
        let last_modified = first.last_modified.clone();
        let pages = first.pages.unwrap_or(1);
        if pages == 0 || pages > MAX_PAGES {
            return Err(EsiError::Protocol("unexpected number of pages".into()));
        }
        let mut assets = Vec::new();
        let mut skipped_invalid = 0;
        let mut collect = |response: &EsiResponse| -> Result<(), EsiError> {
            for element in elements(response)? {
                match parse_asset(&element) {
                    Some(asset) => assets.push(asset),
                    None => skipped_invalid += 1,
                }
            }
            Ok(())
        };
        collect(&first)?;
        for page in 2..=pages {
            let next = self.get_authed(&path(page), ASSETS_GROUP, token).await?;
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
        Ok(AssetsFetch {
            assets,
            observed_at: last_modified.as_deref().and_then(parse_http_date),
            last_modified,
            expires: first.expires,
            skipped_invalid,
        })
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

    fn row(item: u64, location: u64, location_type: &str, flag: &str) -> String {
        format!(
            r#"{{"item_id":{item},"type_id":34,"quantity":5,"location_id":{location},"location_type":"{location_type}","location_flag":"{flag}","is_singleton":false}}"#
        )
    }

    fn page(n: u32, pages: u32, lm: &str, rows: &[String]) -> Mock {
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/assets")))
            .and(query_param("page", n.to_string()))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", pages.to_string().as_str())
                    .insert_header("last-modified", lm)
                    .set_body_string(format!("[{}]", rows.join(","))),
            )
    }

    async fn fetch(client: &EsiClient) -> Result<AssetsFetch, EsiError> {
        client
            .character_assets(EveCharacterId::new(CHARACTER), &token())
            .await
    }

    #[tokio::test]
    async fn sends_bearer_and_error_debug_hides_it() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(header("authorization", "Bearer tok-secret-123"))
            .respond_with(ResponseTemplate::new(500))
            .expect(1)
            .mount(&server)
            .await;
        let err = fetch(&client(&server)).await.unwrap_err();
        assert!(!format!("{err:?}{err}").contains("tok-secret-123"));
    }

    #[tokio::test]
    async fn reads_all_pages_in_order() {
        let server = MockServer::start().await;
        page(1, 2, LM, &[row(1, 60003760, "station", "Hangar")])
            .mount(&server)
            .await;
        page(2, 2, LM, &[row(2, 1, "item", "Unlocked")])
            .mount(&server)
            .await;
        let got = fetch(&client(&server)).await.unwrap();
        let ids: Vec<u64> = got.assets.iter().map(|a| a.item_id).collect();
        assert_eq!(ids, vec![1, 2]);
        assert_eq!(got.assets[0].location_type, AssetLocationType::Station);
        assert_eq!(got.assets[1].location_type, AssetLocationType::Item);
        assert_eq!(got.assets[1].location_flag, "Unlocked");
        assert_eq!(got.observed_at, Some(UnixMillis(1_797_345_262_000)));
    }

    #[tokio::test]
    async fn page_failure_discards_everything() {
        let server = MockServer::start().await;
        page(1, 3, LM, &[row(1, 1, "station", "Hangar")])
            .mount(&server)
            .await;
        page(2, 3, LM, &[row(2, 1, "station", "Hangar")])
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(query_param("page", "3"))
            .respond_with(ResponseTemplate::new(503))
            .mount(&server)
            .await;
        assert_eq!(fetch(&client(&server)).await, Err(EsiError::Server(503)));
    }

    #[tokio::test]
    async fn last_modified_change_is_inconsistent() {
        let server = MockServer::start().await;
        page(1, 2, LM, &[row(1, 1, "station", "Hangar")])
            .mount(&server)
            .await;
        page(
            2,
            2,
            "Tue, 15 Dec 2026 14:35:22 GMT",
            &[row(2, 1, "station", "Hangar")],
        )
        .mount(&server)
        .await;
        assert!(matches!(
            fetch(&client(&server)).await,
            Err(EsiError::Inconsistent(_))
        ));
    }

    #[tokio::test]
    async fn x_pages_change_is_inconsistent() {
        let server = MockServer::start().await;
        page(1, 2, LM, &[row(1, 1, "station", "Hangar")])
            .mount(&server)
            .await;
        page(2, 3, LM, &[row(2, 1, "station", "Hangar")])
            .mount(&server)
            .await;
        assert!(matches!(
            fetch(&client(&server)).await,
            Err(EsiError::Inconsistent(_))
        ));
    }

    #[tokio::test]
    async fn bad_rows_are_counted_not_fatal() {
        let server = MockServer::start().await;
        let bad = r#"{"item_id":9,"type_id":34}"#.to_owned();
        page(1, 1, LM, &[row(1, 1, "station", "Hangar"), bad])
            .mount(&server)
            .await;
        let got = fetch(&client(&server)).await.unwrap();
        assert_eq!(got.assets.len(), 1);
        assert_eq!(got.skipped_invalid, 1);
    }

    #[tokio::test]
    async fn unknown_location_type_maps_to_other() {
        let server = MockServer::start().await;
        page(1, 1, LM, &[row(1, 1_000_000_000_001, "other", "Hangar")])
            .mount(&server)
            .await;
        let got = fetch(&client(&server)).await.unwrap();
        assert_eq!(got.assets[0].location_type, AssetLocationType::Other);
    }

    #[tokio::test]
    async fn unauthorized_maps_to_unauthorized() {
        for status in [401, 403] {
            let server = MockServer::start().await;
            Mock::given(method("GET"))
                .respond_with(ResponseTemplate::new(status))
                .mount(&server)
                .await;
            assert_eq!(
                fetch(&client(&server)).await,
                Err(EsiError::Unauthorized(status))
            );
        }
    }

    #[tokio::test]
    async fn too_many_pages_is_a_protocol_error() {
        let server = MockServer::start().await;
        page(1, 10_000, LM, &[]).mount(&server).await;
        assert!(matches!(
            fetch(&client(&server)).await,
            Err(EsiError::Protocol(_))
        ));
    }
}
