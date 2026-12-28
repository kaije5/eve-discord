//! `/api/v1/today` and the industry, colonies and planning read pages (L02): the workspace comes
//! from the session, changes need origin and the anti-forgery token, ids and times travel as text.

use std::sync::{Arc, Mutex};

use axum::body::Body;
use axum::http::{header, Method, Request, StatusCode};
use axum::Router;
use futures_util::future::BoxFuture;
use http_body_util::BodyExt;
use kernel::{
    AttentionItem, Band, BlueprintKind, BlueprintView, ColoniesConsole, ColoniesOverview,
    ColonyError, ColonyFlag, ColonyView, EveCharacterId, ExceptionKind, ExceptionView, GoalState,
    GoalView, IndustryConsole, IndustryError, IndustryOverview, JobStatus, LinePolicy,
    LinePosition, NewBlueprint, NewGoal, NewPlan, PickupView, PinView, PlanView, PlanningConsole,
    PlanningError, PlanningOverview, PreviewDiff, PreviewLine, Quantity, SourceReport, SourceState,
    StockSource, TodayConsole, TodayError, TodayView, TypeId, UnixMillis, WorkspaceId,
};
use secrecy::ExposeSecret;
use tower::ServiceExt;

use super::{callback_router, WebSettings};
use crate::testkit::*;
use crate::IdentityClaim;

const CALLBACK: &str = "/auth/callback";
const SESSION: &str = "__Host-eve_session";
const ORIGIN: &str = "https://companion.example.test";
const ID: &str = "cccccccccccccccccccccccccccccccc";

#[derive(Default)]
struct Fakes {
    calls: Mutex<Vec<String>>,
    today_error: Mutex<Option<TodayError>>,
    industry_error: Mutex<Option<IndustryError>>,
    planning_error: Mutex<Option<PlanningError>>,
}

impl Fakes {
    fn note(&self, call: String) {
        self.calls.lock().unwrap().push(call);
    }
    fn calls(&self) -> Vec<String> {
        self.calls.lock().unwrap().clone()
    }
}

fn item() -> AttentionItem {
    AttentionItem {
        key: "colonies:extractor:1:2:3".to_owned(),
        source: "colonies",
        band: Band::NeedsNow,
        rank: 0,
        due: Some(UnixMillis(1_800_000_000_000)),
        title: "An extractor stops soon".to_owned(),
        detail: Some("Restart it.".to_owned()),
        link: "/app/colonies".to_owned(),
        observed_at: Some(UnixMillis(1_799_999_000_000)),
        evidence: "expiry=1;ending".to_owned(),
    }
}

impl TodayConsole for Fakes {
    fn overview<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<TodayView, TodayError>> {
        Box::pin(async move {
            self.note(format!("today {}", w.as_str().len()));
            if let Some(e) = self.today_error.lock().unwrap().take() {
                return Err(e);
            }
            let mut blocked = item();
            blocked.key = "planning:g:1:missed".to_owned();
            blocked.band = Band::Blocked;
            blocked.due = None;
            blocked.detail = None;
            blocked.observed_at = None;
            Ok(TodayView {
                items: vec![item(), blocked],
                snoozed: vec![],
                sources: vec![
                    SourceReport {
                        module: "colonies",
                        state: SourceState::Ok,
                    },
                    SourceReport {
                        module: "contracts",
                        state: SourceState::Unavailable,
                    },
                ],
            })
        })
    }
    fn snooze<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            self.note(format!("snooze {key}"));
            match self.today_error.lock().unwrap().take() {
                Some(e) => Err(e),
                None => Ok(()),
            }
        })
    }
    fn unsnooze<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            self.note(format!("unsnooze {key}"));
            Ok(())
        })
    }
}

fn plan_view() -> PlanView {
    PlanView {
        id: ID.to_owned(),
        name: "Hulk hull".to_owned(),
        blueprint_id: ID.to_owned(),
        product_type_id: TypeId::new(22544),
        runs: 2,
        facility_modifiers_bp: vec![100],
        inputs: vec![],
        status: JobStatus::Finished,
        ends_at: Some(UnixMillis(1_700_000_000_000)),
        install_fee: None,
        expected_output: 2,
        delivered_output: None,
        version: 4,
    }
}

impl IndustryConsole for Fakes {
    fn overview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<IndustryOverview, IndustryError>> {
        Box::pin(async move {
            Ok(IndustryOverview {
                blueprints: vec![BlueprintView {
                    id: ID.to_owned(),
                    blueprint_type_id: TypeId::new(22545),
                    product_type_id: TypeId::new(22544),
                    product_per_run: 1,
                    kind: BlueprintKind::Copy,
                    runs_remaining: Some(5),
                    committed_runs: 2,
                    me_level: 10,
                    te_level: 20,
                    owner: Some(EveCharacterId::new(2_112_625_428)),
                    recipe_version: "sde-1".to_owned(),
                    materials: vec![(TypeId::new(34), 100)],
                }],
                plans: vec![plan_view()],
                plans_enabled: true,
            })
        })
    }
    fn add_blueprint<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _b: NewBlueprint,
    ) -> BoxFuture<'a, Result<BlueprintView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }
    fn create_plan<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _p: NewPlan,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }
    fn install<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _v: u64,
        _e: UnixMillis,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }
    fn deliver<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        plan_id: &'a str,
        quantity: u64,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async move {
            self.note(format!("deliver {plan_id} {quantity}"));
            match self.industry_error.lock().unwrap().take() {
                Some(e) => Err(e),
                None => {
                    let mut p = plan_view();
                    p.status = JobStatus::Delivered;
                    p.delivered_output = Some(quantity);
                    Ok(p)
                }
            }
        })
    }
    fn cancel<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }
    fn check_preview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _l: Vec<PreviewLine>,
    ) -> BoxFuture<'a, Result<Vec<PreviewDiff>, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }
}

impl ColoniesConsole for Fakes {
    fn overview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<ColoniesOverview, ColonyError>> {
        Box::pin(async move {
            Ok(ColoniesOverview {
                colonies: vec![ColonyView {
                    character: EveCharacterId::new(2_112_625_428),
                    planet_id: 40_000_001,
                    planet_type: "barren".to_owned(),
                    last_update: UnixMillis(1),
                    observed_at: UnixMillis(2),
                    pins: vec![PinView {
                        pin_id: 9_000_000_000_001,
                        type_id: TypeId::new(2848),
                        expiry: Some(UnixMillis(1_800_000_000_000)),
                        contents: None,
                    }],
                    flags: vec![
                        ColonyFlag::UnroutedExtractor,
                        ColonyFlag::MissingInput(TypeId::new(9)),
                    ],
                    expected: vec![],
                }],
                pickups: vec![PickupView {
                    pickup_id: ID.to_owned(),
                    character: EveCharacterId::new(2_112_625_428),
                    planet_id: 40_000_001,
                    type_id: TypeId::new(2268),
                    proposed: Quantity::unknown(),
                    collected: None,
                    state: kernel::PickupState::Proposed,
                    proposed_at: UnixMillis(3),
                    confirmed_at: None,
                }],
            })
        })
    }
    fn propose_pickup<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _c: EveCharacterId,
        _p: u64,
        _t: TypeId,
        _q: u64,
    ) -> BoxFuture<'a, Result<PickupView, ColonyError>> {
        Box::pin(async { Err(ColonyError::Unavailable) })
    }
    fn confirm_pickup<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _c: u64,
        _k: &'a str,
    ) -> BoxFuture<'a, Result<PickupView, ColonyError>> {
        Box::pin(async { Err(ColonyError::Unavailable) })
    }
}

fn goal_view() -> GoalView {
    GoalView {
        id: ID.to_owned(),
        name: "Two Hulks".to_owned(),
        product_type_id: TypeId::new(22544),
        units: 2,
        source: StockSource::Manual,
        location_id: 60_003_760,
        state: GoalState::Active,
        version: 7,
        plan_id: None,
        inputs_consumed: false,
        delivered_output: None,
        surplus_exportable: 0,
        exported: 0,
        lines: vec![LinePosition {
            line_no: 1,
            revision: 2,
            type_id: TypeId::new(34),
            quantity: 1000,
            policy: LinePolicy::Wait,
            received: 0,
            needed_now: 100,
            expected_locally: 200,
            still_to_buy: 700,
            blocked: true,
        }],
        suggestions: vec![],
        exceptions: vec![ExceptionView {
            goal_id: ID.to_owned(),
            line_no: 1,
            kind: ExceptionKind::MissedPickup,
        }],
    }
}

impl PlanningConsole for Fakes {
    fn overview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<PlanningOverview, PlanningError>> {
        Box::pin(async move {
            Ok(PlanningOverview {
                goals: vec![goal_view()],
                suggestions_enabled: true,
            })
        })
    }
    fn create_goal<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _g: NewGoal,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
    fn edit_goal<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _v: u64,
        _e: kernel::GoalEdit,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
    fn refresh<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
    fn commit<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
    fn replan<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        line_no: u32,
        policy: LinePolicy,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            self.note(format!("replan {goal_id} {version} {line_no} {policy:?}"));
            match self.planning_error.lock().unwrap().take() {
                Some(e) => Err(e),
                None => Ok(goal_view()),
            }
        })
    }
    fn link_plan<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _g: &'a str,
        _v: u64,
        _p: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
    fn export_surplus<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _g: &'a str,
        _q: u64,
        _k: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
    fn cancel_goal<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _g: &'a str,
        _v: u64,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async { Err(PlanningError::Unavailable) })
    }
}

struct Reply {
    status: StatusCode,
    headers: axum::http::HeaderMap,
    body: String,
}

impl Reply {
    fn json(&self) -> serde_json::Value {
        serde_json::from_str(&self.body).unwrap()
    }
}

async fn send(app: &Router, request: Request<Body>) -> Reply {
    let res = app.clone().oneshot(request).await.unwrap();
    let (parts, body) = res.into_parts();
    Reply {
        status: parts.status,
        headers: parts.headers,
        body: String::from_utf8(body.collect().await.unwrap().to_bytes().to_vec()).unwrap(),
    }
}

async fn rig() -> (Router, Harness, Arc<Fakes>) {
    let fake = Arc::new(Fakes::default());
    let f = fake.clone();
    let h = harness_configured(100, move |svc| {
        svc.with_today(f.clone())
            .with_industry(f.clone())
            .with_colonies(f.clone())
            .with_planning(f)
    })
    .await;
    let settings =
        WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap());
    (
        callback_router(h.svc.clone(), CALLBACK, Some(settings)),
        h,
        fake,
    )
}

async fn browser(h: &Harness, character: u64, owner: &str) -> (String, String, WorkspaceId) {
    h.identity.set(Ok(IdentityClaim {
        character_id: EveCharacterId::new(character),
        name: "Pilot".into(),
        owner_hash: Some(owner.into()),
    }));
    let start = h.svc.begin_web_login(None).await.unwrap();
    let state = start
        .url
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned();
    let session = h
        .svc
        .complete_web_login(&state, "code", start.binding.expose_secret())
        .await
        .unwrap();
    let token = session.token.expose_secret().to_owned();
    (
        format!("{SESSION}={token}"),
        h.svc.csrf_token(&token),
        session.workspace,
    )
}

fn get(uri: &str, cookie: Option<&str>) -> Request<Body> {
    let mut r = Request::get(uri);
    if let Some(c) = cookie {
        r = r.header(header::COOKIE, c);
    }
    r.body(Body::empty()).unwrap()
}

fn change(
    method: Method,
    uri: &str,
    cookie: &str,
    csrf: &str,
    body: Option<&str>,
) -> Request<Body> {
    let mut r = Request::builder()
        .method(method)
        .uri(uri)
        .header(header::ORIGIN, ORIGIN)
        .header("x-csrf-token", csrf)
        .header(header::COOKIE, cookie);
    if body.is_some() {
        r = r.header(header::CONTENT_TYPE, "application/json");
    }
    r.body(Body::from(body.unwrap_or("").to_owned())).unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_routes_do_not_exist_until_the_modules_are_on() {
    let h = harness().await;
    let settings =
        WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap());
    let app = callback_router(h.svc.clone(), CALLBACK, Some(settings));
    let (cookie, _, _) = browser(&h, 5, "A").await;
    for path in [
        "/api/v1/today",
        "/api/v1/industry",
        "/api/v1/colonies",
        "/api/v1/planning",
    ] {
        let res = send(&app, get(path, Some(&cookie))).await;
        assert_eq!(res.status, StatusCode::NOT_FOUND, "{path}");
    }
    let me = send(&app, get("/api/v1/me", Some(&cookie))).await.json();
    for m in ["today", "industry", "colonies", "planning"] {
        assert_eq!(me["modules"][m], false, "{m}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn me_reports_the_modules_that_are_on() {
    let (app, h, _) = rig().await;
    let (cookie, _, _) = browser(&h, 5, "A").await;
    let me = send(&app, get("/api/v1/me", Some(&cookie))).await.json();
    for m in ["today", "industry", "colonies", "planning"] {
        assert_eq!(me["modules"][m], true, "{m}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn today_needs_a_session_and_shows_bands_as_tokens_with_times_as_text() {
    let (app, h, _) = rig().await;
    assert_eq!(
        send(&app, get("/api/v1/today", None)).await.status,
        StatusCode::UNAUTHORIZED
    );
    let (cookie, _, _) = browser(&h, 5, "A").await;
    let res = send(&app, get("/api/v1/today", Some(&cookie))).await;
    assert_eq!(res.status, StatusCode::OK);
    assert_eq!(res.headers[header::CACHE_CONTROL], "no-store");
    let body = res.json();
    let first = &body["items"][0];
    assert_eq!(first["band"], "needs_now");
    assert_eq!(first["source"], "colonies");
    assert_eq!(first["key"], "colonies:extractor:1:2:3");
    assert_eq!(first["due_unix_ms"], "1800000000000");
    assert_eq!(first["observed_at_unix_ms"], "1799999000000");
    assert_eq!(first["link"], "/app/colonies");
    assert_eq!(body["items"][1]["band"], "blocked");
    assert!(body["items"][1]["due_unix_ms"].is_null());
    assert_eq!(body["sources"][1]["module"], "contracts");
    assert_eq!(body["sources"][1]["state"], "unavailable");
    assert!(body["snoozed"].as_array().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn snoozing_needs_origin_and_token_and_decodes_the_key() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let uri = "/api/v1/today/snoozes/colonies%3Aextractor%3A1%3A2%3A3";
    let no_origin = Request::put(uri)
        .header(header::COOKIE, &cookie)
        .header("x-csrf-token", &csrf)
        .body(Body::empty())
        .unwrap();
    assert_eq!(send(&app, no_origin).await.status, StatusCode::FORBIDDEN);
    let bad = change(Method::PUT, uri, &cookie, "nope", None);
    assert!(send(&app, bad).await.status.is_client_error());
    assert!(fake.calls().is_empty());

    let ok = send(&app, change(Method::PUT, uri, &cookie, &csrf, None)).await;
    assert_eq!(ok.status, StatusCode::OK);
    let gone = send(&app, change(Method::DELETE, uri, &cookie, &csrf, None)).await;
    assert_eq!(gone.status, StatusCode::OK);
    assert_eq!(
        fake.calls(),
        [
            "snooze colonies:extractor:1:2:3",
            "unsnooze colonies:extractor:1:2:3"
        ]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_foreign_or_unknown_key_answers_not_found_and_too_many_conflicts() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let uri = "/api/v1/today/snoozes/colonies%3Aextractor%3A9";
    *fake.today_error.lock().unwrap() = Some(TodayError::NotFound);
    let res = send(&app, change(Method::PUT, uri, &cookie, &csrf, None)).await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
    assert_eq!(res.json()["error"], "not_found");
    *fake.today_error.lock().unwrap() = Some(TodayError::TooMany);
    let res = send(&app, change(Method::PUT, uri, &cookie, &csrf, None)).await;
    assert_eq!(res.status, StatusCode::CONFLICT);
    assert_eq!(res.json()["error"], "too_many");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_key_longer_than_the_limit_is_refused_before_the_console() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let uri = format!("/api/v1/today/snoozes/{}", "a".repeat(201));
    let res = send(&app, change(Method::PUT, &uri, &cookie, &csrf, None)).await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
    assert!(fake.calls().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn industry_shows_plans_with_status_words_and_delivery_is_recorded() {
    let (app, h, fake) = rig().await;
    assert_eq!(
        send(&app, get("/api/v1/industry", None)).await.status,
        StatusCode::UNAUTHORIZED
    );
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let body = send(&app, get("/api/v1/industry", Some(&cookie)))
        .await
        .json();
    assert_eq!(body["plans_enabled"], true);
    let plan = &body["plans"][0];
    assert_eq!(plan["status"], "finished");
    assert_eq!(plan["ends_at_unix_ms"], "1700000000000");
    assert!(plan["install_fee"].is_null());
    assert!(plan["delivered_output"].is_null());
    let bp = &body["blueprints"][0];
    assert_eq!(bp["kind"], "copy");
    assert_eq!(bp["runs_remaining"], "5");
    assert_eq!(bp["owner_character_id"], "2112625428");

    let uri = format!("/api/v1/industry/plans/{ID}/deliver");
    let done = send(
        &app,
        change(
            Method::POST,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"quantity":2}"#),
        ),
    )
    .await;
    assert_eq!(done.status, StatusCode::OK);
    assert_eq!(done.json()["status"], "delivered");
    assert_eq!(fake.calls(), [format!("deliver {ID} 2")]);

    *fake.industry_error.lock().unwrap() = Some(IndustryError::Conflict);
    let conflict = send(
        &app,
        change(
            Method::POST,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"quantity":2}"#),
        ),
    )
    .await;
    assert_eq!(conflict.status, StatusCode::CONFLICT);
    let bad = send(
        &app,
        change(
            Method::POST,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"quantity":"x"}"#),
        ),
    )
    .await;
    assert_eq!(bad.status, StatusCode::BAD_REQUEST);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn colonies_show_expiry_flags_and_unknown_quantities_without_inventing_zero() {
    let (app, h, _) = rig().await;
    let (cookie, _, _) = browser(&h, 5, "A").await;
    let body = send(&app, get("/api/v1/colonies", Some(&cookie)))
        .await
        .json();
    let colony = &body["colonies"][0];
    assert_eq!(colony["character_id"], "2112625428");
    assert_eq!(colony["planet_id"], "40000001");
    assert_eq!(colony["planet_type"], "barren");
    assert_eq!(colony["pins"][0]["pin_id"], "9000000000001");
    assert_eq!(colony["pins"][0]["expiry_unix_ms"], "1800000000000");
    let flags: Vec<_> = colony["flags"]
        .as_array()
        .unwrap()
        .iter()
        .map(|f| f["kind"].as_str().unwrap())
        .collect();
    assert_eq!(flags, ["unrouted_extractor", "missing_input"]);
    let pickup = &body["pickups"][0];
    assert!(pickup["proposed_amount"].is_null());
    assert_eq!(pickup["proposed_basis"], "unknown");
    assert_eq!(pickup["state"], "proposed");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn planning_shows_goals_and_replan_sends_version_line_and_policy() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let body = send(&app, get("/api/v1/planning", Some(&cookie)))
        .await
        .json();
    assert_eq!(body["suggestions_enabled"], true);
    let goal = &body["goals"][0];
    assert_eq!(goal["state"], "active");
    assert_eq!(goal["version"], 7);
    assert_eq!(goal["lines"][0]["still_to_buy"], "700");
    assert_eq!(goal["lines"][0]["blocked"], true);
    assert_eq!(goal["exceptions"][0]["kind"], "missed_pickup");

    let uri = format!("/api/v1/planning/goals/{ID}/lines/1/replan");
    let ok = send(
        &app,
        change(
            Method::POST,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"version":7,"policy":"buy"}"#),
        ),
    )
    .await;
    assert_eq!(ok.status, StatusCode::OK);
    assert_eq!(fake.calls(), [format!("replan {ID} 7 1 Buy")]);
    let bad = send(
        &app,
        change(
            Method::POST,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"version":7,"policy":"hoard"}"#),
        ),
    )
    .await;
    assert_eq!(bad.status, StatusCode::BAD_REQUEST);
    *fake.planning_error.lock().unwrap() = Some(PlanningError::Conflict);
    let conflict = send(
        &app,
        change(
            Method::POST,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"version":6,"policy":"wait"}"#),
        ),
    )
    .await;
    assert_eq!(conflict.status, StatusCode::CONFLICT);
}
