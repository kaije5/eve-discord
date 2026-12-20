//! Deletion hooks: workspace erasure, workspace row cascade and character removal.

use kernel::{
    Channel, CharacterRemovalListener, EveCharacterId, GroupKey, HoldSpec, Leg, NewLine, NewTrip,
    StockSource, TripView, TypeId, WorkspaceDataEraser,
};

use crate::testkit::{group, harness, ws, Harness, CHARACTER, HOME, OTHER_WS, TRITANIUM, WS};
use crate::{TripEraser, TripStore};

async fn count(h: &Harness, table: &str, workspace: &str) -> i64 {
    let sql = match table {
        "trips" => "SELECT COUNT(*) FROM logistics_trips WHERE workspace_id = $1",
        "holds" => "SELECT COUNT(*) FROM logistics_holds WHERE workspace_id = $1",
        "lines" => "SELECT COUNT(*) FROM logistics_lines WHERE workspace_id = $1",
        "events" => "SELECT COUNT(*) FROM logistics_events WHERE workspace_id = $1",
        other => panic!("{other}"),
    };
    sqlx::query_scalar(sql)
        .bind(workspace)
        .fetch_one(h.db.db.pool())
        .await
        .unwrap()
}

/// Two outbound lines (one per source: the character and manual stock), one return line, all
/// allocated; the character's line collected when `collect` is set.
async fn trip(h: &Harness, workspace: &str, collect: bool) -> TripView {
    let w = ws(workspace);
    let t = h
        .service
        .create(
            &w,
            NewTrip {
                name: "Run".into(),
                origin_label: "Home".into(),
                destination_label: "Jita".into(),
            },
        )
        .await
        .unwrap();
    let t = h
        .service
        .add_hold(
            &w,
            &t.id,
            t.version,
            HoldSpec {
                name: "Cargo".into(),
                capacity_micro_m3: 100_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap();
    let hold = t.holds[0].id.clone();
    let manual = GroupKey {
        source: StockSource::Manual,
        location_id: HOME,
        type_id: TypeId::new(TRITANIUM),
    };
    h.inventory.set_stock(manual, 100);
    let mk = |leg, source| NewLine {
        leg,
        hold_id: hold.clone(),
        type_id: TypeId::new(TRITANIUM),
        quantity: 10,
        source,
        requirement_ref: "manual".into(),
        value_limit_hundredths: None,
    };
    let t = h
        .service
        .add_line(
            &w,
            &t.id,
            t.version,
            mk(Leg::Outbound, Some(group(HOME, TRITANIUM))),
        )
        .await
        .unwrap();
    let t = h
        .service
        .add_line(&w, &t.id, t.version, mk(Leg::Outbound, Some(manual)))
        .await
        .unwrap();
    let t = h
        .service
        .add_line(&w, &t.id, t.version, mk(Leg::Return, None))
        .await
        .unwrap();
    let t = h.service.allocate(&w, &t.id, t.version).await.unwrap();
    if collect {
        let line = t
            .lines
            .iter()
            .find(|l| l.source == Some(group(HOME, TRITANIUM)))
            .unwrap();
        h.service
            .collect(&w, &line.id, 0, 10, Channel::Web)
            .await
            .unwrap();
    }
    h.service.get(&w, &t.id).await.unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasing_a_workspace_removes_all_its_rows_and_only_its_rows() {
    let h = harness().await;
    trip(&h, WS, true).await;
    trip(&h, OTHER_WS, false).await;
    let eraser = TripEraser::new(TripStore::new(h.db.db.clone()));
    assert_eq!(eraser.module(), "logistics");
    let removed = eraser.erase_workspace(&ws(WS)).await.unwrap();
    assert!(removed > 0);
    for table in ["trips", "holds", "lines", "events"] {
        assert_eq!(count(&h, table, WS).await, 0, "{table}");
        assert!(
            count(&h, table, OTHER_WS).await > 0,
            "{table} of the other workspace stays"
        );
    }
    assert_eq!(
        eraser.erase_workspace(&ws(WS)).await.unwrap(),
        0,
        "a second run finds nothing"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn deleting_the_workspace_row_cascades_even_without_an_eraser() {
    let h = harness().await;
    trip(&h, WS, true).await;
    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
        .bind(WS)
        .execute(h.db.db.pool())
        .await
        .unwrap();
    for table in ["trips", "holds", "lines", "events"] {
        assert_eq!(count(&h, table, WS).await, 0, "{table}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removing_a_character_drops_its_uncollected_lines_and_keeps_collected_goods() {
    let h = harness().await;
    let t = trip(&h, WS, false).await;
    let before = t.version;
    let eraser = TripEraser::new(TripStore::new(h.db.db.clone()));
    eraser
        .character_removed(&ws(WS), EveCharacterId::new(CHARACTER))
        .await
        .unwrap();
    let after = h.service.get(&ws(WS), &t.id).await.unwrap();
    let outbound: Vec<_> = after
        .lines
        .iter()
        .filter(|l| l.leg == Leg::Outbound)
        .collect();
    assert_eq!(outbound.len(), 1, "only the manual line remains");
    assert_eq!(outbound[0].source.unwrap().source, StockSource::Manual);
    assert!(after.lines.iter().any(|l| l.leg == Leg::Return));
    assert!(after.version > before);
    // Repeating the hook is harmless.
    eraser
        .character_removed(&ws(WS), EveCharacterId::new(CHARACTER))
        .await
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removing_a_character_never_drops_goods_already_collected() {
    let h = harness().await;
    let t = trip(&h, WS, true).await;
    let eraser = TripEraser::new(TripStore::new(h.db.db.clone()));
    eraser
        .character_removed(&ws(WS), EveCharacterId::new(CHARACTER))
        .await
        .unwrap();
    let after = h.service.get(&ws(WS), &t.id).await.unwrap();
    let custody: u64 = after.lines.iter().map(|l| l.in_custody()).sum();
    assert_eq!(custody, 10, "the collected units stay with the pilot");
    assert!(after.custody_open);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_with_the_same_character_is_untouched() {
    let h = harness().await;
    trip(&h, OTHER_WS, false).await;
    let eraser = TripEraser::new(TripStore::new(h.db.db.clone()));
    eraser
        .character_removed(&ws(WS), EveCharacterId::new(CHARACTER))
        .await
        .unwrap();
    assert_eq!(count(&h, "lines", OTHER_WS).await, 3);
}
