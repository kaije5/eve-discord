//! Prefill, adoption and reconciliation against a disposable PostgreSQL database. Needs
//! `TEST_POSTGRES_URL`. The expected figures are worked out by hand in the comments.

use std::time::Duration;

use kernel::{
    BlueprintKind, Clock, EveCharacterId, FacilityProfile, FormulaStatus, IndustryConsole,
    IndustryError, IndustryFill, Isk, JobMatch, JobStatus, PrefillRequest, TypeId, UnixMillis,
    Unknown, FORMULA_VERSION,
};
use platform_eve::{EsiBlueprint, EsiCostIndex, EsiJob, EsiPrice, SdeRecipe};

use crate::testkit::*;
use crate::{FillSettings, IndustryFillService, IndustryStore};

const ME_TEN_ORIGINAL: u64 = 77;
const COPY_ITEM: u64 = 78;
const SYSTEM: u32 = 30_000_142;

struct Fill {
    r: Rig,
    fill: IndustryFillService,
    store: IndustryStore,
}

fn me() -> EveCharacterId {
    EveCharacterId::new(CHARACTER)
}

fn blueprint(item: u64, me_level: u8, copy_runs: Option<u64>) -> EsiBlueprint {
    EsiBlueprint {
        item_id: item,
        type_id: TypeId::new(PRODUCT + 1),
        location_id: HOME,
        location_flag: "Hangar".into(),
        quantity: if copy_runs.is_some() { -2 } else { -1 },
        runs: copy_runs.map_or(-1, |r| i64::try_from(r).unwrap()),
        me: me_level,
        te: 20,
    }
}

fn profile() -> FacilityProfile {
    FacilityProfile {
        name: "Home".into(),
        system_id: SYSTEM,
        facility_tax_bp: 250,
        job_cost_bonus_bp: 300,
        surcharge_bp: 400,
        material_modifiers_bp: vec![100],
        time_modifiers_bp: vec![1500],
        is_npc_station: false,
    }
}

/// Everything known: recipe, cost data, blueprints, skills, profile. Tests then remove parts.
async fn full(checked: &str) -> Fill {
    let r = rig(&[(TRITANIUM, 100_000), (PYERITE, 10_000)], true).await;
    let store = IndustryStore::new(r.t.db.clone());
    let now = r.clock.now();
    let w = ws(WS);
    store
        .replace_sde_recipes(
            "R1",
            "v1",
            &[SdeRecipe {
                blueprint_type_id: TypeId::new(PRODUCT + 1),
                product_type_id: TypeId::new(PRODUCT),
                product_per_run: 1,
                time_seconds: 3600,
                materials: vec![(TypeId::new(TRITANIUM), 100), (TypeId::new(PYERITE), 10)],
            }],
            now,
        )
        .await
        .unwrap();
    store
        .replace_cost_data(
            &[EsiCostIndex {
                system_id: SYSTEM,
                manufacturing_ppb: 40_000_000,
            }],
            &[
                EsiPrice {
                    type_id: TypeId::new(TRITANIUM),
                    adjusted_hundredths: Some(500),
                },
                EsiPrice {
                    type_id: TypeId::new(PYERITE),
                    adjusted_hundredths: Some(1000),
                },
            ],
            Some(now),
            Some(now),
            now,
        )
        .await
        .unwrap();
    store
        .replace_blueprints(
            &w,
            me(),
            Some(now),
            now,
            &[
                blueprint(ME_TEN_ORIGINAL, 10, None),
                blueprint(COPY_ITEM, 2, Some(5)),
            ],
        )
        .await
        .unwrap();
    // Industry 5, Advanced Industry 4, Mass Production 3, Advanced Mass Production 2.
    store
        .replace_skills(
            &w,
            me(),
            Some(now),
            now,
            &[(3380, 5), (3388, 4), (3387, 3), (24625, 2)],
        )
        .await
        .unwrap();
    store
        .replace_jobs(&w, me(), Some(now), now, &[])
        .await
        .unwrap();
    store.save_profile(&w, &profile()).await.unwrap();
    let fill = IndustryFillService::new(
        store.clone(),
        r.service.clone(),
        r.clock.clone(),
        FillSettings {
            formula_checked_version: checked.to_owned(),
        },
    );
    Fill { r, fill, store }
}

fn request(item: u64, runs: u64, profile: Option<&str>) -> PrefillRequest {
    PrefillRequest {
        character: me(),
        item_id: item,
        runs,
        profile: profile.map(str::to_owned),
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prefill_computes_every_figure_from_eve_data() {
    let f = full("").await;
    let d = f
        .fill
        .prefill(&ws(WS), request(ME_TEN_ORIGINAL, 3, Some("Home")))
        .await
        .unwrap();
    // Materials by the P07 rule, ME 10 and a 1% facility reduction, 3 runs:
    // 100 x 3 x 0.90 x 0.99 = 267.3 -> 268;  10 x 3 x 0.90 x 0.99 = 26.73 -> 27.
    assert_eq!(
        d.materials,
        vec![(TypeId::new(TRITANIUM), 268), (TypeId::new(PYERITE), 27)]
    );
    assert_eq!(d.facility_modifiers_bp, vec![100]);
    // EIV = (100 x 5.00 + 10 x 10.00) x 3 runs = 1,800.00 ISK.
    assert_eq!(d.eiv, Ok(Isk::from_hundredths(180_000)));
    // Rate = 4% x (1 - 3%) + 2.5% + 4% = 10.38%: 1,800.00 x 0.1038 = 186.84 ISK.
    assert_eq!(d.install_cost, Ok(Isk::from_hundredths(18_684)));
    // 3 runs x 3600 s = 10,800 s x 0.60 (TE 20) x 0.85 (facility) x 0.80 (Industry 5)
    // x 0.88 (Adv. 4) = 3877.6 -> 3878.
    assert_eq!(d.job_seconds, Ok(3878));
    // 1 + 3 + 2 slots, no job running.
    assert_eq!(d.free_slots, Ok(6));
    assert_eq!(d.recipe_version, "sde:R1");
    assert_eq!((d.me_level, d.te_level), (10, 20));
    assert_eq!(d.formula, FormulaStatus::NotYetChecked);
    assert_eq!(d.label, Some("formula not yet checked in game"));
    assert!(d.freshness.iter().all(|x| !x.stale));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_label_goes_only_when_the_checked_version_matches() {
    for (configured, label) in [
        (FORMULA_VERSION, None),
        ("l01-0", Some("formula not yet checked in game")),
    ] {
        let f = full(configured).await;
        let d = f
            .fill
            .prefill(&ws(WS), request(ME_TEN_ORIGINAL, 1, Some("Home")))
            .await
            .unwrap();
        assert_eq!(d.label, label, "{configured}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn without_skills_time_and_slots_are_unknown_not_zero() {
    let f = full("").await;
    f.store
        .purge_character_observations(&ws(WS), me())
        .await
        .unwrap();
    f.store
        .replace_blueprints(
            &ws(WS),
            me(),
            None,
            f.r.clock.now(),
            &[blueprint(ME_TEN_ORIGINAL, 10, None)],
        )
        .await
        .unwrap();
    let d = f
        .fill
        .prefill(&ws(WS), request(ME_TEN_ORIGINAL, 3, Some("Home")))
        .await
        .unwrap();
    assert_eq!(d.job_seconds, Err(vec![Unknown::NoSkills]));
    assert_eq!(d.free_slots, Err(vec![Unknown::NoSkills]));
    // Cost does not depend on skills and is still known.
    assert_eq!(d.install_cost, Ok(Isk::from_hundredths(18_684)));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_missing_index_or_price_makes_the_cost_unknown_with_the_reason() {
    let f = full("").await;
    f.store
        .replace_cost_data(
            &[],
            &[
                EsiPrice {
                    type_id: TypeId::new(TRITANIUM),
                    adjusted_hundredths: Some(500),
                },
                EsiPrice {
                    type_id: TypeId::new(PYERITE),
                    adjusted_hundredths: None,
                },
            ],
            None,
            None,
            f.r.clock.now(),
        )
        .await
        .unwrap();
    let d = f
        .fill
        .prefill(&ws(WS), request(ME_TEN_ORIGINAL, 3, Some("Home")))
        .await
        .unwrap();
    assert_eq!(
        d.install_cost,
        Err(vec![
            Unknown::NoCostIndex,
            Unknown::NoAdjustedPrice(TypeId::new(PYERITE))
        ])
    );
    assert_eq!(
        d.eiv,
        Err(vec![Unknown::NoAdjustedPrice(TypeId::new(PYERITE))])
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn without_a_profile_cost_and_time_are_unknown_and_only_me_applies() {
    let f = full("").await;
    let d = f
        .fill
        .prefill(&ws(WS), request(ME_TEN_ORIGINAL, 3, None))
        .await
        .unwrap();
    // 100 x 3 x 0.90 = 270 and 10 x 3 x 0.90 = 27: no facility reduction.
    assert_eq!(
        d.materials,
        vec![(TypeId::new(TRITANIUM), 270), (TypeId::new(PYERITE), 27)]
    );
    assert_eq!(d.install_cost, Err(vec![Unknown::NoFacilityProfile]));
    assert_eq!(d.job_seconds, Err(vec![Unknown::NoFacilityProfile]));
    // Slots need no profile.
    assert_eq!(d.free_slots, Ok(6));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn old_data_is_marked_stale() {
    let f = full("").await;
    f.r.clock.advance(Duration::from_secs(7 * 24 * 3600));
    let d = f
        .fill
        .prefill(&ws(WS), request(ME_TEN_ORIGINAL, 1, Some("Home")))
        .await
        .unwrap();
    assert!(d.freshness.iter().all(|x| x.stale));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prefill_refuses_more_runs_than_a_copy_has_and_unknown_things() {
    let f = full("").await;
    let w = ws(WS);
    assert!(matches!(
        f.fill
            .prefill(&w, request(COPY_ITEM, 6, Some("Home")))
            .await,
        Err(IndustryError::Invalid(_))
    ));
    assert!(f
        .fill
        .prefill(&w, request(COPY_ITEM, 5, Some("Home")))
        .await
        .is_ok());
    assert_eq!(
        f.fill.prefill(&w, request(999, 1, None)).await,
        Err(IndustryError::NotFound)
    );
    assert_eq!(
        f.fill
            .prefill(&w, request(COPY_ITEM, 1, Some("Nowhere")))
            .await,
        Err(IndustryError::NotFound)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn adopting_twice_is_one_row_with_the_observed_levels() {
    let f = full("").await;
    let w = ws(WS);
    let a = f
        .fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    let b = f
        .fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    assert_eq!(a.id, b.id);
    assert_eq!((a.me_level, a.te_level), (10, 20));
    assert_eq!(a.kind, BlueprintKind::Original);
    assert_eq!(a.recipe_version, "sde:R1");
    assert_eq!(a.owner, Some(me()));
    assert_eq!(
        a.materials,
        vec![(TypeId::new(TRITANIUM), 100), (TypeId::new(PYERITE), 10)]
    );
    let copy = f.fill.adopt_blueprint(&w, me(), COPY_ITEM).await.unwrap();
    assert_eq!(copy.kind, BlueprintKind::Copy);
    assert_eq!(copy.runs_remaining, Some(5));
    assert_eq!(f.r.service.overview(&w).await.unwrap().blueprints.len(), 2);
    let seen = f.fill.observed_blueprints(&w, me()).await.unwrap();
    assert!(seen.blueprints.iter().all(|b| b.adopted));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn adopting_again_after_research_refreshes_a_free_blueprint() {
    let f = full("").await;
    let w = ws(WS);
    f.fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    f.store
        .replace_blueprints(
            &w,
            me(),
            None,
            f.r.clock.now(),
            &[blueprint(ME_TEN_ORIGINAL, 6, None)],
        )
        .await
        .unwrap();
    let again = f
        .fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    assert_eq!(again.me_level, 6);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_blueprint_in_a_live_plan_is_never_changed_by_adopting() {
    let f = full("").await;
    let w = ws(WS);
    let adopted = f
        .fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    f.r.service
        .create_plan(&w, plan_for(&adopted.id, 2))
        .await
        .unwrap();
    f.store
        .replace_blueprints(
            &w,
            me(),
            None,
            f.r.clock.now(),
            &[blueprint(ME_TEN_ORIGINAL, 1, None)],
        )
        .await
        .unwrap();
    let again = f
        .fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    assert_eq!(again.id, adopted.id);
    assert_eq!(again.me_level, 10);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn adopting_leaves_a_hand_typed_blueprint_alone() {
    let f = full("").await;
    let w = ws(WS);
    let manual = f.r.service.add_blueprint(&w, original()).await.unwrap();
    f.fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    let all = f.r.service.overview(&w).await.unwrap().blueprints;
    assert_eq!(all.len(), 2);
    let kept = all.iter().find(|b| b.id == manual.id).unwrap();
    assert_eq!(kept.recipe_version, "test-recipe-1");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn adopting_needs_a_recipe() {
    let f = full("").await;
    let w = ws(WS);
    f.store
        .replace_sde_recipes("R2", "v2", &[], f.r.clock.now())
        .await
        .unwrap();
    assert!(matches!(
        f.fill.adopt_blueprint(&w, me(), ME_TEN_ORIGINAL).await,
        Err(IndustryError::Invalid(_))
    ));
}

fn job(
    blueprint_item: u64,
    runs: u64,
    status: &str,
    ends_in: i64,
    id: u64,
    now: UnixMillis,
) -> EsiJob {
    EsiJob {
        job_id: id,
        activity_id: 1,
        blueprint_id: blueprint_item,
        blueprint_type_id: TypeId::new(PRODUCT + 1),
        product_type_id: Some(TypeId::new(PRODUCT)),
        runs,
        facility_id: HOME,
        status: status.into(),
        start_date: UnixMillis(now.as_i64() - 1000),
        end_date: UnixMillis(now.as_i64() + ends_in),
    }
}

async fn matched(f: &Fill) -> Vec<kernel::PlanJobMatch> {
    f.fill.reconcile(&ws(WS)).await.unwrap()
}

async fn planned(f: &Fill, runs: u64) -> kernel::PlanView {
    let w = ws(WS);
    let adopted = f
        .fill
        .adopt_blueprint(&w, me(), ME_TEN_ORIGINAL)
        .await
        .unwrap();
    f.r.service
        .create_plan(&w, plan_for(&adopted.id, runs))
        .await
        .unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn reconcile_reports_running_finished_and_missing_jobs() {
    let f = full("").await;
    let plan = planned(&f, 3).await;
    let now = f.r.clock.now();
    assert_eq!(matched(&f).await[0].matched, JobMatch::NoJobSeen);

    f.store
        .replace_jobs(
            &ws(WS),
            me(),
            Some(now),
            now,
            &[job(ME_TEN_ORIGINAL, 3, "active", 60_000, 1, now)],
        )
        .await
        .unwrap();
    let got = matched(&f).await;
    assert_eq!(got[0].plan_id, plan.id);
    assert_eq!(
        got[0].matched,
        JobMatch::Running {
            ends_at: UnixMillis(now.as_i64() + 60_000)
        }
    );

    // Its end time passed, or ESI says ready: finished, not delivered.
    f.store
        .replace_jobs(
            &ws(WS),
            me(),
            Some(now),
            now,
            &[job(ME_TEN_ORIGINAL, 3, "ready", 60_000, 1, now)],
        )
        .await
        .unwrap();
    assert!(matches!(
        matched(&f).await[0].matched,
        JobMatch::ReadyToDeliver { .. }
    ));
    f.store
        .replace_jobs(
            &ws(WS),
            me(),
            Some(now),
            now,
            &[job(ME_TEN_ORIGINAL, 3, "active", -5, 1, now)],
        )
        .await
        .unwrap();
    assert!(matches!(
        matched(&f).await[0].matched,
        JobMatch::ReadyToDeliver { .. }
    ));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn reconcile_ignores_other_run_counts_and_ambiguous_jobs() {
    let f = full("").await;
    let w = ws(WS);
    planned(&f, 3).await;
    let now = f.r.clock.now();
    f.store
        .replace_jobs(
            &w,
            me(),
            None,
            now,
            &[job(ME_TEN_ORIGINAL, 4, "active", 1000, 1, now)],
        )
        .await
        .unwrap();
    assert_eq!(
        f.fill.reconcile(&w).await.unwrap()[0].matched,
        JobMatch::NoJobSeen
    );
    f.store
        .replace_jobs(
            &w,
            me(),
            None,
            now,
            &[
                job(ME_TEN_ORIGINAL, 3, "active", 1000, 1, now),
                job(ME_TEN_ORIGINAL, 3, "active", 2000, 2, now),
            ],
        )
        .await
        .unwrap();
    assert_eq!(
        f.fill.reconcile(&w).await.unwrap()[0].matched,
        JobMatch::NoJobSeen
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn install_from_job_takes_the_observed_end_time_and_never_consumes_by_itself() {
    let f = full("").await;
    let w = ws(WS);
    let plan = planned(&f, 3).await;
    // Nothing is installed just because a job appeared.
    let now = f.r.clock.now();
    f.store
        .replace_jobs(
            &w,
            me(),
            None,
            now,
            &[job(ME_TEN_ORIGINAL, 3, "active", 60_000, 1, now)],
        )
        .await
        .unwrap();
    f.fill.reconcile(&w).await.unwrap();
    let before = f.r.service.overview(&w).await.unwrap();
    assert_eq!(before.plans[0].status, JobStatus::Reserved);

    let view = f
        .fill
        .install_from_job(&w, &plan.id, plan.version)
        .await
        .unwrap();
    assert_eq!(view.status, JobStatus::Running);
    assert_eq!(view.ends_at, Some(UnixMillis(now.as_i64() + 60_000)));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn install_from_job_without_a_matching_job_is_refused() {
    let f = full("").await;
    let w = ws(WS);
    let plan = planned(&f, 3).await;
    assert!(matches!(
        f.fill.install_from_job(&w, &plan.id, plan.version).await,
        Err(IndustryError::Invalid(_))
    ));
    assert_eq!(
        f.r.service.overview(&w).await.unwrap().plans[0].status,
        JobStatus::Reserved
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_job_time_covers_every_requested_run() {
    let f = full("").await;
    let w = ws(WS);
    let one = f
        .fill
        .prefill(&w, request(ME_TEN_ORIGINAL, 1, Some("Home")))
        .await
        .unwrap();
    let three = f
        .fill
        .prefill(&w, request(ME_TEN_ORIGINAL, 3, Some("Home")))
        .await
        .unwrap();
    // One run: 3600 s x 0.60 x 0.85 x 0.80 x 0.88 = 1292.5 -> 1293. Three runs: 3877.6 -> 3878.
    assert_eq!(one.job_seconds, Ok(1293));
    assert_eq!(three.job_seconds, Ok(3878));
    // The largest run count of a plan still has a figure, not a silent overflow.
    let many = f
        .fill
        .prefill(&w, request(ME_TEN_ORIGINAL, 1_000_000, Some("Home")))
        .await
        .unwrap();
    assert_eq!(many.job_seconds, Ok(1_292_544_000));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_job_that_installed_one_plan_never_installs_the_next() {
    let f = full("").await;
    let w = ws(WS);
    let first = planned(&f, 3).await;
    let now = f.r.clock.now();
    f.store
        .replace_jobs(
            &w,
            me(),
            None,
            now,
            &[job(ME_TEN_ORIGINAL, 3, "active", 60_000, 1, now)],
        )
        .await
        .unwrap();
    let installed = f
        .fill
        .install_from_job(&w, &first.id, first.version)
        .await
        .unwrap();
    f.r.clock.advance(Duration::from_secs(61));
    f.r.service.deliver(&w, &installed.id, 3).await.unwrap();

    // The same job is still in ESI's cached list when the pilot plans the next run.
    let second = planned(&f, 3).await;
    let seen = matched(&f).await;
    assert_eq!(seen.len(), 1);
    assert_eq!(seen[0].plan_id, second.id);
    assert_eq!(seen[0].matched, JobMatch::NoJobSeen);
    assert!(matches!(
        f.fill
            .install_from_job(&w, &second.id, second.version)
            .await,
        Err(IndustryError::Invalid(_))
    ));
    assert_eq!(
        f.r.service
            .overview(&w)
            .await
            .unwrap()
            .plans
            .iter()
            .filter(|p| p.status == JobStatus::Reserved)
            .count(),
        1
    );

    // A job that ESI really started for the second plan still installs it.
    f.store
        .replace_jobs(
            &w,
            me(),
            None,
            now,
            &[
                job(ME_TEN_ORIGINAL, 3, "active", 60_000, 1, now),
                job(ME_TEN_ORIGINAL, 3, "active", 90_000, 2, now),
            ],
        )
        .await
        .unwrap();
    // Two unclaimed-looking candidates are impossible here: job 1 is claimed, job 2 is the match.
    let view = f
        .fill
        .install_from_job(&w, &second.id, second.version)
        .await
        .unwrap();
    assert_eq!(view.ends_at, Some(UnixMillis(now.as_i64() + 90_000)));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failed_install_frees_the_job_for_another_try() {
    let f = full("").await;
    let w = ws(WS);
    let plan = planned(&f, 3).await;
    let now = f.r.clock.now();
    f.store
        .replace_jobs(
            &w,
            me(),
            None,
            now,
            &[job(ME_TEN_ORIGINAL, 3, "active", 60_000, 1, now)],
        )
        .await
        .unwrap();
    assert!(f
        .fill
        .install_from_job(&w, &plan.id, plan.version + 7)
        .await
        .is_err());
    assert!(f
        .fill
        .install_from_job(&w, &plan.id, plan.version)
        .await
        .is_ok());
}
