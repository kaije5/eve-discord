//! Reference data, observations and profiles against a disposable PostgreSQL database. Needs
//! `TEST_POSTGRES_URL`.

use std::collections::HashMap;

use kernel::{EveCharacterId, FacilityProfile, IndustryError, TypeId, UnixMillis};
use platform_eve::{EsiBlueprint, EsiCostIndex, EsiJob, EsiPrice, EsiStanding, SdeRecipe};

use crate::fill_store::ObsSource;
use crate::testkit::*;
use crate::IndustryStore;

const NOW: UnixMillis = UnixMillis(1_000_000);

fn recipe(blueprint: u32) -> SdeRecipe {
    SdeRecipe {
        blueprint_type_id: TypeId::new(blueprint),
        product_type_id: TypeId::new(blueprint - 1),
        product_per_run: 2,
        time_seconds: 600,
        // The SDE can list a material twice: the quantities add up.
        materials: vec![
            (TypeId::new(34), 80),
            (TypeId::new(35), 10),
            (TypeId::new(34), 6),
        ],
    }
}

fn bp(item: u64, me: u8) -> EsiBlueprint {
    EsiBlueprint {
        item_id: item,
        type_id: TypeId::new(682),
        location_id: HOME,
        location_flag: "Hangar".into(),
        quantity: -1,
        runs: -1,
        me,
        te: 4,
    }
}

fn job(id: u64) -> EsiJob {
    EsiJob {
        job_id: id,
        activity_id: 1,
        blueprint_id: 1,
        blueprint_type_id: TypeId::new(682),
        product_type_id: Some(TypeId::new(681)),
        runs: 3,
        facility_id: HOME,
        status: "active".into(),
        start_date: UnixMillis(10),
        end_date: UnixMillis(20),
    }
}

fn character(id: u64) -> EveCharacterId {
    EveCharacterId::new(id)
}

fn profile(name: &str) -> FacilityProfile {
    FacilityProfile {
        name: name.into(),
        system_id: 30_000_142,
        facility_tax_bp: 250,
        job_cost_bonus_bp: 300,
        surcharge_bp: 400,
        material_modifiers_bp: vec![100, 420],
        time_modifiers_bp: vec![1500],
        is_npc_station: false,
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn recipes_are_replaced_whole_and_an_unchanged_version_is_skipped() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    assert!(store.sde_state().await.unwrap().is_none());
    assert!(store
        .replace_sde_recipes("R1", "v1", &[recipe(682), recipe(684)], NOW)
        .await
        .unwrap());
    let stored = store.sde_recipe(TypeId::new(682)).await.unwrap().unwrap();
    assert_eq!(stored.product_per_run, 2);
    assert_eq!(stored.time_seconds, 600);
    assert_eq!(
        stored.materials,
        vec![(TypeId::new(34), 86), (TypeId::new(35), 10)]
    );
    // The same table version is not loaded again.
    assert!(!store
        .replace_sde_recipes("R1", "v1", &[recipe(686)], NOW)
        .await
        .unwrap());
    assert!(store.sde_recipe(TypeId::new(686)).await.unwrap().is_none());
    // A new version replaces everything.
    assert!(store
        .replace_sde_recipes("R2", "v2", &[recipe(686)], NOW)
        .await
        .unwrap());
    assert!(store.sde_recipe(TypeId::new(682)).await.unwrap().is_none());
    let state = store.sde_state().await.unwrap().unwrap();
    assert_eq!(
        (state.release_id.as_str(), state.table_version.as_str()),
        ("R2", "v2")
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cost_data_keeps_an_unknown_price_unknown() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let indices = [EsiCostIndex {
        system_id: 30_000_142,
        manufacturing_ppb: 35_700_000,
    }];
    let prices = [
        EsiPrice {
            type_id: TypeId::new(34),
            adjusted_hundredths: Some(525),
        },
        EsiPrice {
            type_id: TypeId::new(35),
            adjusted_hundredths: None,
        },
        EsiPrice {
            type_id: TypeId::new(36),
            adjusted_hundredths: Some(0),
        },
    ];
    store
        .replace_cost_data(
            &indices,
            &prices,
            Some(UnixMillis(5)),
            Some(UnixMillis(6)),
            NOW,
        )
        .await
        .unwrap();
    assert_eq!(
        store.cost_index(30_000_142).await.unwrap(),
        Some(35_700_000)
    );
    assert_eq!(store.cost_index(30_000_999).await.unwrap(), None);
    let got = store
        .adjusted_prices(&[
            TypeId::new(34),
            TypeId::new(35),
            TypeId::new(36),
            TypeId::new(37),
        ])
        .await
        .unwrap();
    let want: HashMap<TypeId, Option<u64>> = [
        (TypeId::new(34), Some(525)),
        (TypeId::new(35), None),
        (TypeId::new(36), Some(0)),
    ]
    .into();
    // A type ESI never listed is absent; an unpriced one is `None`; a zero price is `Some(0)`.
    assert_eq!(got, want);
    // A second load replaces the first.
    store
        .replace_cost_data(&[], &[], None, None, NOW)
        .await
        .unwrap();
    assert_eq!(store.cost_index(30_000_142).await.unwrap(), None);
    let state = store.cost_state().await.unwrap().unwrap();
    assert_eq!(state.indices_observed_at, None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn observations_are_replaced_whole_per_character() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let (w, a, b) = (ws(WS), character(CHARACTER), character(CHARACTER + 1));
    store
        .replace_blueprints(&w, a, Some(UnixMillis(7)), NOW, &[bp(1, 10), bp(2, 0)])
        .await
        .unwrap();
    store
        .replace_blueprints(&w, b, None, NOW, &[bp(1, 3)])
        .await
        .unwrap();
    store
        .replace_blueprints(&w, a, Some(UnixMillis(8)), NOW, &[bp(2, 5)])
        .await
        .unwrap();
    let mine = store.blueprints_of(&w, a).await.unwrap();
    assert_eq!(mine.len(), 1);
    assert_eq!((mine[0].item_id, mine[0].me), (2, 5));
    assert_eq!(store.blueprints_of(&w, b).await.unwrap().len(), 1);
    let state = store
        .observation_state(&w, a, ObsSource::Blueprints)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(state.observed_at, Some(UnixMillis(8)));
    assert_eq!(state.rows, 1);
    // Another workspace sees nothing.
    assert!(store
        .blueprints_of(&ws(OTHER_WS), a)
        .await
        .unwrap()
        .is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_bad_row_keeps_the_previous_set() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let (w, a) = (ws(WS), character(CHARACTER));
    store
        .replace_blueprints(&w, a, None, NOW, &[bp(1, 10)])
        .await
        .unwrap();
    // ME 11 does not exist: the whole replacement is refused.
    let err = store
        .replace_blueprints(&w, a, None, NOW, &[bp(2, 1), bp(3, 11)])
        .await
        .unwrap_err();
    assert!(matches!(err, IndustryError::Invalid(_)));
    let kept = store.blueprints_of(&w, a).await.unwrap();
    assert_eq!(kept.iter().map(|b| b.item_id).collect::<Vec<_>>(), vec![1]);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn too_many_rows_are_refused_without_touching_old_ones() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let (w, a) = (ws(WS), character(CHARACTER));
    store
        .replace_jobs(&w, a, None, NOW, &[job(1)])
        .await
        .unwrap();
    let many: Vec<EsiJob> = (0..=crate::fill_store::MAX_JOBS as u64).map(job).collect();
    assert!(matches!(
        store.replace_jobs(&w, a, None, NOW, &many).await,
        Err(IndustryError::Invalid(_))
    ));
    assert_eq!(store.jobs_of(&w, a).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn skills_and_standings_round_trip_and_purge_is_per_character() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let (w, a, b) = (ws(WS), character(CHARACTER), character(CHARACTER + 1));
    for c in [a, b] {
        store
            .replace_skills(&w, c, None, NOW, &[(3380, 5), (3388, 4)])
            .await
            .unwrap();
        store
            .replace_standings(
                &w,
                c,
                None,
                NOW,
                &[EsiStanding {
                    from_id: 500_001,
                    from_type: "faction".into(),
                    standing_milli: -1500,
                }],
            )
            .await
            .unwrap();
        store
            .replace_blueprints(&w, c, None, NOW, &[bp(1, 1)])
            .await
            .unwrap();
        store
            .replace_jobs(&w, c, None, NOW, &[job(9)])
            .await
            .unwrap();
    }
    store.save_profile(&w, &profile("Home")).await.unwrap();
    assert_eq!(
        store.skills_of(&w, a).await.unwrap(),
        Some(vec![(3380, 5), (3388, 4)])
    );
    assert_eq!(store.skills_of(&w, character(1)).await.unwrap(), None);
    assert_eq!(
        store.standings_of(&w, a).await.unwrap()[0].standing_milli,
        -1500
    );

    store.purge_character_observations(&w, a).await.unwrap();
    assert_eq!(store.skills_of(&w, a).await.unwrap(), None);
    assert!(store.blueprints_of(&w, a).await.unwrap().is_empty());
    assert!(store.jobs_of(&w, a).await.unwrap().is_empty());
    assert!(store
        .observation_state(&w, a, ObsSource::Skills)
        .await
        .unwrap()
        .is_none());
    assert!(store.skills_of(&w, b).await.unwrap().is_some());
    assert_eq!(store.profiles(&w).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn profiles_are_validated_and_updated_by_name() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let w = ws(WS);
    store.save_profile(&w, &profile("Home")).await.unwrap();
    let mut changed = profile("Home");
    changed.facility_tax_bp = 100;
    store.save_profile(&w, &changed).await.unwrap();
    let all = store.profiles(&w).await.unwrap();
    assert_eq!(all, vec![changed]);
    assert_eq!(store.profile(&w, "Nowhere").await.unwrap(), None);

    for bad in [
        FacilityProfile {
            job_cost_bonus_bp: 10_001,
            ..profile("A")
        },
        FacilityProfile {
            facility_tax_bp: 100_001,
            ..profile("A")
        },
        FacilityProfile {
            material_modifiers_bp: vec![1; 5],
            ..profile("A")
        },
        FacilityProfile {
            time_modifiers_bp: vec![10_001],
            ..profile("A")
        },
        FacilityProfile {
            name: String::new(),
            ..profile("A")
        },
    ] {
        assert!(matches!(
            store.save_profile(&w, &bad).await,
            Err(IndustryError::Invalid(_))
        ));
    }
    for i in 0..19 {
        store
            .save_profile(&w, &profile(&format!("P{i}")))
            .await
            .unwrap();
    }
    // 20 profiles is the limit; the 21st is refused, an existing one can still change.
    assert!(matches!(
        store.save_profile(&w, &profile("one too many")).await,
        Err(IndustryError::Invalid(_))
    ));
    store.save_profile(&w, &profile("P3")).await.unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn deleting_a_workspace_removes_observations_and_keeps_shared_data() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let (w, a) = (ws(WS), character(CHARACTER));
    store
        .replace_sde_recipes("R1", "v1", &[recipe(682)], NOW)
        .await
        .unwrap();
    store
        .replace_blueprints(&w, a, None, NOW, &[bp(1, 1)])
        .await
        .unwrap();
    store
        .replace_jobs(&w, a, None, NOW, &[job(1)])
        .await
        .unwrap();
    store
        .replace_skills(&w, a, None, NOW, &[(3380, 1)])
        .await
        .unwrap();
    store.save_profile(&w, &profile("Home")).await.unwrap();
    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
        .bind(WS)
        .execute(t.db.pool())
        .await
        .unwrap();
    for table in [
        "industry_character_blueprints",
        "industry_character_jobs",
        "industry_character_skills",
        "industry_observation_state",
        "industry_facility_profiles",
    ] {
        let n: i64 =
            sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT COUNT(*) FROM {table}")))
                .fetch_one(t.db.pool())
                .await
                .unwrap();
        assert_eq!(n, 0, "{table}");
    }
    assert!(store.sde_recipe(TypeId::new(682)).await.unwrap().is_some());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_recipe_and_its_release_always_come_from_one_load() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    let load = {
        let store = store.clone();
        move |n: u64| {
            let store = store.clone();
            async move {
                let mut r = recipe(682);
                r.time_seconds = n;
                r.materials = vec![(TypeId::new(34), n)];
                store
                    .replace_sde_recipes(&format!("R{n}"), &format!("v{n}"), &[r], NOW)
                    .await
                    .unwrap();
            }
        }
    };
    load(1).await;
    let writer = {
        let load = load.clone();
        tokio::spawn(async move {
            for n in 2..40 {
                load(n).await;
            }
        })
    };
    for _ in 0..200 {
        let (recipe, release) = store
            .sde_recipe_versioned(TypeId::new(682))
            .await
            .unwrap()
            .unwrap();
        // Header, materials and release name the same load.
        assert_eq!(format!("R{}", recipe.time_seconds), release);
        assert_eq!(
            recipe.materials,
            vec![(TypeId::new(34), recipe.time_seconds)]
        );
    }
    writer.await.unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_check_moves_the_checked_time_but_not_the_load_time() {
    let t = test_db().await;
    let store = IndustryStore::new(t.db.clone());
    store
        .replace_sde_recipes("R1", "v1", &[recipe(682)], UnixMillis(100))
        .await
        .unwrap();
    store
        .confirm_sde_version("v1", UnixMillis(900))
        .await
        .unwrap();
    // A check of some other version changes nothing, and time never goes back.
    store
        .confirm_sde_version("v0", UnixMillis(5_000))
        .await
        .unwrap();
    store
        .confirm_sde_version("v1", UnixMillis(500))
        .await
        .unwrap();
    let state = store.sde_state().await.unwrap().unwrap();
    assert_eq!(state.loaded_at, UnixMillis(100));
    assert_eq!(state.checked_at, UnixMillis(900));
}
