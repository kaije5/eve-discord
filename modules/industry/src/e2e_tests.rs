//! L01 end to end through the real HTTP adapters: wiremock stands in for ESI and the SDE host,
//! PostgreSQL is real (`TEST_POSTGRES_URL`). A pilot's blueprint arrives from ESI, the recipe from
//! the SDE, the cost data from the public lists, and the prefilled plan matches the hand-worked
//! figures and carries the "not yet checked" label.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    AccessToken, Clock, EveCharacterId, FacilityProfile, GrantGeneration, GrantId, IndustryFill,
    Isk, ManualClock, PrefillRequest, SyncRun, SyncSource, TypeId, UnixMillis,
};
use platform_eve::{EsiClient, EsiConfig, SdeClient, SdeConfig};
use secrecy::SecretString;
use url::Url;
use wiremock::matchers::{method, path, query_param};
use wiremock::{Mock, MockServer, ResponseTemplate};

use crate::testkit::*;
use crate::{
    CostRefresh, EsiCostFeed, EsiIndustryApi, EsiSkillsApi, FillSettings, IndustryFillService,
    IndustrySource, IndustryStore, RecipeSync, SdeRecipeFeed, SkillsSource,
};

const LM: &str = "Tue, 15 Dec 2026 14:34:22 GMT";
const ITEM: u64 = 9_001;
const SYSTEM: u32 = 30_000_142;

async fn get(server: &MockServer, route: &str, body: String) {
    Mock::given(method("GET"))
        .and(path(route.to_owned()))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("x-pages", "1")
                .insert_header("last-modified", LM)
                .set_body_string(body),
        )
        .mount(server)
        .await;
}

async fn serve_eve(server: &MockServer) {
    let c = CHARACTER;
    // The character's blueprint: an original, ME 10, TE 20.
    Mock::given(method("GET"))
        .and(path(format!("/characters/{c}/blueprints")))
        .and(query_param("page", "1"))
        .respond_with(
            ResponseTemplate::new(200)
                .insert_header("x-pages", "1")
                .insert_header("last-modified", LM)
                .set_body_string(format!(
                    r#"[{{"item_id":{ITEM},"type_id":{},"location_id":{HOME},"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":10,"time_efficiency":20}}]"#,
                    PRODUCT + 1
                )),
        )
        .mount(server)
        .await;
    get(
        server,
        &format!("/characters/{c}/industry/jobs"),
        "[]".into(),
    )
    .await;
    get(
        server,
        &format!("/characters/{c}/skills"),
        r#"{"skills":[{"skill_id":3380,"active_skill_level":5,"trained_skill_level":5,"skillpoints_in_skill":1},{"skill_id":3388,"active_skill_level":4,"trained_skill_level":4,"skillpoints_in_skill":1},{"skill_id":3387,"active_skill_level":3,"trained_skill_level":3,"skillpoints_in_skill":1},{"skill_id":24625,"active_skill_level":2,"trained_skill_level":2,"skillpoints_in_skill":1}],"total_sp":4}"#.into(),
    )
    .await;
    get(
        server,
        &format!("/characters/{c}/standings"),
        r#"[{"from_id":500001,"from_type":"faction","standing":5.5}]"#.into(),
    )
    .await;
    // 4.00 % manufacturing index in the profile's system; reaction index is ignored.
    get(
        server,
        "/industry/systems",
        format!(
            r#"[{{"solar_system_id":{SYSTEM},"cost_indices":[{{"activity":"reaction","cost_index":0.9}},{{"activity":"manufacturing","cost_index":0.04}}]}}]"#
        ),
    )
    .await;
    // Tritanium 5.00 ISK; Pyerite 10.00 ISK, printed with an exponent the way ESI may.
    get(
        server,
        "/markets/prices",
        format!(
            r#"[{{"type_id":{TRITANIUM},"adjusted_price":5.0,"average_price":4.0}},{{"type_id":{PYERITE},"adjusted_price":1.0e1}}]"#
        ),
    )
    .await;
    // The SDE: index, then the recipe table (blueprint 1231 -> product 1230).
    let recipe = format!(
        r#"{{"blueprintTypeID":{},"activities":{{"manufacturing":{{"time":3600,"materials":[{{"typeID":{TRITANIUM},"quantity":100}},{{"typeID":{PYERITE},"quantity":10}}],"products":[{{"typeID":{PRODUCT},"quantity":1}}]}}}}}}"#,
        PRODUCT + 1
    );
    let mut tables = serde_json::Map::new();
    for t in [
        "types",
        "groups",
        "mapRegions",
        "mapSolarSystems",
        "npcStations",
        "npcCorporations",
        "stationOperations",
    ] {
        tables.insert(
            t.into(),
            serde_json::json!({"version": "v", "jsonl": {"url": format!("{}/tranquility/R9/{t}.jsonl", server.uri())}}),
        );
    }
    tables.insert(
        "blueprints".into(),
        serde_json::json!({"version": "bp-9", "jsonl": {"url": format!("{}/tranquility/R9/blueprints.jsonl", server.uri())}}),
    );
    get_plain(
        server,
        "/tranquility/latest/",
        serde_json::json!({"release": "R9", "buildNumber": 9, "tables": tables}).to_string(),
    )
    .await;
    get_plain(
        server,
        "/tranquility/R9/blueprints.jsonl",
        format!("{recipe}\n"),
    )
    .await;
}

async fn get_plain(server: &MockServer, route: &str, body: String) {
    Mock::given(method("GET"))
        .and(path(route.to_owned()))
        .respond_with(ResponseTemplate::new(200).set_body_string(body))
        .mount(server)
        .await;
}

fn run_for() -> SyncRun {
    SyncRun {
        grant_id: "0123456789abcdef0123456789abcdef"
            .parse::<GrantId>()
            .unwrap(),
        workspace: ws(WS),
        character: EveCharacterId::new(CHARACTER),
        generation: GrantGeneration(1),
        access: AccessToken {
            token: SecretString::from("tok".to_owned()),
            expires_at: UnixMillis(i64::MAX),
        },
    }
}

async fn sync(source: &dyn SyncSource) {
    let run = run_for();
    let staged = source.run(&run).await.unwrap();
    source.commit(&run, staged).await.unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_owned_blueprint_arrives_prefilled_from_eve_data() {
    let server = MockServer::start().await;
    serve_eve(&server).await;
    let r = rig(&[(TRITANIUM, 100_000), (PYERITE, 10_000)], true).await;
    let store = IndustryStore::new(r.t.db.clone());
    let clock: Arc<ManualClock> = r.clock.clone();
    let esi = Arc::new(
        EsiClient::new(
            EsiConfig {
                base_url: Url::parse(&server.uri()).unwrap(),
                user_agent: "test".into(),
                compatibility_date: "2026-12-01".into(),
                timeout: Duration::from_secs(5),
                token_reserve: 0,
                max_body_bytes: 1 << 20,
            },
            clock.clone(),
        )
        .unwrap(),
    );
    let sde = SdeClient::new(SdeConfig {
        base_url: Url::parse(&server.uri()).unwrap(),
        timeout: Duration::from_secs(5),
        max_bytes: 1 << 20,
        user_agent: "test".into(),
    })
    .unwrap();

    // The feeds: recipes (daily check), cost data (hourly), then the two grant sources.
    RecipeSync::new(
        Arc::new(SdeRecipeFeed::new(sde)),
        store.clone(),
        clock.clone(),
    )
    .run_once()
    .await
    .unwrap();
    CostRefresh::new(
        Arc::new(EsiCostFeed::new(esi.clone())),
        store.clone(),
        clock.clone(),
    )
    .run_once()
    .await
    .unwrap();
    sync(&IndustrySource::new(
        Arc::new(EsiIndustryApi::new(esi.clone())),
        store.clone(),
        clock.clone(),
    ))
    .await;
    sync(&SkillsSource::new(
        Arc::new(EsiSkillsApi::new(esi)),
        store.clone(),
        clock.clone(),
    ))
    .await;

    let fill = IndustryFillService::new(
        store,
        r.service.clone(),
        clock.clone(),
        FillSettings {
            formula_checked_version: String::new(),
        },
    );
    let w = ws(WS);
    fill.save_profile(
        &w,
        FacilityProfile {
            name: "Home".into(),
            system_id: SYSTEM,
            facility_tax_bp: 250,
            job_cost_bonus_bp: 300,
            surcharge_bp: 400,
            material_modifiers_bp: vec![100],
            time_modifiers_bp: vec![1500],
            is_npc_station: false,
        },
    )
    .await
    .unwrap();
    let me = EveCharacterId::new(CHARACTER);
    let seen = fill.observed_blueprints(&w, me).await.unwrap();
    assert_eq!(seen.blueprints.len(), 1);
    assert!(!seen.freshness.stale);

    let draft = fill
        .prefill(
            &w,
            PrefillRequest {
                character: me,
                item_id: ITEM,
                runs: 3,
                profile: Some("Home".into()),
            },
        )
        .await
        .unwrap();
    // The same hand-worked figures as `fill_tests`: ME 10 and a 1 % reduction, 3 runs.
    assert_eq!(
        draft.materials,
        vec![(TypeId::new(TRITANIUM), 268), (TypeId::new(PYERITE), 27)]
    );
    assert_eq!(draft.eiv, Ok(Isk::from_hundredths(180_000)));
    assert_eq!(draft.install_cost, Ok(Isk::from_hundredths(18_684)));
    // Three runs of 3,600 s, then TE, the facility and both skills (hand value 3877.6).
    assert_eq!(draft.job_seconds, Ok(3878));
    assert_eq!(draft.free_slots, Ok(6));
    assert_eq!(draft.recipe_version, "sde:R9");
    assert_eq!(draft.label, Some("formula not yet checked in game"));

    // Adopting makes it a normal plan-facing blueprint; the plan then follows the P07 rules.
    let adopted = fill.adopt_blueprint(&w, me, ITEM).await.unwrap();
    assert_eq!((adopted.me_level, adopted.te_level), (10, 20));
    let mut plan = plan_for(&adopted.id, 3);
    plan.facility_modifiers_bp = draft.facility_modifiers_bp.clone();
    let view = kernel::IndustryConsole::create_plan(r.service.as_ref(), &w, plan)
        .await
        .unwrap();
    let inputs: Vec<(TypeId, u64)> = view
        .inputs
        .iter()
        .map(|i| (i.type_id, i.quantity))
        .collect();
    assert_eq!(inputs, draft.materials);
    let _ = clock.now();
}
