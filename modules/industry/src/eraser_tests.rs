//! Deletion hooks against a disposable PostgreSQL database. Needs `TEST_POSTGRES_URL`.

use kernel::{
    CharacterRemovalListener, EveCharacterId, IndustryConsole, JobStatus, WorkspaceDataEraser,
};

use crate::testkit::*;
use crate::{IndustryEraser, IndustryStore};

async fn count(r: &Rig, table: &'static str, w: &str) -> i64 {
    // Test-only: the table names are literals from this file.
    let sql = match table {
        "blueprints" => "SELECT COUNT(*) FROM industry_blueprints WHERE workspace_id = $1",
        "materials" => "SELECT COUNT(*) FROM industry_recipe_materials WHERE workspace_id = $1",
        "plans" => "SELECT COUNT(*) FROM industry_plans WHERE workspace_id = $1",
        _ => "SELECT COUNT(*) FROM industry_plan_inputs WHERE workspace_id = $1",
    };
    sqlx::query_scalar(sql)
        .bind(w)
        .fetch_one(r.t.db.pool())
        .await
        .unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasing_a_workspace_removes_only_its_rows() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let (w, other) = (ws(WS), ws(OTHER_WS));
    for who in [&w, &other] {
        let bp = r.service.add_blueprint(who, original()).await.unwrap();
        r.service.create_plan(who, plan_for(&bp.id, 1)).await.ok();
    }
    let eraser = IndustryEraser::new(IndustryStore::new(r.t.db.clone()));
    assert_eq!(eraser.module(), "industry");
    let removed = eraser.erase_workspace(&w).await.unwrap();
    assert!(removed >= 3);
    for table in ["blueprints", "materials", "plans", "inputs"] {
        assert_eq!(count(&r, table, WS).await, 0, "{table}");
    }
    assert_eq!(count(&r, "blueprints", OTHER_WS).await, 1);
    // Running it again removes nothing and does not fail.
    assert_eq!(eraser.erase_workspace(&w).await.unwrap(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removing_a_character_cancels_reserved_plans_but_keeps_installed_jobs() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let a = r.service.add_blueprint(&w, original()).await.unwrap();
    let b = r.service.add_blueprint(&w, original()).await.unwrap();
    let reserved = r.service.create_plan(&w, plan_for(&a.id, 1)).await.unwrap();
    let installed = r.service.create_plan(&w, plan_for(&b.id, 1)).await.unwrap();
    let end = kernel::Clock::now(r.clock.as_ref()).plus(std::time::Duration::from_secs(60));
    r.service
        .install(&w, &installed.id, installed.version, end)
        .await
        .unwrap();

    let eraser = IndustryEraser::new(IndustryStore::new(r.t.db.clone()));
    eraser
        .character_removed(&w, EveCharacterId::new(CHARACTER))
        .await
        .unwrap();
    let overview = r.service.overview(&w).await.unwrap();
    let status = |id: &str| overview.plans.iter().find(|p| p.id == id).unwrap().status;
    assert_eq!(status(&reserved.id), JobStatus::Cancelled);
    assert_eq!(status(&installed.id), JobStatus::Running);
    assert!(overview.blueprints.iter().all(|b| b.owner.is_none()));
    // Inventory already dropped the character's reservations: nothing is left to settle.
    assert_eq!(r.service.recover().await.unwrap(), 0);
}
