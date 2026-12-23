//! L02 proof over PostgreSQL (`TEST_POSTGRES_URL`) with the real colonies service: an extractor
//! about to expire shows under "Needs you now" with a link, stays hidden while snoozed, and leaves
//! by itself once a sync shows it restarted. Nothing is clicked "done".
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use colonies::model::{Extractor, Pin, Role, Route};
use colonies::{ColoniesAttention, ColoniesService, ColoniesStore, Layout, SchematicBook};
use kernel::{
    AttentionSource, Band, EveCharacterId, ManualClock, TodayConsole, TodayError, TypeId,
    UnixMillis, WorkspaceId,
};
use platform_storage::testing::TestDb;
use today::{PgSnoozeStore, TodayService};

const NOW: i64 = 1_800_000_000_000;
const HOUR: i64 = 3_600_000;
const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OTHER: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const CHARACTER: u64 = 2_112_625_428;

fn layout(expiry: i64) -> Layout {
    Layout {
        character: EveCharacterId::new(CHARACTER),
        planet_id: 40_000_001,
        planet_type: "barren".into(),
        solar_system_id: 30_000_001,
        upgrade_level: 4,
        last_update: UnixMillis(NOW - HOUR),
        pins: vec![
            Pin {
                pin_id: 1,
                type_id: TypeId::new(2848),
                role: Role::Extractor(Extractor {
                    product: Some(TypeId::new(2268)),
                    cycle_secs: 1800,
                    qty_per_cycle: 100,
                    heads: 4,
                    install: Some(UnixMillis(NOW - HOUR)),
                    expiry: Some(UnixMillis(expiry)),
                }),
                contents: None,
            },
            Pin {
                pin_id: 2,
                type_id: TypeId::new(2473),
                role: Role::Other,
                contents: Some(vec![(TypeId::new(2268), 300)]),
            },
        ],
        routes: vec![Route {
            route_id: 10,
            source: 1,
            destination: 2,
            content_type: TypeId::new(2268),
            quantity: 100,
        }],
    }
}

struct Rig {
    _t: TestDb,
    store: ColoniesStore,
    today: TodayService,
    clock: Arc<ManualClock>,
}

fn w(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

async fn rig() -> Rig {
    let t = TestDb::migrated().await;
    for ws in [WS, OTHER] {
        sqlx::query(
            "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
        )
        .bind(ws)
        .execute(t.db.pool())
        .await
        .unwrap();
    }
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let store = ColoniesStore::new(t.db.clone());
    let colonies = Arc::new(ColoniesService::new(
        store.clone(),
        Arc::new(SchematicBook::default()),
        clock.clone(),
        true,
        Duration::from_secs(6 * 3_600),
    ));
    let source: Arc<dyn AttentionSource> =
        Arc::new(ColoniesAttention::new(colonies, clock.clone()));
    let today = TodayService::new(
        vec![source],
        Arc::new(PgSnoozeStore::new(t.db.clone())),
        clock.clone(),
    );
    Rig {
        _t: t,
        store,
        today,
        clock,
    }
}

async fn sync(rig: &Rig, ws: &str, expiry: i64) {
    rig.store
        .commit_layouts(
            &w(ws),
            EveCharacterId::new(CHARACTER),
            &[layout(expiry)],
            rig.clock.now_ms(),
            rig.clock.now_ms(),
        )
        .await
        .unwrap();
}

trait Ms {
    fn now_ms(&self) -> UnixMillis;
}

impl Ms for ManualClock {
    fn now_ms(&self) -> UnixMillis {
        kernel::Clock::now(self)
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_expiring_extractor_shows_with_a_link_and_leaves_after_a_sync_shows_it_restarted() {
    let rig = rig().await;
    sync(&rig, WS, NOW + 2 * HOUR).await;

    let view = rig.today.overview(&w(WS)).await.unwrap();
    assert_eq!(view.items.len(), 1);
    let item = &view.items[0];
    assert_eq!(item.band, Band::NeedsNow);
    assert_eq!(item.link, "/app/colonies");
    assert_eq!(item.due, Some(UnixMillis(NOW + 2 * HOUR)));

    // The pilot restarts the extractor in game; the next colony sync shows a new program.
    sync(&rig, WS, NOW + 3 * 24 * HOUR).await;
    let after = rig.today.overview(&w(WS)).await.unwrap();
    assert!(after.items.is_empty() && after.snoozed.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_snooze_survives_refresh_until_the_evidence_changes() {
    let rig = rig().await;
    sync(&rig, WS, NOW + 2 * HOUR).await;
    let key = rig.today.overview(&w(WS)).await.unwrap().items[0]
        .key
        .clone();
    rig.today.snooze(&w(WS), &key).await.unwrap();
    for _ in 0..2 {
        let view = rig.today.overview(&w(WS)).await.unwrap();
        assert!(view.items.is_empty());
        assert_eq!(view.snoozed.len(), 1);
    }
    // The program ends while the item is snoozed: the evidence changed, so it comes back.
    rig.clock.advance(Duration::from_secs(3 * 3_600));
    let view = rig.today.overview(&w(WS)).await.unwrap();
    assert_eq!(view.items.len(), 1);
    assert!(view.snoozed.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_sees_nothing_and_cannot_snooze_the_key() {
    let rig = rig().await;
    sync(&rig, WS, NOW + 2 * HOUR).await;
    let key = rig.today.overview(&w(WS)).await.unwrap().items[0]
        .key
        .clone();
    let theirs = rig.today.overview(&w(OTHER)).await.unwrap();
    assert!(theirs.items.is_empty());
    assert_eq!(
        rig.today.snooze(&w(OTHER), &key).await,
        Err(TodayError::NotFound)
    );
}
