//! The colonies console: labeled views, bounded pickup proposals and idempotent confirmations.
//! A forecast is only ever shown; nothing here writes stock or reservations.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Basis, Clock, CollectedMovement, CollectedMovements, ColoniesConsole, ColoniesOverview,
    ColonyError, ColonyView, EveCharacterId, ExpectedLine, ExpectedProduction, PickupState,
    PickupView, PinView, Quantity, TypeId, UnixMillis, WorkspaceId,
};

use crate::model::{Layout, Role, SchematicBook};
use crate::rules::{analyze, Analysis};
use crate::store::{int, storage, uint};
use crate::{ColoniesStore, StoredLayout};

/// A confirmation may not claim more than this many units: a typo guard, far above any colony.
const MAX_COLLECTED: u64 = 1_000_000_000_000;
const MAX_KEY_LEN: usize = 128;

pub struct ColoniesService {
    store: ColoniesStore,
    book: Arc<SchematicBook>,
    clock: Arc<dyn Clock>,
    enabled: bool,
    stale_after: Duration,
}

type PickupRow = (
    String,
    i64,
    i64,
    i64,
    i64,
    String,
    String,
    Option<i64>,
    i64,
    Option<i64>,
);

fn pickup_view(row: PickupRow) -> Result<PickupView, ColonyError> {
    let (id, character, planet, ty, amount, basis, state, collected, proposed_at, confirmed_at) =
        row;
    Ok(PickupView {
        pickup_id: id,
        character: EveCharacterId::from_db(character).map_err(storage)?,
        planet_id: uint(planet)?,
        type_id: TypeId::new(u32::try_from(ty).map_err(storage)?),
        proposed: Quantity {
            amount: Some(uint(amount)?),
            basis: if basis == "observed" {
                Basis::Observed
            } else {
                Basis::Assumed
            },
        },
        collected: collected.map(uint).transpose()?,
        state: if state == "confirmed" {
            PickupState::Confirmed
        } else {
            PickupState::Proposed
        },
        proposed_at: UnixMillis(proposed_at),
        confirmed_at: confirmed_at.map(UnixMillis),
    })
}

impl ColoniesService {
    #[must_use]
    pub fn new(
        store: ColoniesStore,
        book: Arc<SchematicBook>,
        clock: Arc<dyn Clock>,
        enabled: bool,
        stale_after: Duration,
    ) -> Self {
        Self {
            store,
            book,
            clock,
            enabled,
            stale_after,
        }
    }

    fn analysis(&self, layout: &Layout) -> Analysis {
        analyze(layout, &self.book, self.clock.now(), self.stale_after)
    }

    fn expected_lines(stored: &StoredLayout, analysis: &Analysis) -> Vec<ExpectedLine> {
        analysis
            .forecasts
            .iter()
            .map(|f| ExpectedLine {
                character: stored.layout.character,
                planet_id: stored.layout.planet_id,
                pin_id: f.pin_id,
                type_id: f.type_id,
                kind: f.kind,
                quantity: Quantity::assumed(f.amount),
                until: f.until,
                observed_at: stored.observed_at,
            })
            .collect()
    }

    fn colony_view(&self, stored: &StoredLayout) -> ColonyView {
        let analysis = self.analysis(&stored.layout);
        ColonyView {
            character: stored.layout.character,
            planet_id: stored.layout.planet_id,
            planet_type: stored.layout.planet_type.clone(),
            last_update: stored.layout.last_update,
            observed_at: stored.observed_at,
            pins: stored
                .layout
                .pins
                .iter()
                .map(|p| PinView {
                    pin_id: p.pin_id,
                    type_id: p.type_id,
                    expiry: match &p.role {
                        Role::Extractor(e) => e.expiry,
                        _ => None,
                    },
                    contents: p.contents.clone(),
                })
                .collect(),
            expected: Self::expected_lines(stored, &analysis),
            flags: analysis.flags,
        }
    }

    async fn pickups(&self, w: &WorkspaceId) -> Result<Vec<PickupView>, ColonyError> {
        let rows: Vec<PickupRow> = sqlx::query_as(
            "SELECT pickup_id, character_id, planet_id, type_id, proposed_amount, proposed_basis,
                    state, collected, proposed_at, confirmed_at
             FROM colonies_pickups WHERE workspace_id = $1 ORDER BY proposed_at, pickup_id",
        )
        .bind(w.as_str())
        .fetch_all(self.store.db().pool())
        .await
        .map_err(storage)?;
        rows.into_iter().map(pickup_view).collect()
    }

    fn guard(&self) -> Result<(), ColonyError> {
        if self.enabled {
            Ok(())
        } else {
            Err(ColonyError::Disabled)
        }
    }
}

impl ColoniesConsole for ColoniesService {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<ColoniesOverview, ColonyError>> {
        Box::pin(async move {
            self.guard()?;
            let layouts = self.store.layouts(w).await?;
            Ok(ColoniesOverview {
                colonies: layouts.iter().map(|l| self.colony_view(l)).collect(),
                pickups: self.pickups(w).await?,
            })
        })
    }

    fn propose_pickup<'a>(
        &'a self,
        w: &'a WorkspaceId,
        character: EveCharacterId,
        planet_id: u64,
        type_id: TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<PickupView, ColonyError>> {
        Box::pin(async move {
            self.guard()?;
            if quantity == 0 || quantity > MAX_COLLECTED {
                return Err(ColonyError::Invalid);
            }
            let layouts = self.store.layouts(w).await?;
            let stored = layouts
                .iter()
                .find(|l| l.layout.character == character && l.layout.planet_id == planet_id)
                .ok_or(ColonyError::NotFound)?;
            // What a pickup may hold: observed contents of storage pins plus the forecast, and
            // nothing else. Anything above the observed part is `Assumed`.
            let observed: u64 = stored
                .layout
                .pins
                .iter()
                .filter(|p| matches!(p.role, Role::Other))
                .flat_map(|p| p.contents.iter().flatten())
                .filter(|(t, _)| *t == type_id)
                .map(|(_, n)| *n)
                .fold(0, u64::saturating_add);
            let forecast: u64 = self
                .analysis(&stored.layout)
                .forecasts
                .iter()
                .filter(|f| f.type_id == type_id)
                .map(|f| f.amount)
                .fold(0, u64::saturating_add);
            if quantity > observed.saturating_add(forecast) {
                return Err(ColonyError::Invalid);
            }
            let basis = if quantity <= observed {
                "observed"
            } else {
                "assumed"
            };
            let id = uuid::Uuid::new_v4().simple().to_string();
            let row: PickupRow = sqlx::query_as(
                "INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id,
                     type_id, proposed_amount, proposed_basis, state, proposed_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, 'proposed', $8)
                 RETURNING pickup_id, character_id, planet_id, type_id, proposed_amount,
                     proposed_basis, state, collected, proposed_at, confirmed_at",
            )
            .bind(&id)
            .bind(w.as_str())
            .bind(character.to_db().map_err(storage)?)
            .bind(int(planet_id)?)
            .bind(i64::from(type_id.get()))
            .bind(int(quantity)?)
            .bind(basis)
            .bind(self.clock.now().as_i64())
            .fetch_one(self.store.db().pool())
            .await
            .map_err(storage)?;
            pickup_view(row)
        })
    }

    fn confirm_pickup<'a>(
        &'a self,
        w: &'a WorkspaceId,
        pickup_id: &'a str,
        collected: u64,
        key: &'a str,
    ) -> BoxFuture<'a, Result<PickupView, ColonyError>> {
        Box::pin(async move {
            self.guard()?;
            if key.is_empty() || key.len() > MAX_KEY_LEN || collected > MAX_COLLECTED {
                return Err(ColonyError::Invalid);
            }
            let pool = self.store.db().pool();
            // One conditional update decides: of any number of racing confirmations exactly one
            // moves the pickup out of `proposed`.
            let updated: Result<Option<PickupRow>, sqlx::Error> = sqlx::query_as(
                "UPDATE colonies_pickups
                 SET state = 'confirmed', collected = $3, confirm_key = $4, confirmed_at = $5
                 WHERE workspace_id = $1 AND pickup_id = $2 AND state = 'proposed'
                 RETURNING pickup_id, character_id, planet_id, type_id, proposed_amount,
                     proposed_basis, state, collected, proposed_at, confirmed_at",
            )
            .bind(w.as_str())
            .bind(pickup_id)
            .bind(int(collected)?)
            .bind(key)
            .bind(self.clock.now().as_i64())
            .fetch_optional(pool)
            .await;
            match updated {
                Ok(Some(row)) => return pickup_view(row),
                Ok(None) => {}
                // The key is already used for another pickup of this workspace.
                Err(sqlx::Error::Database(e)) if e.is_unique_violation() => {
                    return Err(ColonyError::Conflict);
                }
                Err(e) => return Err(storage(e)),
            }
            let existing: Option<PickupRow> = sqlx::query_as(
                "SELECT pickup_id, character_id, planet_id, type_id, proposed_amount,
                     proposed_basis, state, collected, proposed_at, confirmed_at
                 FROM colonies_pickups WHERE workspace_id = $1 AND pickup_id = $2",
            )
            .bind(w.as_str())
            .bind(pickup_id)
            .fetch_optional(pool)
            .await
            .map_err(storage)?;
            let Some(row) = existing else {
                return Err(ColonyError::NotFound);
            };
            let used_key: Option<String> = sqlx::query_scalar(
                "SELECT confirm_key FROM colonies_pickups
                 WHERE workspace_id = $1 AND pickup_id = $2",
            )
            .bind(w.as_str())
            .bind(pickup_id)
            .fetch_one(pool)
            .await
            .map_err(storage)?;
            let view = pickup_view(row)?;
            match (
                used_key.as_deref() == Some(key),
                view.collected == Some(collected),
            ) {
                (true, true) => Ok(view),
                (true, false) => Err(ColonyError::Conflict),
                (false, _) => Err(ColonyError::WrongState),
            }
        })
    }
}

impl ExpectedProduction for ColoniesService {
    fn expected<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<ExpectedLine>, ColonyError>> {
        Box::pin(async move {
            self.guard()?;
            let layouts = self.store.layouts(w).await?;
            Ok(layouts
                .iter()
                .flat_map(|l| Self::expected_lines(l, &self.analysis(&l.layout)))
                .collect())
        })
    }
}

impl CollectedMovements for ColoniesService {
    /// Confirmed pickups stay readable with the module switched off: they are the pilot's record.
    fn collected<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<CollectedMovement>, ColonyError>> {
        Box::pin(async move {
            Ok(self
                .pickups(w)
                .await?
                .into_iter()
                .filter(|p| p.state == PickupState::Confirmed)
                .filter_map(|p| {
                    Some(CollectedMovement {
                        pickup_id: p.pickup_id,
                        character: p.character,
                        planet_id: p.planet_id,
                        type_id: p.type_id,
                        quantity: p.collected?,
                        confirmed_at: p.confirmed_at?,
                    })
                })
                .collect())
        })
    }
}
