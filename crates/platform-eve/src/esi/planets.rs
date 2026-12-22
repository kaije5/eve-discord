//! Character planetary colonies (`esi-planets.manage_planets.v1`). Despite the scope's name this
//! reads only: `GET /characters/{id}/planets/` and `GET /characters/{id}/planets/{planet_id}/`.
//! A fetch is complete or an error: every listed colony's layout is read, or nothing is returned.
//! The bearer token never appears in an error.

use kernel::{EveCharacterId, TypeId, UnixMillis};
use secrecy::SecretString;
use serde::Deserialize;

use super::contracts::parse_iso;
use super::{EsiClient, EsiError};

const PLANETS_GROUP: &str = "character-planets";
/// More colonies than a character can own (six at most with the highest skills); a larger list is
/// a protocol error, not something to fetch.
const MAX_PLANETS: usize = 30;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiPlanetSummary {
    pub planet_id: u64,
    pub planet_type: String,
    pub solar_system_id: u64,
    pub upgrade_level: u8,
    pub last_update: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiPin {
    pub pin_id: u64,
    pub type_id: TypeId,
    pub contents: Option<Vec<(TypeId, u64)>>,
    pub extractor: Option<EsiExtractor>,
    pub factory_schematic: Option<Option<u32>>,
    pub install_time: Option<UnixMillis>,
    pub expiry_time: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiExtractor {
    pub product_type: Option<TypeId>,
    pub cycle_secs: u64,
    pub qty_per_cycle: u64,
    pub heads: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiRoute {
    pub route_id: u64,
    pub source: u64,
    pub destination: u64,
    pub content_type: TypeId,
    pub quantity: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiLayout {
    pub summary: EsiPlanetSummary,
    pub pins: Vec<EsiPin>,
    pub routes: Vec<EsiRoute>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanetsFetch {
    pub layouts: Vec<EsiLayout>,
    /// When ESI's cache for the colony list ends.
    pub expires: Option<UnixMillis>,
}

#[derive(Deserialize)]
struct RawSummary {
    planet_id: u64,
    planet_type: String,
    solar_system_id: u64,
    upgrade_level: u8,
    last_update: String,
}

#[derive(Deserialize)]
struct RawLayout {
    // Both are required: an object without them is not an empty colony but a malformed response,
    // and must not replace the last good layout.
    pins: Vec<RawPin>,
    routes: Vec<RawRoute>,
}

#[derive(Deserialize)]
struct RawPin {
    pin_id: u64,
    type_id: u32,
    contents: Option<Vec<RawStack>>,
    extractor_details: Option<RawExtractor>,
    factory_details: Option<RawFactory>,
    install_time: Option<String>,
    expiry_time: Option<String>,
}

#[derive(Deserialize)]
struct RawStack {
    type_id: u32,
    amount: u64,
}

#[derive(Deserialize)]
struct RawExtractor {
    cycle_time: Option<u64>,
    #[serde(default)]
    head_count: u32,
    product_type_id: Option<u32>,
    qty_per_cycle: Option<u64>,
}

#[derive(Deserialize)]
struct RawFactory {
    schematic_id: Option<u32>,
}

#[derive(Deserialize)]
struct RawRoute {
    route_id: u64,
    source_pin_id: u64,
    destination_pin_id: u64,
    content_type_id: u32,
    quantity: u64,
}

fn protocol(what: &str) -> EsiError {
    EsiError::Protocol(what.into())
}

fn time(text: &Option<String>) -> Result<Option<UnixMillis>, EsiError> {
    text.as_deref()
        .map(|t| parse_iso(t).ok_or_else(|| protocol("invalid timestamp")))
        .transpose()
}

fn pin(raw: RawPin) -> Result<EsiPin, EsiError> {
    Ok(EsiPin {
        pin_id: raw.pin_id,
        type_id: TypeId::new(raw.type_id),
        contents: raw.contents.map(|c| {
            c.into_iter()
                .map(|s| (TypeId::new(s.type_id), s.amount))
                .collect()
        }),
        extractor: raw.extractor_details.map(|e| EsiExtractor {
            product_type: e.product_type_id.map(TypeId::new),
            cycle_secs: e.cycle_time.unwrap_or(0),
            qty_per_cycle: e.qty_per_cycle.unwrap_or(0),
            heads: e.head_count,
        }),
        factory_schematic: raw.factory_details.map(|f| f.schematic_id),
        install_time: time(&raw.install_time)?,
        expiry_time: time(&raw.expiry_time)?,
    })
}

impl EsiClient {
    /// Every colony of `character` with its layout. `Err` unless all of it was read.
    pub async fn character_planets(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<PlanetsFetch, EsiError> {
        let list_path = format!("/characters/{}/planets/", character.get());
        let list = self.get_authed(&list_path, PLANETS_GROUP, token).await?;
        let summaries: Vec<RawSummary> = serde_json::from_slice(&list.body)
            .map_err(|_| protocol("response is not a list of colonies"))?;
        if summaries.len() > MAX_PLANETS {
            return Err(protocol("unexpected number of colonies"));
        }
        let mut layouts = Vec::with_capacity(summaries.len());
        for s in summaries {
            let summary = EsiPlanetSummary {
                planet_id: s.planet_id,
                planet_type: s.planet_type,
                solar_system_id: s.solar_system_id,
                upgrade_level: s.upgrade_level,
                last_update: parse_iso(&s.last_update)
                    .ok_or_else(|| protocol("invalid timestamp"))?,
            };
            let path = format!("{list_path}{}/", s.planet_id);
            let response = self.get_authed(&path, PLANETS_GROUP, token).await?;
            let raw: RawLayout = serde_json::from_slice(&response.body)
                .map_err(|_| protocol("response is not a colony layout"))?;
            layouts.push(EsiLayout {
                summary,
                pins: raw.pins.into_iter().map(pin).collect::<Result<_, _>>()?,
                routes: raw
                    .routes
                    .into_iter()
                    .map(|r| EsiRoute {
                        route_id: r.route_id,
                        source: r.source_pin_id,
                        destination: r.destination_pin_id,
                        content_type: TypeId::new(r.content_type_id),
                        quantity: r.quantity,
                    })
                    .collect(),
            });
        }
        Ok(PlanetsFetch {
            layouts,
            expires: list.expires,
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
    use wiremock::matchers::{header, method, path};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    use super::*;
    use crate::{EsiClient, EsiConfig, EsiError};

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

    const LIST: &str = r#"[
      {"planet_id":40000001,"planet_type":"barren","solar_system_id":30000001,
       "upgrade_level":4,"num_pins":3,"owner_id":1,"last_update":"2026-12-22T10:00:00Z"},
      {"planet_id":40000002,"planet_type":"lava","solar_system_id":30000001,
       "upgrade_level":3,"num_pins":1,"owner_id":1,"last_update":"2026-12-22T09:00:00Z"}]"#;

    const LAYOUT_1: &str = r#"{"links":[],"pins":[
      {"pin_id":1,"type_id":2848,"latitude":0.1,"longitude":0.2,
       "install_time":"2026-12-21T10:00:00Z","expiry_time":"2026-12-23T10:00:00Z",
       "extractor_details":{"cycle_time":1800,"head_count":4,"product_type_id":2268,"qty_per_cycle":100,"heads":[]}},
      {"pin_id":2,"type_id":2473,"contents":[{"type_id":2268,"amount":300}]},
      {"pin_id":3,"type_id":2470,"factory_details":{"schematic_id":65},"contents":[]}],
      "routes":[{"route_id":10,"source_pin_id":1,"destination_pin_id":2,"content_type_id":2268,"quantity":100}]}"#;

    const LAYOUT_2: &str = r#"{"links":[],"pins":[{"pin_id":7,"type_id":2254}],"routes":[]}"#;

    async fn mount_ok(server: &MockServer) {
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/planets/")))
            .and(header("authorization", "Bearer tok-secret-123"))
            .respond_with(ResponseTemplate::new(200).set_body_string(LIST))
            .mount(server)
            .await;
        for (id, body) in [(40_000_001, LAYOUT_1), (40_000_002, LAYOUT_2)] {
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/planets/{id}/")))
                .respond_with(ResponseTemplate::new(200).set_body_string(body))
                .mount(server)
                .await;
        }
    }

    async fn fetch(server: &MockServer) -> Result<PlanetsFetch, EsiError> {
        client(server)
            .character_planets(EveCharacterId::new(CHARACTER), &token())
            .await
    }

    #[tokio::test]
    async fn lists_planets_and_reads_each_layout() {
        let server = MockServer::start().await;
        mount_ok(&server).await;
        let got = fetch(&server).await.unwrap();
        assert_eq!(got.layouts.len(), 2);
        let first = &got.layouts[0];
        assert_eq!(first.summary.planet_id, 40_000_001);
        assert_eq!(first.summary.planet_type, "barren");
        assert_eq!(first.summary.upgrade_level, 4);
        assert_eq!(first.summary.last_update, UnixMillis(1_797_933_600_000));
        let extractor = &first.pins[0];
        assert_eq!(extractor.extractor.as_ref().unwrap().qty_per_cycle, 100);
        assert_eq!(extractor.expiry_time, Some(UnixMillis(1_798_020_000_000)));
        assert_eq!(first.pins[1].contents, Some(vec![(TypeId::new(2268), 300)]));
        // No contents key: unobserved, not empty.
        assert_eq!(extractor.contents, None);
        assert_eq!(first.pins[2].factory_schematic, Some(Some(65)));
        assert_eq!(first.routes[0].content_type, TypeId::new(2268));
        assert!(got.layouts[1].routes.is_empty());
    }

    #[tokio::test]
    async fn one_failed_layout_discards_everything() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/planets/")))
            .respond_with(ResponseTemplate::new(200).set_body_string(LIST))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/planets/40000001/")))
            .respond_with(ResponseTemplate::new(200).set_body_string(LAYOUT_1))
            .mount(&server)
            .await;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/planets/40000002/")))
            .respond_with(ResponseTemplate::new(503))
            .mount(&server)
            .await;
        assert_eq!(fetch(&server).await, Err(EsiError::Server(503)));
    }

    #[tokio::test]
    async fn a_layout_without_pins_or_routes_is_a_protocol_error() {
        // `{}` is not an empty colony: the caller keeps its last good layout instead.
        for body in ["{}", r#"{"pins":[]}"#, r#"{"routes":[]}"#] {
            let server = MockServer::start().await;
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/planets/")))
                .respond_with(ResponseTemplate::new(200).set_body_string(LIST))
                .mount(&server)
                .await;
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/planets/40000001/")))
                .respond_with(ResponseTemplate::new(200).set_body_string(LAYOUT_1))
                .mount(&server)
                .await;
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/planets/40000002/")))
                .respond_with(ResponseTemplate::new(200).set_body_string(body))
                .mount(&server)
                .await;
            assert!(
                matches!(fetch(&server).await, Err(EsiError::Protocol(_))),
                "{body}"
            );
        }
    }

    #[tokio::test]
    async fn an_explicitly_empty_layout_is_still_an_empty_colony() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/planets/")))
            .respond_with(ResponseTemplate::new(200).set_body_string(LIST))
            .mount(&server)
            .await;
        for id in [40_000_001, 40_000_002] {
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/planets/{id}/")))
                .respond_with(
                    ResponseTemplate::new(200).set_body_string(r#"{"pins":[],"routes":[]}"#),
                )
                .mount(&server)
                .await;
        }
        let got = fetch(&server).await.unwrap();
        assert!(got.layouts.iter().all(|l| l.pins.is_empty()));
    }

    #[tokio::test]
    async fn malformed_list_is_a_protocol_error() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(200).set_body_string("{}"))
            .mount(&server)
            .await;
        assert!(matches!(fetch(&server).await, Err(EsiError::Protocol(_))));
    }

    #[tokio::test]
    async fn bad_timestamp_in_a_layout_is_a_protocol_error() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/planets/")))
            .respond_with(ResponseTemplate::new(200).set_body_string(LIST))
            .mount(&server)
            .await;
        for id in [40_000_001, 40_000_002] {
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/planets/{id}/")))
                .respond_with(ResponseTemplate::new(200).set_body_string(
                    r#"{"pins":[{"pin_id":7,"type_id":1,"expiry_time":"yesterday"}],"routes":[]}"#,
                ))
                .mount(&server)
                .await;
        }
        assert!(matches!(fetch(&server).await, Err(EsiError::Protocol(_))));
    }

    #[tokio::test]
    async fn bearer_token_is_never_in_an_error() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(500))
            .mount(&server)
            .await;
        let err = fetch(&server).await.unwrap_err();
        assert!(!format!("{err:?}{err}").contains("tok-secret-123"));
    }

    #[tokio::test]
    async fn unauthorized_is_reported_as_such() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .respond_with(ResponseTemplate::new(403))
            .mount(&server)
            .await;
        assert!(matches!(
            fetch(&server).await,
            Err(EsiError::Unauthorized(_))
        ));
    }
}
