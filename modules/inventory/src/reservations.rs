//! Atomic reservations over the stock groups (`kernel::InventoryReservations`). The check and the
//! insert share one write transaction, so of concurrent requests for the last units only the
//! fitting ones succeed.

use std::collections::BTreeMap;
use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    Availability, Clock, EveCharacterId, GroupKey, InventoryReservations, Reservation,
    ReservationError, ReservationId, ReservationState, ReserveRequest, StockSource, TypeId,
    UnixMillis, WorkspaceId,
};
use platform_storage::{retry_transaction, StorageError};
use sqlx::{PgConnection, Row};

use crate::availability::{compute, GroupState};
use crate::store::{lock_workspace, read_tx, RETRIES};
use crate::{InventoryStore, MAX_QUANTITY};

const MAX_TEXT_CHARS: usize = 100;

fn storage(error: impl std::fmt::Display) -> ReservationError {
    // The text can name tables, never stock; the caller only learns "unavailable".
    tracing::warn!(%error, "inventory storage failure");
    ReservationError::Unavailable
}

fn text_ok(text: &str) -> bool {
    (1..=MAX_TEXT_CHARS).contains(&text.chars().count()) && text.chars().all(|c| !c.is_control())
}

/// The states of every group in the workspace (of one type when `only` is set) and the floors
/// by type id.
pub(crate) async fn load_states(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    only: Option<TypeId>,
) -> Result<(Vec<GroupState>, BTreeMap<u32, u64>), ReservationError> {
    let filter: Option<i64> = only.map(|t| i64::from(t.get()));
    let mut states: BTreeMap<GroupKey, GroupState> = BTreeMap::new();
    let type_of = |raw: i64| -> Result<TypeId, ReservationError> {
        Ok(TypeId::new(u32::try_from(raw).map_err(storage)?))
    };

    let stock = sqlx::query(
        "SELECT s.character_id, g.root_location_id, g.type_id, SUM(g.eligible)::BIGINT AS eligible,
                s.committed_at
         FROM inventory_snapshots s JOIN inventory_groups g ON g.snapshot_id = s.snapshot_id
         WHERE s.workspace_id = $1 AND s.is_current = 1 AND ($2::BIGINT IS NULL OR g.type_id = $2)
         GROUP BY s.character_id, g.root_location_id, g.type_id, s.committed_at",
    )
    .bind(w.as_str())
    .bind(filter)
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    for r in &stock {
        let character: i64 = r.try_get("character_id").map_err(storage)?;
        let location: i64 = r.try_get("root_location_id").map_err(storage)?;
        let eligible: i64 = r.try_get("eligible").map_err(storage)?;
        let key = GroupKey {
            source: StockSource::Character(EveCharacterId::from_db(character).map_err(storage)?),
            location_id: u64::try_from(location).map_err(storage)?,
            type_id: type_of(r.try_get("type_id").map_err(storage)?)?,
        };
        states.insert(
            key,
            GroupState {
                key,
                eligible: u64::try_from(eligible).map_err(storage)?,
                observed_at: UnixMillis(r.try_get("committed_at").map_err(storage)?),
                active_reserved: 0,
                consumed_pending: 0,
            },
        );
    }

    let manual = sqlx::query(
        "SELECT location_id, type_id, quantity, updated_at FROM inventory_manual_stock
         WHERE workspace_id = $1 AND ($2::BIGINT IS NULL OR type_id = $2)",
    )
    .bind(w.as_str())
    .bind(filter)
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    for r in &manual {
        let location: i64 = r.try_get("location_id").map_err(storage)?;
        let quantity: i64 = r.try_get("quantity").map_err(storage)?;
        let key = GroupKey {
            source: StockSource::Manual,
            location_id: u64::try_from(location).map_err(storage)?,
            type_id: type_of(r.try_get("type_id").map_err(storage)?)?,
        };
        states.insert(
            key,
            GroupState {
                key,
                eligible: u64::try_from(quantity).map_err(storage)?,
                observed_at: UnixMillis(r.try_get("updated_at").map_err(storage)?),
                active_reserved: 0,
                consumed_pending: 0,
            },
        );
    }

    // When each character's current snapshot was committed: the observation that decides whether
    // a group missing from it still has consumed units pending.
    let snapshot_rows = sqlx::query(
        "SELECT character_id, committed_at FROM inventory_snapshots
         WHERE workspace_id = $1 AND is_current = 1",
    )
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let mut snapshot_at: BTreeMap<i64, UnixMillis> = BTreeMap::new();
    for r in &snapshot_rows {
        snapshot_at.insert(
            r.try_get("character_id").map_err(storage)?,
            UnixMillis(r.try_get("committed_at").map_err(storage)?),
        );
    }

    let held = sqlx::query(
        "SELECT source_character_id, location_id, type_id, quantity, state, updated_at
         FROM inventory_reservations
         WHERE workspace_id = $1 AND ($2::BIGINT IS NULL OR type_id = $2)
           AND state IN ('active', 'consumed')",
    )
    .bind(w.as_str())
    .bind(filter)
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    for r in &held {
        let character: Option<i64> = r.try_get("source_character_id").map_err(storage)?;
        let location: i64 = r.try_get("location_id").map_err(storage)?;
        let quantity: i64 = r.try_get("quantity").map_err(storage)?;
        let state: String = r.try_get("state").map_err(storage)?;
        let at = UnixMillis(r.try_get("updated_at").map_err(storage)?);
        let key = GroupKey {
            source: match character {
                Some(c) => StockSource::Character(EveCharacterId::from_db(c).map_err(storage)?),
                None => StockSource::Manual,
            },
            location_id: u64::try_from(location).map_err(storage)?,
            type_id: type_of(r.try_get("type_id").map_err(storage)?)?,
        };
        let quantity = u64::try_from(quantity).map_err(storage)?;
        // A group the latest observation does not contain holds no stock, so nothing consumed
        // from it can still be counted: it is observed as of its source's latest snapshot, and
        // not at all (never pending) when the source has none.
        let absent_observed = character
            .and_then(|c| snapshot_at.get(&c).copied())
            .unwrap_or(UnixMillis(i64::MAX));
        let group = states.entry(key).or_insert(GroupState {
            key,
            eligible: 0,
            observed_at: absent_observed,
            active_reserved: 0,
            consumed_pending: 0,
        });
        if state == "active" {
            group.active_reserved = group.active_reserved.saturating_add(quantity);
        } else if at >= group.observed_at {
            group.consumed_pending = group.consumed_pending.saturating_add(quantity);
        }
    }

    let floor_rows = sqlx::query(
        "SELECT type_id, quantity FROM inventory_floors
         WHERE workspace_id = $1 AND ($2::BIGINT IS NULL OR type_id = $2)",
    )
    .bind(w.as_str())
    .bind(filter)
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let mut floors = BTreeMap::new();
    for r in &floor_rows {
        let type_id: i64 = r.try_get("type_id").map_err(storage)?;
        let quantity: i64 = r.try_get("quantity").map_err(storage)?;
        floors.insert(
            u32::try_from(type_id).map_err(storage)?,
            u64::try_from(quantity).map_err(storage)?,
        );
    }
    Ok((states.into_values().collect(), floors))
}

/// The availability of every group in the workspace, computed type by type.
pub(crate) async fn availability_all(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<Vec<(GroupKey, Availability)>, ReservationError> {
    let (states, floors) = load_states(conn, w, None).await?;
    let mut by_type: BTreeMap<u32, Vec<GroupState>> = BTreeMap::new();
    for state in states {
        by_type
            .entry(state.key.type_id.get())
            .or_default()
            .push(state);
    }
    let mut all = Vec::new();
    for (type_id, group) in by_type {
        all.extend(compute(group, floors.get(&type_id).copied().unwrap_or(0)));
    }
    Ok(all)
}

async fn availability_in(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    group: GroupKey,
) -> Result<Availability, ReservationError> {
    let (states, floors) = load_states(conn, w, Some(group.type_id)).await?;
    let floor = floors.get(&group.type_id.get()).copied().unwrap_or(0);
    Ok(compute(states, floor)
        .into_iter()
        .find(|(key, _)| *key == group)
        .map_or(
            Availability {
                eligible: 0,
                reserved: 0,
                floor: 0,
                available: 0,
                deficit: 0,
            },
            |(_, a)| a,
        ))
}

fn digest(request: &ReserveRequest) -> String {
    let source = match request.group.source {
        StockSource::Character(c) => c.get().to_string(),
        StockSource::Manual => "manual".to_owned(),
    };
    format!(
        "{}|{source}|{}|{}|{}",
        request.owner_ref,
        request.group.location_id,
        request.group.type_id.get(),
        request.quantity
    )
}

fn state_str(state: ReservationState) -> &'static str {
    match state {
        ReservationState::Active => "active",
        ReservationState::Released => "released",
        ReservationState::Consumed => "consumed",
    }
}

fn state_parse(text: &str) -> Result<ReservationState, ReservationError> {
    match text {
        "active" => Ok(ReservationState::Active),
        "released" => Ok(ReservationState::Released),
        "consumed" => Ok(ReservationState::Consumed),
        _ => Err(ReservationError::Unavailable),
    }
}

fn reservation_from_row(r: &sqlx::postgres::PgRow) -> Result<Reservation, ReservationError> {
    let character: Option<i64> = r.try_get("source_character_id").map_err(storage)?;
    let location: i64 = r.try_get("location_id").map_err(storage)?;
    let type_id: i64 = r.try_get("type_id").map_err(storage)?;
    let quantity: i64 = r.try_get("quantity").map_err(storage)?;
    let id: String = r.try_get("reservation_id").map_err(storage)?;
    let state: String = r.try_get("state").map_err(storage)?;
    Ok(Reservation {
        id: id.parse().map_err(storage)?,
        group: GroupKey {
            source: match character {
                Some(c) => StockSource::Character(EveCharacterId::from_db(c).map_err(storage)?),
                None => StockSource::Manual,
            },
            location_id: u64::try_from(location).map_err(storage)?,
            type_id: TypeId::new(u32::try_from(type_id).map_err(storage)?),
        },
        quantity: u64::try_from(quantity).map_err(storage)?,
        state: state_parse(&state)?,
    })
}

/// The reservation port over SQLite. `reservations_enabled = false` refuses new reservations and
/// keeps everything else working.
pub struct ReservationService {
    store: InventoryStore,
    clock: Arc<dyn Clock>,
    reservations_enabled: bool,
}

impl ReservationService {
    #[must_use]
    pub fn new(store: InventoryStore, clock: Arc<dyn Clock>, reservations_enabled: bool) -> Self {
        Self {
            store,
            clock,
            reservations_enabled,
        }
    }

    async fn reserve_inner(
        &self,
        w: &WorkspaceId,
        request: ReserveRequest,
    ) -> Result<Reservation, ReservationError> {
        let valid = (1..=MAX_QUANTITY).contains(&request.quantity)
            && text_ok(&request.idempotency_key)
            && text_ok(&request.owner_ref);
        if !valid {
            return Err(ReservationError::Invalid);
        }
        let now = self.clock.now();
        let id = uuid::Uuid::new_v4().simple().to_string();
        let character = match request.group.source {
            StockSource::Character(c) => Some(c.to_db().map_err(storage)?),
            StockSource::Manual => None,
        };
        let location = i64::try_from(request.group.location_id).map_err(storage)?;
        let quantity = i64::try_from(request.quantity).map_err(storage)?;
        let request_digest = digest(&request);
        // Domain outcomes travel in the inner `Result`; only database failures are `Err`, so a
        // deadlock or lock timeout runs the whole transaction again and nothing else does.
        let outcome = retry_transaction(self.store.db(), RETRIES, || async {
            let mut tx = self.store.db().begin().await?;
            // Lock the workspace before reading any stock: of two requests for the last units,
            // the second waits here, then reads the stock with the first one's reservation in it.
            // The lock exists whether or not any reservation does, so it also covers the first
            // reservation of a group, which a row lock on reservations could not.
            if !lock_workspace(&mut tx, w.as_str()).await? {
                // The workspace and its stock are gone: nothing is available.
                return Ok(Err(ReservationError::Insufficient { available: 0 }));
            }
            let existing = sqlx::query(
                "SELECT reservation_id, source_character_id, location_id, type_id, quantity,
                        state, request_digest
                 FROM inventory_reservations WHERE workspace_id = $1 AND idempotency_key = $2",
            )
            .bind(w.as_str())
            .bind(&request.idempotency_key)
            .fetch_optional(&mut *tx)
            .await?;
            if let Some(row) = existing {
                let stored: String = row.try_get("request_digest")?;
                return Ok(if stored == request_digest {
                    reservation_from_row(&row)
                } else {
                    Err(ReservationError::Conflict)
                });
            }
            if !self.reservations_enabled {
                return Ok(Err(ReservationError::Disabled));
            }
            let availability = match availability_in(&mut tx, w, request.group).await {
                Ok(a) => a,
                Err(e) => return Ok(Err(e)),
            };
            if availability.available < request.quantity {
                return Ok(Err(ReservationError::Insufficient {
                    available: availability.available,
                }));
            }
            sqlx::query(
                "INSERT INTO inventory_reservations
                     (reservation_id, workspace_id, idempotency_key, request_digest, owner_ref,
                      source_character_id, location_id, type_id, quantity, state, created_at,
                      updated_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'active', $10, $10)",
            )
            .bind(&id)
            .bind(w.as_str())
            .bind(&request.idempotency_key)
            .bind(&request_digest)
            .bind(&request.owner_ref)
            .bind(character)
            .bind(location)
            .bind(i64::from(request.group.type_id.get()))
            .bind(quantity)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(Reservation {
                id: id
                    .parse()
                    .map_err(|_| StorageError::Query("reservation id".into()))?,
                group: request.group,
                quantity: request.quantity,
                state: ReservationState::Active,
            }))
        })
        .await
        .map_err(storage)?;
        outcome
    }

    /// Moves an active reservation to `target`. A reservation already in `target` is fine; one in
    /// the other final state is `WrongState`.
    async fn finish(
        &self,
        w: &WorkspaceId,
        id: &ReservationId,
        target: ReservationState,
    ) -> Result<(), ReservationError> {
        let now = self.clock.now();
        let done = sqlx::query(
            "UPDATE inventory_reservations SET state = $1, updated_at = $2
             WHERE reservation_id = $3 AND workspace_id = $4 AND state = 'active'",
        )
        .bind(state_str(target))
        .bind(now.as_i64())
        .bind(id.as_str())
        .bind(w.as_str())
        .execute(self.store.pool())
        .await
        .map_err(storage)?;
        if done.rows_affected() == 1 {
            return Ok(());
        }
        let current: Option<String> = sqlx::query_scalar(
            "SELECT state FROM inventory_reservations WHERE reservation_id = $1 AND workspace_id = $2",
        )
        .bind(id.as_str())
        .bind(w.as_str())
        .fetch_optional(self.store.pool())
        .await
        .map_err(storage)?;
        match current {
            None => Err(ReservationError::NotFound),
            Some(state) if state_parse(&state)? == target => Ok(()),
            Some(_) => Err(ReservationError::WrongState),
        }
    }
}

impl InventoryReservations for ReservationService {
    fn available<'a>(
        &'a self,
        w: &'a WorkspaceId,
        group: GroupKey,
    ) -> BoxFuture<'a, Result<Availability, ReservationError>> {
        Box::pin(async move {
            // One read transaction: the stock, holds and floors come from one database state.
            let mut tx = read_tx(self.store.db()).await.map_err(storage)?;
            availability_in(&mut tx, w, group).await
        })
    }

    fn reserve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: ReserveRequest,
    ) -> BoxFuture<'a, Result<Reservation, ReservationError>> {
        Box::pin(self.reserve_inner(w, request))
    }

    fn release<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(self.finish(w, id, ReservationState::Released))
    }

    fn consume<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(self.finish(w, id, ReservationState::Consumed))
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use kernel::{
        EveCharacterId, GroupKey, InventoryReservations, ManualClock, ReservationError,
        ReservationState, ReserveRequest, StockSource, TypeId, UnixMillis,
    };

    use super::*;
    use crate::testkit::{character, group, test_db, ws, JITA, OTHER_WS, WS};
    use crate::{InventoryStore, SnapshotCommit};

    struct Rig {
        _t: crate::testkit::TestDb,
        store: InventoryStore,
        clock: Arc<ManualClock>,
        svc: Arc<ReservationService>,
    }

    fn key(c: u64) -> GroupKey {
        GroupKey {
            source: StockSource::Character(EveCharacterId::new(c)),
            location_id: JITA,
            type_id: TypeId::new(34),
        }
    }

    fn req(k: &str, group: GroupKey, qty: u64) -> ReserveRequest {
        ReserveRequest {
            idempotency_key: k.to_owned(),
            owner_ref: "trip-1".to_owned(),
            group,
            quantity: qty,
        }
    }

    async fn rig(eligible: u64) -> Rig {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
        if eligible > 0 {
            sync(&store, eligible, 5_000).await;
        }
        let svc = Arc::new(ReservationService::new(store.clone(), clock.clone(), true));
        Rig {
            _t: t,
            store,
            clock,
            svc,
        }
    }

    async fn sync(store: &InventoryStore, eligible: u64, at: i64) {
        store
            .commit_snapshot(&SnapshotCommit {
                workspace: ws(WS),
                character: character(),
                observed_at: None,
                now: UnixMillis(at),
                skipped_invalid: 0,
                groups: vec![group(JITA, 34, eligible)],
            })
            .await
            .unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn reserving_reduces_available() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 30)).await.unwrap();
        assert_eq!((res.quantity, res.state), (30, ReservationState::Active));
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.eligible, a.reserved, a.available), (100, 30, 70));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn reserve_more_than_available_is_insufficient() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        r.svc.reserve(&ws(WS), req("a", k, 90)).await.unwrap();
        assert_eq!(
            r.svc.reserve(&ws(WS), req("b", k, 11)).await.unwrap_err(),
            ReservationError::Insufficient { available: 10 }
        );
        assert!(r.svc.reserve(&ws(WS), req("c", k, 10)).await.is_ok());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn floor_protects_stock_from_new_reservations() {
        let r = rig(100).await;
        r.store
            .set_floor(&ws(WS), TypeId::new(34), 80, UnixMillis(1))
            .await
            .unwrap();
        let k = key(crate::testkit::CHARACTER);
        assert_eq!(
            r.svc.reserve(&ws(WS), req("a", k, 21)).await.unwrap_err(),
            ReservationError::Insufficient { available: 20 }
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unknown_group_has_nothing_available() {
        let r = rig(0).await;
        let k = key(crate::testkit::CHARACTER);
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.eligible, a.available), (0, 0));
        assert_eq!(
            r.svc.reserve(&ws(WS), req("a", k, 1)).await.unwrap_err(),
            ReservationError::Insufficient { available: 0 }
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn other_workspaces_stock_is_not_reservable() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        assert_eq!(
            r.svc
                .reserve(&ws(OTHER_WS), req("a", k, 1))
                .await
                .unwrap_err(),
            ReservationError::Insufficient { available: 0 }
        );
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    async fn two_reservations_race_for_the_last_stack() {
        let r = rig(10).await;
        let k = key(crate::testkit::CHARACTER);
        let mut handles = Vec::new();
        for i in 0..8 {
            let svc = r.svc.clone();
            handles.push(tokio::spawn(async move {
                svc.reserve(&ws(WS), req(&format!("race-{i}"), k, 10)).await
            }));
        }
        let mut won = 0;
        for h in handles {
            match h.await.unwrap() {
                Ok(_) => won += 1,
                Err(e) => assert_eq!(e, ReservationError::Insufficient { available: 0 }),
            }
        }
        assert_eq!(won, 1);
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.reserved, a.available), (10, 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn idempotent_replay_returns_the_same_reservation() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let first = r.svc.reserve(&ws(WS), req("same", k, 30)).await.unwrap();
        let again = r.svc.reserve(&ws(WS), req("same", k, 30)).await.unwrap();
        assert_eq!(first, again);
        assert_eq!(r.svc.available(&ws(WS), k).await.unwrap().reserved, 30);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn replay_with_a_different_body_conflicts() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        r.svc.reserve(&ws(WS), req("same", k, 30)).await.unwrap();
        assert_eq!(
            r.svc
                .reserve(&ws(WS), req("same", k, 31))
                .await
                .unwrap_err(),
            ReservationError::Conflict
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_same_key_in_another_workspace_is_independent() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        r.svc.reserve(&ws(WS), req("same", k, 30)).await.unwrap();
        // No stock there, so it is refused for stock, not for the key.
        assert_eq!(
            r.svc
                .reserve(&ws(OTHER_WS), req("same", k, 30))
                .await
                .unwrap_err(),
            ReservationError::Insufficient { available: 0 }
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn release_frees_units_and_is_idempotent() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 30)).await.unwrap();
        r.svc.release(&ws(WS), &res.id).await.unwrap();
        r.svc.release(&ws(WS), &res.id).await.unwrap();
        assert_eq!(r.svc.available(&ws(WS), k).await.unwrap().available, 100);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn consume_after_release_and_release_after_consume_are_wrong_state() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let a = r.svc.reserve(&ws(WS), req("a", k, 10)).await.unwrap();
        let b = r.svc.reserve(&ws(WS), req("b", k, 10)).await.unwrap();
        r.svc.release(&ws(WS), &a.id).await.unwrap();
        assert_eq!(
            r.svc.consume(&ws(WS), &a.id).await.unwrap_err(),
            ReservationError::WrongState
        );
        r.svc.consume(&ws(WS), &b.id).await.unwrap();
        r.svc.consume(&ws(WS), &b.id).await.unwrap();
        assert_eq!(
            r.svc.release(&ws(WS), &b.id).await.unwrap_err(),
            ReservationError::WrongState
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn another_workspace_cannot_touch_a_reservation() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 10)).await.unwrap();
        assert_eq!(
            r.svc.release(&ws(OTHER_WS), &res.id).await.unwrap_err(),
            ReservationError::NotFound
        );
        assert_eq!(
            r.svc.consume(&ws(OTHER_WS), &res.id).await.unwrap_err(),
            ReservationError::NotFound
        );
        assert_eq!(r.svc.available(&ws(WS), k).await.unwrap().reserved, 10);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn consumed_units_stay_deducted_until_the_next_observation() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 60)).await.unwrap();
        r.clock.set(UnixMillis(20_000));
        r.svc.consume(&ws(WS), &res.id).await.unwrap();
        // The snapshot from before the consume still shows the 60 units.
        assert_eq!(r.svc.available(&ws(WS), k).await.unwrap().available, 40);
        // The next observation already lacks them: no second deduction.
        sync(&r.store, 40, 30_000).await;
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.reserved, a.available, a.deficit), (0, 40, 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn consume_in_the_same_millisecond_as_the_observation_stays_deducted() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 60)).await.unwrap();
        // A snapshot and the consume share one millisecond: no newer observation exists yet.
        sync(&r.store, 100, 20_000).await;
        r.clock.set(UnixMillis(20_000));
        r.svc.consume(&ws(WS), &res.id).await.unwrap();
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.reserved, a.available), (60, 40));
        // The next observation, a millisecond later, is newer.
        sync(&r.store, 40, 20_001).await;
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.reserved, a.available, a.deficit), (0, 40, 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_stock_consumed_in_the_same_millisecond_as_its_update_stays_deducted() {
        let r = rig(0).await;
        let w = ws(WS);
        r.store
            .add_manual(&w, "me", JITA, TypeId::new(34), 10, UnixMillis(10_000))
            .await
            .unwrap();
        let k = GroupKey {
            source: StockSource::Manual,
            location_id: JITA,
            type_id: TypeId::new(34),
        };
        let res = r.svc.reserve(&w, req("m", k, 4)).await.unwrap();
        r.svc.consume(&w, &res.id).await.unwrap();
        let a = r.svc.available(&w, k).await.unwrap();
        assert_eq!((a.reserved, a.available), (4, 6));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_consumed_group_missing_from_a_newer_snapshot_leaves_no_shortfall() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 100)).await.unwrap();
        r.clock.set(UnixMillis(20_000));
        r.svc.consume(&ws(WS), &res.id).await.unwrap();
        // The newer snapshot no longer holds any of this type at all.
        r.store
            .commit_snapshot(&SnapshotCommit {
                workspace: ws(WS),
                character: character(),
                observed_at: None,
                now: UnixMillis(30_000),
                skipped_invalid: 0,
                groups: vec![group(JITA, 35, 5)],
            })
            .await
            .unwrap();
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!(
            (a.eligible, a.reserved, a.available, a.deficit),
            (0, 0, 0, 0)
        );
        let all = crate::reservations::availability_all(
            &mut r.store.pool().acquire().await.unwrap(),
            &ws(WS),
        )
        .await
        .unwrap();
        assert!(all.iter().all(|(_, a)| a.deficit == 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_reservation_cannot_be_made_for_a_deleted_workspace() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        crate::testkit::delete_workspace_row(&r._t.db, WS).await;
        // The workspace is gone and its stock with it.
        assert_eq!(
            r.svc.reserve(&ws(WS), req("late", k, 1)).await.unwrap_err(),
            ReservationError::Insufficient { available: 0 }
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn resync_without_reserved_goods_surfaces_a_deficit_not_a_double_deduction() {
        let r = rig(10).await;
        let k = key(crate::testkit::CHARACTER);
        r.svc.reserve(&ws(WS), req("a", k, 6)).await.unwrap();
        // The goods left the hangar outside Companion.
        sync(&r.store, 4, 30_000).await;
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!(
            (a.eligible, a.reserved, a.available, a.deficit),
            (4, 6, 0, 2)
        );
        // A later observation with enough stock fills the reservation again.
        sync(&r.store, 20, 40_000).await;
        let a = r.svc.available(&ws(WS), k).await.unwrap();
        assert_eq!((a.available, a.deficit), (14, 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_stock_is_reservable_as_its_own_source() {
        let r = rig(0).await;
        r.store
            .add_manual(&ws(WS), "web", JITA, TypeId::new(34), 25, UnixMillis(1))
            .await
            .unwrap();
        let k = GroupKey {
            source: StockSource::Manual,
            location_id: JITA,
            type_id: TypeId::new(34),
        };
        r.svc.reserve(&ws(WS), req("m", k, 20)).await.unwrap();
        assert_eq!(r.svc.available(&ws(WS), k).await.unwrap().available, 5);
        // A character's group at the same place is a different group.
        let c = key(crate::testkit::CHARACTER);
        assert_eq!(r.svc.available(&ws(WS), c).await.unwrap().eligible, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disabled_refuses_new_reservations_but_keeps_existing_ones() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        let res = r.svc.reserve(&ws(WS), req("a", k, 30)).await.unwrap();
        let off = ReservationService::new(r.store.clone(), r.clock.clone(), false);
        assert_eq!(
            off.reserve(&ws(WS), req("b", k, 1)).await.unwrap_err(),
            ReservationError::Disabled
        );
        // The existing one still counts, replays and can be released.
        assert_eq!(off.available(&ws(WS), k).await.unwrap().reserved, 30);
        assert_eq!(off.reserve(&ws(WS), req("a", k, 30)).await.unwrap(), res);
        off.release(&ws(WS), &res.id).await.unwrap();
        assert_eq!(off.available(&ws(WS), k).await.unwrap().available, 100);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn invalid_requests_are_conflicts_of_nothing() {
        let r = rig(100).await;
        let k = key(crate::testkit::CHARACTER);
        for bad in [req("a", k, 0), req("", k, 1), req(&"k".repeat(101), k, 1)] {
            assert_eq!(
                r.svc.reserve(&ws(WS), bad).await.unwrap_err(),
                ReservationError::Invalid
            );
        }
        assert_eq!(r.svc.available(&ws(WS), k).await.unwrap().reserved, 0);
    }
}
