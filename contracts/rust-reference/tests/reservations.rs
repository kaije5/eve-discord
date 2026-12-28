//! Runs the shared reservation scenarios against the Rust provider on PostgreSQL. Needs
//! `TEST_POSTGRES_URL` (a disposable server), like every database test of this repository.
#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::collections::HashMap;
use std::sync::Arc;

use common::{load, text, u64_of};
use inventory::{InventoryStore, ReservationService, RootKind, SnapshotCommit, StockGroup};
use kernel::{
    EveCharacterId, GroupKey, InventoryReservations, ManualClock, ReservationError, ReservationId,
    ReservationState, ReserveRequest, StockSource, TypeId, UnixMillis, WorkspaceId,
};
use platform_storage::testing::TestDb;
use serde_json::{json, Value};
use tokio::sync::Barrier;

const WS_A: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const WS_B: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

struct Rig {
    _t: TestDb,
    store: InventoryStore,
    clock: Arc<ManualClock>,
    svc: std::sync::Mutex<Arc<ReservationService>>,
    groups: HashMap<String, GroupKey>,
    refs: std::sync::Mutex<HashMap<String, ReservationId>>,
}

fn ws(name: &str) -> WorkspaceId {
    (if name == "a" { WS_A } else { WS_B }).parse().unwrap()
}

fn parse_group(v: &Value) -> GroupKey {
    let source = match text(v, "source") {
        "manual" => StockSource::Manual,
        other => StockSource::Character(EveCharacterId::new(
            other.strip_prefix("character:").unwrap().parse().unwrap(),
        )),
    };
    GroupKey {
        source,
        location_id: text(v, "location_id").parse().unwrap(),
        type_id: TypeId::new(u64_of(v, "type_id").try_into().unwrap()),
    }
}

async fn rig(file: &Value, start: i64, enabled: bool) -> Rig {
    let t = TestDb::migrated().await;
    for w in [WS_A, WS_B] {
        sqlx::query("INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)")
            .bind(w)
            .execute(t.db.pool())
            .await
            .unwrap();
    }
    let store = InventoryStore::new(t.another().await);
    let clock = Arc::new(ManualClock::new(UnixMillis(start)));
    let svc = Arc::new(ReservationService::new(
        store.clone(),
        clock.clone(),
        enabled,
    ));
    let groups = file["groups"]
        .as_object()
        .unwrap()
        .iter()
        .map(|(k, v)| (k.clone(), parse_group(v)))
        .collect();
    Rig {
        _t: t,
        store,
        clock,
        svc: std::sync::Mutex::new(svc),
        groups,
        refs: Default::default(),
    }
}

fn err_json(e: &ReservationError) -> Value {
    match e {
        ReservationError::Insufficient { available } => {
            json!({"err": "insufficient", "available": available})
        }
        ReservationError::Disabled => json!({"err": "disabled"}),
        ReservationError::Invalid => json!({"err": "invalid"}),
        ReservationError::NotFound => json!({"err": "not_found"}),
        ReservationError::WrongState => json!({"err": "wrong_state"}),
        ReservationError::Conflict => json!({"err": "conflict"}),
        ReservationError::Unavailable => json!({"err": "unavailable"}),
    }
}

fn state_name(s: ReservationState) -> &'static str {
    match s {
        ReservationState::Active => "active",
        ReservationState::Released => "released",
        ReservationState::Consumed => "consumed",
    }
}

impl Rig {
    fn svc(&self) -> Arc<ReservationService> {
        self.svc.lock().unwrap().clone()
    }

    fn rid(&self, alias: &str) -> ReservationId {
        self.refs
            .lock()
            .unwrap()
            .get(alias)
            .cloned()
            .unwrap_or_else(|| "f".repeat(32).parse().unwrap())
    }

    /// The outcome of reserve/release/consume in the cases' vocabulary, plus the reservation.
    async fn act(&self, step: &Value) -> (Value, Option<kernel::Reservation>) {
        let w = ws(text(step, "ws"));
        match text(step, "op") {
            "reserve" => {
                let req = ReserveRequest {
                    idempotency_key: text(step, "key").to_owned(),
                    owner_ref: text(step, "owner").to_owned(),
                    group: self.groups[text(step, "group")],
                    quantity: u64_of(step, "quantity"),
                };
                match self.svc().reserve(&w, req).await {
                    Ok(r) => (json!({"ok": {"state": state_name(r.state)}}), Some(r)),
                    Err(e) => (err_json(&e), None),
                }
            }
            op => {
                let id = self.rid(text(step, "ref"));
                let r = if op == "release" {
                    self.svc().release(&w, &id).await
                } else {
                    self.svc().consume(&w, &id).await
                };
                (
                    r.map_or_else(|e| err_json(&e), |()| json!({"ok": true})),
                    None,
                )
            }
        }
    }

    async fn run(&self, step: &Value) {
        let name = text(step, "op");
        match name {
            "observe" => {
                let g = self.groups[text(step, "group")];
                let StockSource::Character(c) = g.source else {
                    panic!("only character groups can be observed")
                };
                self.store
                    .commit_snapshot(&SnapshotCommit {
                        workspace: ws(text(step, "ws")),
                        character: c,
                        observed_at: None,
                        now: UnixMillis(text(step, "at").parse().unwrap()),
                        skipped_invalid: 0,
                        groups: vec![StockGroup {
                            root_location_id: g.location_id,
                            root_kind: RootKind::Station,
                            type_id: g.type_id,
                            eligible: u64_of(step, "eligible"),
                            assembled: 0,
                            fitted: 0,
                            hold: 0,
                            non_transferable: 0,
                            unresolved: 0,
                        }],
                    })
                    .await
                    .unwrap();
            }
            "floor" => self
                .store
                .set_floor(
                    &ws(text(step, "ws")),
                    TypeId::new(u64_of(step, "type_id").try_into().unwrap()),
                    u64_of(step, "quantity"),
                    self.clock.now_for_test(),
                )
                .await
                .unwrap(),
            "clock" => self
                .clock
                .set(UnixMillis(text(step, "set").parse().unwrap())),
            "reserve" | "release" | "consume" => {
                let (got, resv) = self.act(step).await;
                let want = &step["expect"];
                if let Some(ok) = want["ok"].as_object() {
                    assert_eq!(got["ok"]["state"], ok["state"], "{name} {step}");
                    if let Some(same) = ok.get("same_as") {
                        assert_eq!(
                            resv.as_ref().unwrap().id,
                            self.rid(same.as_str().unwrap()),
                            "{step}"
                        );
                    }
                } else {
                    assert_eq!(&got, want, "{step}");
                }
                if let (Some(alias), Some(r)) = (step["as"].as_str(), resv) {
                    self.refs.lock().unwrap().insert(alias.to_owned(), r.id);
                }
            }
            "available" => {
                let a = self
                    .svc()
                    .available(&ws(text(step, "ws")), self.groups[text(step, "group")])
                    .await
                    .unwrap();
                let got = json!({"eligible": a.eligible, "reserved": a.reserved, "floor": a.floor, "available": a.available, "deficit": a.deficit});
                assert_eq!(got, step["expect"], "{step}");
            }
            other => panic!("unknown op {other}"),
        }
    }
}

trait NowForTest {
    fn now_for_test(&self) -> UnixMillis;
}
impl NowForTest for ManualClock {
    fn now_for_test(&self) -> UnixMillis {
        kernel::Clock::now(self)
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn shared_reservation_scenarios() {
    let file = load("inventory-reservations/scenarios.json");
    for sc in file["scenarios"].as_array().unwrap() {
        let name = text(sc, "name");
        let mut enabled = true;
        let r = Arc::new(
            rig(
                &file,
                text(sc, "clock_start_unix_ms").parse().unwrap(),
                enabled,
            )
            .await,
        );
        for step in sc["steps"].as_array().unwrap() {
            match text(step, "op") {
                "reservations_enabled" => {
                    enabled = step["value"].as_bool().unwrap();
                    *r.svc.lock().unwrap() = Arc::new(ReservationService::new(
                        r.store.clone(),
                        r.clock.clone(),
                        enabled,
                    ));
                }
                "race" => {
                    let steps = step["steps"].as_array().unwrap();
                    let barrier = Arc::new(Barrier::new(steps.len()));
                    let mut tasks = Vec::new();
                    for s in steps {
                        let (r, s, b) = (r.clone(), s.clone(), barrier.clone());
                        tasks.push(tokio::spawn(async move {
                            b.wait().await;
                            r.act(&s).await.0
                        }));
                    }
                    let mut got = Vec::new();
                    for t in tasks {
                        got.push(t.await.unwrap().to_string());
                    }
                    let mut want: Vec<String> = step["expect_outcomes"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(Value::to_string)
                        .collect();
                    got.sort();
                    want.sort();
                    assert_eq!(got, want, "{name}: race");
                }
                _ => r.run(step).await,
            }
        }
    }
}
