//! The trip routes (`/api/v1/trips`): session, origin and anti-forgery checks, parsing, error
//! mapping and the JSON shape. The console is a recording fake: what the trip rules decide is
//! tested in `modules/logistics`.

use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    Channel, CustodyEvent, DiscordUserId, EventKind, ExitKind, ExitReport, ExitState, ExitView,
    GroupKey, HoldSpec, HoldView, Leg, LineView, NewLine, NewTrip, RouteNote, StockSource,
    Suggestion, TripConsole, TripEdit, TripError, TripPhase, TripSummary, TripView, TypeId,
    UnixMillis, WorkspaceId,
};

use super::*;

const TRIP: &str = "dddddddddddddddddddddddddddddddd";
const LINE: &str = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee";
const HOLD: &str = "ffffffffffffffffffffffffffffffff";

#[derive(Default)]
struct FakeTrips {
    calls: Mutex<Vec<(WorkspaceId, String)>>,
    error: Mutex<Option<TripError>>,
}

fn sample() -> TripView {
    TripView {
        id: TRIP.into(),
        name: "Jita run".into(),
        version: 4,
        phase: TripPhase::PartiallyPickedUp,
        custody_open: true,
        origin_label: "Home".into(),
        destination_label: "Jita".into(),
        outbound: RouteNote {
            gate_jumps: Some(9),
            wormhole_crossings: None,
        },
        inbound: RouteNote::default(),
        exit: Some(ExitView {
            label: "K162".into(),
            kind: ExitKind::Wormhole,
            reported_at: UnixMillis(1_765_000_000_000),
            state: ExitState::Stale,
        }),
        holds: vec![HoldView {
            id: HOLD.into(),
            name: "Gas hold".into(),
            capacity_micro_m3: 5_000_000_000,
            accepted: Some(vec![TypeId::new(25_268)]),
            used_outbound_micro_m3: 100_000,
            used_return_micro_m3: 0,
        }],
        lines: vec![
            LineView {
                id: LINE.into(),
                leg: Leg::Outbound,
                type_id: TypeId::new(34),
                type_name: Some("Tritanium".into()),
                quantity: 50,
                hold_id: HOLD.into(),
                loaded_volume_micro_m3: 500_000,
                source: Some(GroupKey {
                    source: StockSource::Character(kernel::EveCharacterId::new(5)),
                    location_id: 60_003_760,
                    type_id: TypeId::new(34),
                }),
                requirement_ref: "manual".into(),
                value_limit_hundredths: None,
                allocated: true,
                collected: 50,
                delivered: 10,
                returned: 0,
                lost: 0,
            },
            LineView {
                id: "11111111111111111111111111111111".into(),
                leg: Leg::Return,
                type_id: TypeId::new(34),
                type_name: None,
                quantity: 20,
                hold_id: HOLD.into(),
                loaded_volume_micro_m3: 200_000,
                source: None,
                requirement_ref: "build A".into(),
                value_limit_hundredths: Some(1_500_000),
                allocated: true,
                collected: 0,
                delivered: 0,
                returned: 0,
                lost: 0,
            },
        ],
        history: vec![CustodyEvent {
            at: UnixMillis(1_765_000_001_000),
            kind: EventKind::Collected,
            type_id: TypeId::new(34),
            quantity: 50,
            total_after: 50,
            channel: Channel::Discord,
        }],
        dispatch_enabled: true,
    }
}

impl FakeTrips {
    fn answer(&self, w: &WorkspaceId, call: String) -> Result<TripView, TripError> {
        self.calls.lock().unwrap().push((w.clone(), call));
        match self.error.lock().unwrap().take() {
            Some(error) => Err(error),
            None => Ok(sample()),
        }
    }
    fn last(&self) -> String {
        self.calls
            .lock()
            .unwrap()
            .last()
            .map(|(_, c)| c.clone())
            .unwrap_or_default()
    }
    fn count(&self) -> usize {
        self.calls.lock().unwrap().len()
    }
}

type Reply<'a, T> = BoxFuture<'a, Result<T, TripError>>;

impl TripConsole for FakeTrips {
    fn list<'a>(&'a self, w: &'a WorkspaceId) -> Reply<'a, Vec<TripSummary>> {
        Box::pin(async move {
            self.answer(w, "list".into())?;
            Ok(vec![TripSummary {
                id: TRIP.into(),
                name: "Jita run".into(),
                version: 4,
                phase: TripPhase::Allocated,
                custody_open: false,
                updated_at: UnixMillis(1_765_000_000_000),
                to_collect: 70,
                in_custody: 0,
            }])
        })
    }
    fn get<'a>(&'a self, w: &'a WorkspaceId, trip: &'a str) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("get {trip}")) })
    }
    fn create<'a>(&'a self, w: &'a WorkspaceId, new: NewTrip) -> Reply<'a, TripView> {
        Box::pin(async move {
            self.answer(
                w,
                format!(
                    "create {}|{}|{}",
                    new.name, new.origin_label, new.destination_label
                ),
            )
        })
    }
    fn edit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        v: u64,
        e: TripEdit,
    ) -> Reply<'a, TripView> {
        Box::pin(async move {
            self.answer(
                w,
                format!(
                    "edit {trip} {v} {}|{}|{} out {:?}/{:?} in {:?}/{:?}",
                    e.name,
                    e.origin_label,
                    e.destination_label,
                    e.outbound.gate_jumps,
                    e.outbound.wormhole_crossings,
                    e.inbound.gate_jumps,
                    e.inbound.wormhole_crossings
                ),
            )
        })
    }
    fn add_hold<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        v: u64,
        h: HoldSpec,
    ) -> Reply<'a, TripView> {
        Box::pin(async move {
            let accepted = h
                .accepted
                .map(|l| l.iter().map(|t| t.get()).collect::<Vec<_>>());
            self.answer(
                w,
                format!(
                    "add_hold {trip} {v} {} {} {accepted:?}",
                    h.name, h.capacity_micro_m3
                ),
            )
        })
    }
    fn remove_hold<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        v: u64,
        hold: &'a str,
    ) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("remove_hold {trip} {v} {hold}")) })
    }
    fn report_exit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        v: u64,
        x: ExitReport,
    ) -> Reply<'a, TripView> {
        Box::pin(async move {
            self.answer(
                w,
                format!("report_exit {trip} {v} {} {:?}", x.label, x.kind),
            )
        })
    }
    fn add_line<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        v: u64,
        l: NewLine,
    ) -> Reply<'a, TripView> {
        Box::pin(async move {
            self.answer(
                w,
                format!(
                    "add_line {trip} {v} {:?} {} {} {} {:?} {} {:?}",
                    l.leg,
                    l.hold_id,
                    l.type_id.get(),
                    l.quantity,
                    l.source,
                    l.requirement_ref,
                    l.value_limit_hundredths
                ),
            )
        })
    }
    fn remove_line<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        v: u64,
        line: &'a str,
    ) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("remove_line {trip} {v} {line}")) })
    }
    fn allocate<'a>(&'a self, w: &'a WorkspaceId, trip: &'a str, v: u64) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("allocate {trip} {v}")) })
    }
    fn collect<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        e: u64,
        t: u64,
        c: Channel,
    ) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("collect {line} {e} {t} {c:?}")) })
    }
    fn deliver<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        e: u64,
        t: u64,
        c: Channel,
    ) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("deliver {line} {e} {t} {c:?}")) })
    }
    fn resolve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        e: u64,
        t: u64,
        lost: bool,
        c: Channel,
    ) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("resolve {line} {e} {t} {lost} {c:?}")) })
    }
    fn cancel<'a>(&'a self, w: &'a WorkspaceId, trip: &'a str, v: u64) -> Reply<'a, TripView> {
        Box::pin(async move { self.answer(w, format!("cancel {trip} {v}")) })
    }
    fn suggestions<'a>(&'a self, w: &'a WorkspaceId, trip: &'a str) -> Reply<'a, Vec<Suggestion>> {
        Box::pin(async move {
            self.answer(w, format!("suggestions {trip}"))?;
            Ok(vec![Suggestion {
                group: GroupKey {
                    source: StockSource::Manual,
                    location_id: 60_003_760,
                    type_id: TypeId::new(34),
                },
                type_name: Some("Tritanium".into()),
                location_label: Some("Home".into()),
                available: 60,
                fits: Some(40),
            }])
        })
    }
    fn open_trips_for_discord<'a>(&'a self, _u: DiscordUserId) -> Reply<'a, Vec<TripView>> {
        Box::pin(async { Ok(Vec::new()) })
    }
}

async fn trips_app() -> (Router, Harness, Arc<FakeTrips>, String, String, WorkspaceId) {
    let fake = Arc::new(FakeTrips::default());
    let console = fake.clone();
    let h = harness_configured(100, move |svc| svc.with_trips(console)).await;
    let app = callback_router(h.svc.clone(), CALLBACK, Some(settings()));
    let cookie = sign_in(&app, &h, claim(5, "Pilot", "owner")).await;
    let me = get(&app, "/api/v1/me", Some(&cookie)).await.json();
    let csrf = me["csrf_token"].as_str().unwrap().to_owned();
    let w = me["workspace"]["id"].as_str().unwrap().parse().unwrap();
    (app, h, fake, cookie, csrf, w)
}

async fn call(
    app: &Router,
    method: Method,
    uri: &str,
    csrf: &str,
    cookie: &str,
    body: Option<&str>,
) -> Response {
    let mut request = Request::builder()
        .method(method)
        .uri(uri)
        .header(header::ORIGIN, ORIGIN)
        .header("x-csrf-token", csrf)
        .header(header::COOKIE, cookie);
    if body.is_some() {
        request = request.header(header::CONTENT_TYPE, "application/json");
    }
    send(
        app,
        request
            .body(Body::from(body.unwrap_or_default().to_owned()))
            .unwrap(),
    )
    .await
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn trips_need_a_session_and_do_not_exist_when_the_module_is_off() {
    let (app, _h, fake, ..) = trips_app().await;
    assert_eq!(
        get(&app, "/api/v1/trips", None).await.status,
        StatusCode::UNAUTHORIZED
    );
    assert_eq!(fake.count(), 0);
    let h = harness().await;
    let off = callback_router(h.svc.clone(), CALLBACK, Some(settings()));
    let cookie = sign_in(&off, &h, claim(5, "Pilot", "owner")).await;
    let res = get(&off, "/api/v1/trips", Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
    assert_eq!(res.json()["error"], "not_found");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_trip_json_carries_every_unit_and_hides_nothing_as_zero() {
    let (app, _h, fake, cookie, _csrf, w) = trips_app().await;
    let res = get(&app, &format!("/api/v1/trips/{TRIP}"), Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::OK, "{}", res.body);
    assert_private(&res);
    assert_eq!(
        fake.calls.lock().unwrap()[0].0,
        w,
        "the workspace comes from the session"
    );
    let t = res.json();
    assert_eq!(
        (t["id"].as_str(), t["version"].as_u64(), t["phase"].as_str()),
        (Some(TRIP), Some(4), Some("partially_picked_up"))
    );
    assert_eq!(t["custody_open"], true);
    assert_eq!(
        t["outbound"],
        serde_json::json!({ "gate_jumps": 9, "wormhole_crossings": null })
    );
    assert_eq!(t["exit"]["state"], "stale");
    assert_eq!(t["exit"]["kind"], "wormhole");
    assert_eq!(t["exit"]["reported_at_unix_ms"], "1765000000000");
    assert_eq!(t["holds"][0]["accepted"], serde_json::json!([25268]));
    assert_eq!(t["holds"][0]["capacity_micro_m3"], "5000000000");
    let out = &t["lines"][0];
    assert_eq!(out["leg"], "outbound");
    assert_eq!(
        out["source"],
        serde_json::json!({ "kind": "character", "character_id": "5", "location_id": "60003760" })
    );
    assert_eq!(
        (
            out["quantity"].as_u64(),
            out["collected"].as_u64(),
            out["delivered"].as_u64(),
            out["in_custody"].as_u64()
        ),
        (Some(50), Some(50), Some(10), Some(40))
    );
    let back = &t["lines"][1];
    assert_eq!(back["source"], serde_json::Value::Null);
    assert_eq!(back["value_limit_hundredths"], "1500000");
    assert_eq!(t["history"][0]["channel"], "discord");
    assert_eq!(t["history"][0]["kind"], "collected");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_list_and_suggestions_are_plain_reads() {
    let (app, _h, _fake, cookie, ..) = trips_app().await;
    let list = get(&app, "/api/v1/trips", Some(&cookie)).await.json();
    assert_eq!(list["trips"][0]["phase"], "allocated");
    assert_eq!(list["trips"][0]["to_collect"], 70);
    let sug = get(
        &app,
        &format!("/api/v1/trips/{TRIP}/suggestions"),
        Some(&cookie),
    )
    .await
    .json();
    assert_eq!(sug["suggestions"][0]["source"], "manual");
    assert_eq!(sug["suggestions"][0]["available"], 60);
    assert_eq!(sug["suggestions"][0]["fits"], 40);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_change_needs_the_origin_the_anti_forgery_token_and_a_session() {
    let (app, _h, fake, cookie, csrf, _w) = trips_app().await;
    let body = r#"{"name":"A","origin":"B","destination":"C"}"#;
    let no_origin = send(
        &app,
        Request::builder()
            .method(Method::POST)
            .uri("/api/v1/trips")
            .header(header::COOKIE, &cookie)
            .header("x-csrf-token", &csrf)
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(body))
            .unwrap(),
    )
    .await;
    assert_eq!(no_origin.status, StatusCode::FORBIDDEN);
    let bad_csrf = call(
        &app,
        Method::POST,
        "/api/v1/trips",
        "wrong",
        &cookie,
        Some(body),
    )
    .await;
    assert_eq!(bad_csrf.status, StatusCode::FORBIDDEN);
    let no_session = call(&app, Method::POST, "/api/v1/trips", &csrf, "", Some(body)).await;
    assert_eq!(no_session.status, StatusCode::UNAUTHORIZED);
    assert_eq!(fake.count(), 0, "nothing reached the console");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn every_change_passes_the_parsed_values_to_the_console() {
    let (app, _h, fake, cookie, csrf, _w) = trips_app().await;
    let t = format!("/api/v1/trips/{TRIP}");
    let cases: Vec<(Method, String, &str, String)> = vec![
        (Method::POST, "/api/v1/trips".into(), r#"{"name":" Run ","origin":"Home","destination":"Jita"}"#, "create  Run |Home|Jita".to_owned()),
        (Method::PUT, t.clone(), r#"{"version":4,"name":"R","origin":"H","destination":"J","outbound":{"gate_jumps":9,"wormhole_crossings":null},"inbound":{"gate_jumps":null,"wormhole_crossings":1}}"#,
            format!("edit {TRIP} 4 R|H|J out Some(9)/None in None/Some(1)")),
        (Method::POST, format!("{t}/holds"), r#"{"version":4,"name":"Gas","capacity_m3":"1234.5","accepted":[25268,81143]}"#,
            format!("add_hold {TRIP} 4 Gas 1234500000 Some([25268, 81143])")),
        (Method::POST, format!("{t}/holds"), r#"{"version":4,"name":"Cargo","capacity_m3":"10","accepted":null}"#,
            format!("add_hold {TRIP} 4 Cargo 10000000 None")),
        (Method::DELETE, format!("{t}/holds/{HOLD}?version=4"), "", format!("remove_hold {TRIP} 4 {HOLD}")),
        (Method::PUT, format!("{t}/exit"), r#"{"version":4,"label":"K162","kind":"wormhole"}"#, format!("report_exit {TRIP} 4 K162 Wormhole")),
        (Method::POST, format!("{t}/lines"), r#"{"version":4,"leg":"return","hold_id":"ffffffffffffffffffffffffffffffff","type_id":34,"quantity":20,"requirement_ref":"build A","value_limit_hundredths":"1500000"}"#,
            format!("add_line {TRIP} 4 Return {HOLD} 34 20 None build A Some(1500000)")),
        (Method::POST, format!("{t}/lines"), r#"{"version":4,"leg":"outbound","hold_id":"ffffffffffffffffffffffffffffffff","type_id":34,"quantity":5,"source":{"kind":"character","character_id":"5","location_id":"60003760"},"requirement_ref":""}"#,
            format!("add_line {TRIP} 4 Outbound {HOLD} 34 5 Some(GroupKey {{ source: Character(EveCharacterId(5)), location_id: 60003760, type_id: TypeId(34) }}) {} None", "")),
        (Method::DELETE, format!("{t}/lines/{LINE}?version=4"), "", format!("remove_line {TRIP} 4 {LINE}")),
        (Method::POST, format!("{t}/allocate"), r#"{"version":4}"#, format!("allocate {TRIP} 4")),
        (Method::POST, format!("{t}/cancel"), r#"{"version":4}"#, format!("cancel {TRIP} 4")),
        (Method::POST, format!("/api/v1/trip-lines/{LINE}/collect"), r#"{"expected":0,"target":50}"#, format!("collect {LINE} 0 50 Web")),
        (Method::POST, format!("/api/v1/trip-lines/{LINE}/deliver"), r#"{"expected":10,"target":40}"#, format!("deliver {LINE} 10 40 Web")),
        (Method::POST, format!("/api/v1/trip-lines/{LINE}/resolve"), r#"{"expected":0,"target":5,"lost":true}"#, format!("resolve {LINE} 0 5 true Web")),
    ];
    for (method, uri, body, expected) in cases {
        let res = call(
            &app,
            method.clone(),
            &uri,
            &csrf,
            &cookie,
            (!body.is_empty()).then_some(body),
        )
        .await;
        assert_eq!(res.status, StatusCode::OK, "{method} {uri}: {}", res.body);
        assert_eq!(res.json()["id"], TRIP, "{uri} answers with the trip");
        let last = fake.last();
        // The outbound add keeps an empty requirement for the console to default.
        assert!(
            last.starts_with(expected.trim_end()),
            "{uri}: {last} vs {expected}"
        );
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn malformed_requests_and_ids_never_reach_the_console() {
    let (app, _h, fake, cookie, csrf, _w) = trips_app().await;
    let t = format!("/api/v1/trips/{TRIP}");
    for (method, uri, body) in [
        (Method::POST, "/api/v1/trips".to_owned(), "{not json"),
        (Method::POST, "/api/v1/trips".to_owned(), r#"{"name":1}"#),
        (
            Method::POST,
            format!("{t}/holds"),
            r#"{"version":1,"name":"x","capacity_m3":"abc","accepted":null}"#,
        ),
        (
            Method::POST,
            format!("{t}/holds"),
            r#"{"version":1,"name":"x","capacity_m3":"1.0000001","accepted":null}"#,
        ),
        (
            Method::POST,
            format!("{t}/holds"),
            r#"{"version":1,"name":"x","capacity_m3":"-1","accepted":null}"#,
        ),
        (
            Method::PUT,
            format!("{t}/exit"),
            r#"{"version":1,"label":"x","kind":"portal"}"#,
        ),
        (
            Method::POST,
            format!("{t}/lines"),
            r#"{"version":1,"leg":"sideways","hold_id":"ffffffffffffffffffffffffffffffff","type_id":34,"quantity":1}"#,
        ),
        (
            Method::POST,
            format!("{t}/lines"),
            r#"{"version":1,"leg":"outbound","hold_id":"ffffffffffffffffffffffffffffffff","type_id":34,"quantity":1,"source":{"kind":"character","character_id":"x","location_id":"1"}}"#,
        ),
        (
            Method::POST,
            format!("/api/v1/trip-lines/{LINE}/collect"),
            r#"{"expected":"a","target":1}"#,
        ),
    ] {
        let res = call(&app, method.clone(), &uri, &csrf, &cookie, Some(body)).await;
        assert_eq!(
            res.status,
            StatusCode::BAD_REQUEST,
            "{method} {uri} {body}: {}",
            res.body
        );
    }
    for (method, uri) in [
        (Method::PUT, "/api/v1/trips/short"),
        (
            Method::PUT,
            "/api/v1/trips/DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD",
        ),
        (Method::POST, "/api/v1/trip-lines/nope/collect"),
    ] {
        let res = call(
            &app,
            method,
            uri,
            &csrf,
            &cookie,
            Some(r#"{"version":1,"expected":0,"target":1}"#),
        )
        .await;
        assert_eq!(res.status, StatusCode::NOT_FOUND, "{uri}");
    }
    assert_eq!(
        get(&app, "/api/v1/trips/short", Some(&cookie)).await.status,
        StatusCode::NOT_FOUND
    );
    assert_eq!(fake.count(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn trip_failures_map_to_stable_codes_without_internals() {
    let (app, _h, fake, cookie, csrf, _w) = trips_app().await;
    let uri = format!("/api/v1/trips/{TRIP}/allocate");
    let cases = [
        (TripError::NotFound, StatusCode::NOT_FOUND, "not_found"),
        (TripError::Conflict, StatusCode::CONFLICT, "conflict"),
        (
            TripError::Invalid("Enter a quantity of at least 1."),
            StatusCode::BAD_REQUEST,
            "rejected",
        ),
        (
            TripError::Blocked("The exit report is stale."),
            StatusCode::UNPROCESSABLE_ENTITY,
            "blocked",
        ),
        (
            TripError::DoesNotFit { fits: 7 },
            StatusCode::UNPROCESSABLE_ENTITY,
            "does_not_fit",
        ),
        (
            TripError::Insufficient { available: 3 },
            StatusCode::UNPROCESSABLE_ENTITY,
            "insufficient",
        ),
        (TripError::Paused, StatusCode::CONFLICT, "paused"),
        (
            TripError::Unavailable,
            StatusCode::SERVICE_UNAVAILABLE,
            "unavailable",
        ),
    ];
    for (error, status, code) in cases {
        *fake.error.lock().unwrap() = Some(error);
        let res = call(
            &app,
            Method::POST,
            &uri,
            &csrf,
            &cookie,
            Some(r#"{"version":1}"#),
        )
        .await;
        assert_eq!(
            (res.status, res.json()["error"].as_str().map(str::to_owned)),
            (status, Some(code.to_owned()))
        );
        assert_private(&res);
    }
    *fake.error.lock().unwrap() = Some(TripError::DoesNotFit { fits: 7 });
    let res = call(
        &app,
        Method::POST,
        &uri,
        &csrf,
        &cookie,
        Some(r#"{"version":1}"#),
    )
    .await;
    assert_eq!(res.json()["fits"], 7);
    *fake.error.lock().unwrap() = Some(TripError::Insufficient { available: 3 });
    let res = call(
        &app,
        Method::POST,
        &uri,
        &csrf,
        &cookie,
        Some(r#"{"version":1}"#),
    )
    .await;
    assert_eq!(res.json()["available"], 3);
    *fake.error.lock().unwrap() = Some(TripError::Blocked("The exit report is stale."));
    let res = call(
        &app,
        Method::POST,
        &uri,
        &csrf,
        &cookie,
        Some(r#"{"version":1}"#),
    )
    .await;
    assert_eq!(res.json()["message"], "The exit report is stale.");
}
