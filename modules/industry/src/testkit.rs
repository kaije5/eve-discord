//! A migrated disposable PostgreSQL database and a fake of the inventory port for the industry
//! tests.
#![allow(dead_code)]

use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    Availability, BlueprintKind, EveCharacterId, GroupKey, InventoryReservations, ManualClock,
    NewBlueprint, NewPlan, Reservation, ReservationError, ReservationId, ReservationState,
    ReserveRequest, StockSource, TypeId, UnixMillis, WorkspaceId,
};

use crate::{IndustryService, IndustrySettings, IndustryStore};

pub use platform_storage::testing::TestDb;

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const HOME: u64 = 60_000_004;
pub const TRITANIUM: u32 = 34;
pub const PYERITE: u32 = 35;
pub const PRODUCT: u32 = 1_230;

pub async fn test_db() -> TestDb {
    let t = TestDb::migrated().await;
    for workspace in [WS, OTHER_WS] {
        sqlx::query(
            "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
        )
        .bind(workspace)
        .execute(t.db.pool())
        .await
        .unwrap();
    }
    t
}

pub fn ws(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

pub fn group(type_id: u32) -> GroupKey {
    GroupKey {
        source: StockSource::Character(EveCharacterId::new(CHARACTER)),
        location_id: HOME,
        type_id: TypeId::new(type_id),
    }
}

/// An original (ME 0): 100 Tritanium and 10 Pyerite per run, one product per run.
pub fn original() -> NewBlueprint {
    NewBlueprint {
        blueprint_type_id: TypeId::new(PRODUCT + 1),
        product_type_id: TypeId::new(PRODUCT),
        product_per_run: 1,
        kind: BlueprintKind::Original,
        runs_remaining: None,
        me_level: 0,
        te_level: 0,
        owner: Some(EveCharacterId::new(CHARACTER)),
        recipe_version: "test-recipe-1".into(),
        materials: vec![(TypeId::new(TRITANIUM), 100), (TypeId::new(PYERITE), 10)],
    }
}

pub fn copy_with(runs: u64) -> NewBlueprint {
    NewBlueprint {
        kind: BlueprintKind::Copy,
        runs_remaining: Some(runs),
        ..original()
    }
}

pub fn plan_for(blueprint_id: &str, runs: u64) -> NewPlan {
    NewPlan {
        blueprint_id: blueprint_id.to_owned(),
        name: "Test build".into(),
        runs,
        facility_modifiers_bp: Vec::new(),
        install_fee: None,
        source: StockSource::Character(EveCharacterId::new(CHARACTER)),
        location_id: HOME,
    }
}

/// In-memory stand-in for the inventory port: stock per group, atomic per call.
#[derive(Default)]
pub struct FakeInventory {
    stock: Mutex<BTreeMap<GroupKey, u64>>,
    reservations: Mutex<HashMap<String, (String, Reservation)>>,
    pub fail_settle: Mutex<bool>,
    /// `reserve` answers `Insufficient` for this type although `available` shows it free: a
    /// race lost between the check and the reservation.
    pub lose_race_for: Mutex<Option<u32>>,
    /// `reserve` stores the reservation for this type, then answers `Unavailable`: the request
    /// committed but its reply was lost.
    pub commit_then_fail_for: Mutex<Option<u32>>,
}

impl FakeInventory {
    pub fn with_stock(entries: &[(u32, u64)]) -> Arc<Self> {
        let fake = Arc::new(Self::default());
        for (type_id, quantity) in entries {
            fake.stock
                .lock()
                .unwrap()
                .insert(group(*type_id), *quantity);
        }
        fake
    }

    pub fn states(&self) -> Vec<(u32, u64, ReservationState)> {
        let mut all: Vec<_> = self
            .reservations
            .lock()
            .unwrap()
            .values()
            .map(|(_, r)| (r.group.type_id.get(), r.quantity, r.state))
            .collect();
        all.sort_by_key(|(t, q, _)| (*t, *q));
        all
    }

    pub fn active(&self, type_id: u32) -> u64 {
        self.states()
            .iter()
            .filter(|(t, _, s)| *t == type_id && *s == ReservationState::Active)
            .map(|(_, q, _)| q)
            .sum()
    }

    fn held(&self, group: GroupKey) -> u64 {
        self.reservations
            .lock()
            .unwrap()
            .values()
            .filter(|(_, r)| r.group == group && r.state != ReservationState::Released)
            .map(|(_, r)| r.quantity)
            .sum()
    }

    fn finish(&self, id: &ReservationId, target: ReservationState) -> Result<(), ReservationError> {
        if *self.fail_settle.lock().unwrap() {
            return Err(ReservationError::Unavailable);
        }
        let mut all = self.reservations.lock().unwrap();
        let Some((_, r)) = all.values_mut().find(|(_, r)| &r.id == id) else {
            return Err(ReservationError::NotFound);
        };
        match r.state {
            ReservationState::Active => {
                r.state = target;
                Ok(())
            }
            s if s == target => Ok(()),
            _ => Err(ReservationError::WrongState),
        }
    }
}

impl InventoryReservations for FakeInventory {
    fn available<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        group: GroupKey,
    ) -> BoxFuture<'a, Result<Availability, ReservationError>> {
        Box::pin(async move {
            let eligible = self.stock.lock().unwrap().get(&group).copied().unwrap_or(0);
            let reserved = self.held(group);
            Ok(Availability {
                eligible,
                reserved,
                floor: 0,
                available: eligible.saturating_sub(reserved),
                deficit: 0,
            })
        })
    }

    fn reserve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: ReserveRequest,
    ) -> BoxFuture<'a, Result<Reservation, ReservationError>> {
        Box::pin(async move {
            let key = format!("{}:{}", w.as_str(), request.idempotency_key);
            let digest = format!("{:?}{}", request.group, request.quantity);
            if let Some((d, existing)) = self.reservations.lock().unwrap().get(&key) {
                return if *d == digest {
                    Ok(existing.clone())
                } else {
                    Err(ReservationError::Conflict)
                };
            }
            // The real port rejects what one stack cannot hold.
            if request.quantity == 0 || request.quantity > 2_147_483_647 {
                return Err(ReservationError::Invalid);
            }
            if *self.lose_race_for.lock().unwrap() == Some(request.group.type_id.get()) {
                return Err(ReservationError::Insufficient { available: 0 });
            }
            // The check and the insert share one lock: atomic like the real port.
            let mut all = self.reservations.lock().unwrap();
            let eligible = self
                .stock
                .lock()
                .unwrap()
                .get(&request.group)
                .copied()
                .unwrap_or(0);
            let held: u64 = all
                .values()
                .filter(|(_, r)| r.group == request.group && r.state != ReservationState::Released)
                .map(|(_, r)| r.quantity)
                .sum();
            let available = eligible.saturating_sub(held);
            if available < request.quantity {
                return Err(ReservationError::Insufficient { available });
            }
            let id: ReservationId = uuid::Uuid::new_v4().simple().to_string().parse().unwrap();
            let reservation = Reservation {
                id,
                group: request.group,
                quantity: request.quantity,
                state: ReservationState::Active,
            };
            all.insert(key, (digest, reservation.clone()));
            if *self.commit_then_fail_for.lock().unwrap() == Some(request.group.type_id.get()) {
                return Err(ReservationError::Unavailable);
            }
            Ok(reservation)
        })
    }

    fn release<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(async move { self.finish(id, ReservationState::Released) })
    }

    fn consume<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(async move { self.finish(id, ReservationState::Consumed) })
    }
}

pub struct Rig {
    pub t: TestDb,
    pub inventory: Arc<FakeInventory>,
    pub clock: Arc<ManualClock>,
    pub service: Arc<IndustryService>,
}

pub const START: UnixMillis = UnixMillis(1_800_000_000_000);

pub async fn rig(stock: &[(u32, u64)], plans_enabled: bool) -> Rig {
    let t = test_db().await;
    let inventory = FakeInventory::with_stock(stock);
    let clock = Arc::new(ManualClock::new(START));
    let service = Arc::new(IndustryService::new(
        IndustryStore::new(t.db.clone()),
        inventory.clone(),
        clock.clone(),
        IndustrySettings { plans_enabled },
    ));
    Rig {
        t,
        inventory,
        clock,
        service,
    }
}

impl Rig {
    /// A second service over the same database and inventory, with another freeze setting.
    pub fn with_settings(&self, plans_enabled: bool) -> Arc<IndustryService> {
        Arc::new(IndustryService::new(
            IndustryStore::new(self.t.db.clone()),
            self.inventory.clone(),
            self.clock.clone(),
            IndustrySettings { plans_enabled },
        ))
    }
}
