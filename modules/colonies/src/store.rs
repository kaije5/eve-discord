//! PostgreSQL persistence for colonies. Every query filters on the workspace. Quantities and ids
//! use checked conversions. Nothing here logs planets, pins, types or quantities.

use std::collections::BTreeMap;

use kernel::{ColonyError, EveCharacterId, TypeId, UnixMillis, WorkspaceId};
use platform_storage::{retry_transaction, Database, StorageError};
use sqlx::PgConnection;

use crate::model::{Extractor, Layout, Pin, Role, Route};
use crate::rules::REMINDER_LEADS;

pub(crate) fn storage(error: impl std::fmt::Display) -> ColonyError {
    // The text can name tables, never planets or goods; the caller only learns "unavailable".
    tracing::warn!(%error, "colonies storage failure");
    ColonyError::Unavailable
}

pub(crate) fn int(value: u64) -> Result<i64, ColonyError> {
    i64::try_from(value).map_err(storage)
}

pub(crate) fn uint(value: i64) -> Result<u64, ColonyError> {
    u64::try_from(value).map_err(storage)
}

fn opt_u64(value: Option<i64>) -> Result<Option<u64>, ColonyError> {
    value.map(uint).transpose()
}

fn type_id(value: i64) -> Result<TypeId, ColonyError> {
    Ok(TypeId::new(u32::try_from(value).map_err(storage)?))
}

/// Values of a pickup about to be recorded.
pub(crate) struct NewPickup<'a> {
    pub id: &'a str,
    pub type_id: i64,
    pub quantity: i64,
    pub now: i64,
}

/// A pickup row as the service reads it.
pub(crate) type PickupRow = (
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

/// A stored layout and when ESI was read for it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredLayout {
    pub layout: Layout,
    pub observed_at: UnixMillis,
}

#[derive(Clone)]
pub struct ColoniesStore {
    db: Database,
}

impl ColoniesStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    #[must_use]
    pub fn db(&self) -> &Database {
        &self.db
    }

    /// Replaces every colony of `character` with `layouts` (one complete read, possibly none) and
    /// reconciles the reminders in the same transaction: a pending reminder whose extractor no
    /// longer has that expiry is closed unsent, a missing one is created, an existing one is left
    /// alone. Repeating the call with the same layouts changes nothing but `observed_at`.
    pub async fn commit_layouts(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        layouts: &[Layout],
        observed_at: UnixMillis,
        now: UnixMillis,
    ) -> Result<(), ColonyError> {
        let c = character.to_db().map_err(storage)?;
        let found = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            let owner: Option<i64> = sqlx::query_scalar(
                "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1
                 FOR NO KEY UPDATE",
            )
            .bind(w.as_str())
            .fetch_optional(&mut *tx)
            .await?;
            if owner.is_none() {
                return Ok(false);
            }
            sqlx::query(
                "DELETE FROM colonies_layouts WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            for layout in layouts {
                insert_layout(&mut tx, w, c, layout, observed_at)
                    .await
                    .map_err(|e| match e {
                        InsertError::Db(e) => StorageError::from(e),
                        InsertError::Value => {
                            StorageError::Query("layout value out of range".into())
                        }
                    })?;
            }
            sqlx::query(
                "INSERT INTO colonies_observations (workspace_id, character_id, observed_at)
                 VALUES ($1, $2, $3)
                 ON CONFLICT (workspace_id, character_id) DO UPDATE SET observed_at = $3",
            )
            .bind(w.as_str())
            .bind(c)
            .bind(observed_at.as_i64())
            .execute(&mut *tx)
            .await?;
            reconcile_reminders(&mut tx, w, c, now).await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(true)
        })
        .await
        .map_err(storage)?;
        if found {
            Ok(())
        } else {
            Err(ColonyError::NotFound)
        }
    }

    /// Every stored colony of the workspace, with its pins, contents and routes. All four tables
    /// are read in one repeatable-read snapshot, so a sync that replaces a colony meanwhile is
    /// seen whole or not at all.
    pub async fn layouts(&self, w: &WorkspaceId) -> Result<Vec<StoredLayout>, ColonyError> {
        let mut tx = self.db.begin().await.map_err(storage)?;
        sqlx::query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
            .execute(&mut *tx)
            .await
            .map_err(storage)?;
        let layouts = read_layouts(&mut tx, w).await?;
        tx.commit().await.map_err(storage)?;
        Ok(layouts)
    }

    /// Records a proposed pickup for a colony of `character`, or `NotFound` when that colony is
    /// not stored. The workspace row is locked first, as in `commit_layouts` and
    /// `purge_character`, so the check and the insert cannot interleave with a character removal
    /// or a sync. `decide` sees the stable layout and returns `(basis, amount)` or an error.
    pub(crate) async fn insert_pickup<F>(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        planet_id: u64,
        pickup: NewPickup<'_>,
        decide: F,
    ) -> Result<PickupRow, ColonyError>
    where
        F: Fn(&StoredLayout) -> Result<&'static str, ColonyError>,
    {
        let c = character.to_db().map_err(storage)?;
        let planet = int(planet_id)?;
        let outcome = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(ColonyError::NotFound));
            }
            let layouts = match read_layouts(&mut tx, w).await {
                Ok(layouts) => layouts,
                Err(e) => return Ok(Err(e)),
            };
            let Some(stored) = layouts
                .iter()
                .find(|l| l.layout.character == character && l.layout.planet_id == planet_id)
            else {
                return Ok(Err(ColonyError::NotFound));
            };
            let basis = match decide(stored) {
                Ok(basis) => basis,
                Err(e) => return Ok(Err(e)),
            };
            let row: PickupRow = sqlx::query_as(
                "INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id,
                     type_id, proposed_amount, proposed_basis, state, proposed_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, 'proposed', $8)
                 RETURNING pickup_id, character_id, planet_id, type_id, proposed_amount,
                     proposed_basis, state, collected, proposed_at, confirmed_at",
            )
            .bind(pickup.id)
            .bind(w.as_str())
            .bind(c)
            .bind(planet)
            .bind(pickup.type_id)
            .bind(pickup.quantity)
            .bind(basis)
            .bind(pickup.now)
            .fetch_one(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(row))
        })
        .await
        .map_err(storage)?;
        outcome
    }
    /// Removes a character's layouts, observation and reminders. Confirmed pickups stay: they are
    /// the pilot's own record and cannot be derived again. Unconfirmed proposals stay too.
    pub async fn purge_character(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<(), ColonyError> {
        self.purge(w, character, false).await
    }

    /// Removes everything of a removed character, pickups included, under the same workspace lock
    /// that `insert_pickup` takes: a proposal is either recorded before the removal and removed
    /// with it, or finds no colony and is refused.
    pub async fn purge_removed_character(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<(), ColonyError> {
        self.purge(w, character, true).await
    }

    async fn purge(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        with_pickups: bool,
    ) -> Result<(), ColonyError> {
        let c = character.to_db().map_err(storage)?;
        retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(());
            }
            if with_pickups {
                sqlx::query(
                    "DELETE FROM colonies_pickups WHERE workspace_id = $1 AND character_id = $2",
                )
                .bind(w.as_str())
                .bind(c)
                .execute(&mut *tx)
                .await?;
            }
            sqlx::query(
                "DELETE FROM colonies_layouts WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "DELETE FROM colonies_observations WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "DELETE FROM colonies_reminders WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(())
        })
        .await
        .map_err(storage)
    }
}

type LayoutKey = (i64, i64);

async fn lock_workspace(tx: &mut PgConnection, w: &WorkspaceId) -> Result<bool, sqlx::Error> {
    let owner: Option<i64> = sqlx::query_scalar(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(w.as_str())
    .fetch_optional(&mut *tx)
    .await?;
    Ok(owner.is_some())
}

async fn read_layouts(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<Vec<StoredLayout>, ColonyError> {
    let heads: Vec<(i64, i64, String, i64, i64, i64, i64)> = sqlx::query_as(
        "SELECT character_id, planet_id, planet_type, solar_system_id, upgrade_level,
                last_update, observed_at
         FROM colonies_layouts WHERE workspace_id = $1 ORDER BY character_id, planet_id",
    )
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let pins: Vec<PinRow> = sqlx::query_as(
        "SELECT character_id, planet_id, pin_id, type_id, role, schematic_id, product_type_id,
                cycle_secs, qty_per_cycle, heads, install_at, expiry_at, contents_observed
         FROM colonies_pins WHERE workspace_id = $1 ORDER BY pin_id",
    )
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let contents: Vec<(i64, i64, i64, i64, i64)> = sqlx::query_as(
        "SELECT character_id, planet_id, pin_id, type_id, amount
         FROM colonies_pin_contents WHERE workspace_id = $1 ORDER BY type_id",
    )
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let routes: Vec<(i64, i64, i64, i64, i64, i64, i64)> = sqlx::query_as(
        "SELECT character_id, planet_id, route_id, source_pin, destination_pin, content_type,
                quantity
         FROM colonies_routes WHERE workspace_id = $1 ORDER BY route_id",
    )
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;

    let mut by_pin: BTreeMap<(i64, i64, i64), Vec<(TypeId, u64)>> = BTreeMap::new();
    for (c, p, pin, ty, amount) in contents {
        by_pin
            .entry((c, p, pin))
            .or_default()
            .push((type_id(ty)?, uint(amount)?));
    }
    let mut out: BTreeMap<LayoutKey, StoredLayout> = BTreeMap::new();
    for (c, p, planet_type, system, level, last_update, observed) in heads {
        out.insert(
            (c, p),
            StoredLayout {
                layout: Layout {
                    character: EveCharacterId::from_db(c).map_err(storage)?,
                    planet_id: uint(p)?,
                    planet_type,
                    solar_system_id: uint(system)?,
                    upgrade_level: u8::try_from(level).map_err(storage)?,
                    last_update: UnixMillis(last_update),
                    pins: Vec::new(),
                    routes: Vec::new(),
                },
                observed_at: UnixMillis(observed),
            },
        );
    }
    for row in pins {
        let key = (row.0, row.1);
        let contents = if row.12 == 1 {
            Some(by_pin.remove(&(row.0, row.1, row.2)).unwrap_or_default())
        } else {
            None
        };
        if let Some(stored) = out.get_mut(&key) {
            stored.layout.pins.push(pin_from(&row, contents)?);
        }
    }
    for (c, p, route_id, source, destination, content, quantity) in routes {
        if let Some(stored) = out.get_mut(&(c, p)) {
            stored.layout.routes.push(Route {
                route_id: uint(route_id)?,
                source: uint(source)?,
                destination: uint(destination)?,
                content_type: type_id(content)?,
                quantity: uint(quantity)?,
            });
        }
    }
    Ok(out.into_values().collect())
}

type PinRow = (
    i64,
    i64,
    i64,
    i64,
    String,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    i64,
);

fn pin_from(row: &PinRow, contents: Option<Vec<(TypeId, u64)>>) -> Result<Pin, ColonyError> {
    let role = match row.4.as_str() {
        "extractor" => Role::Extractor(Extractor {
            product: row.6.map(type_id).transpose()?,
            cycle_secs: opt_u64(row.7)?.unwrap_or(0),
            qty_per_cycle: opt_u64(row.8)?.unwrap_or(0),
            heads: u32::try_from(row.9.unwrap_or(0)).map_err(storage)?,
            install: row.10.map(UnixMillis),
            expiry: row.11.map(UnixMillis),
        }),
        "factory" => Role::Factory {
            schematic_id: row
                .5
                .map(|v| u32::try_from(v).map_err(storage))
                .transpose()?,
        },
        _ => Role::Other,
    };
    Ok(Pin {
        pin_id: uint(row.2)?,
        type_id: type_id(row.3)?,
        role,
        contents,
    })
}

async fn insert_layout(
    tx: &mut PgConnection,
    w: &WorkspaceId,
    c: i64,
    layout: &Layout,
    observed_at: UnixMillis,
) -> Result<(), InsertError> {
    let planet = int(layout.planet_id)?;
    sqlx::query(
        "INSERT INTO colonies_layouts (workspace_id, character_id, planet_id, planet_type,
             solar_system_id, upgrade_level, last_update, observed_at)
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
    )
    .bind(w.as_str())
    .bind(c)
    .bind(planet)
    .bind(&layout.planet_type)
    .bind(int(layout.solar_system_id)?)
    .bind(i64::from(layout.upgrade_level))
    .bind(layout.last_update.as_i64())
    .bind(observed_at.as_i64())
    .execute(&mut *tx)
    .await?;
    for pin in &layout.pins {
        let (role, schematic, product, cycle, qty, heads, install, expiry) = match &pin.role {
            Role::Extractor(e) => (
                "extractor",
                None,
                e.product.map(|t| i64::from(t.get())),
                Some(int(e.cycle_secs)?),
                Some(int(e.qty_per_cycle)?),
                Some(i64::from(e.heads)),
                e.install.map(UnixMillis::as_i64),
                e.expiry.map(UnixMillis::as_i64),
            ),
            Role::Factory { schematic_id } => (
                "factory",
                schematic_id.map(i64::from),
                None,
                None,
                None,
                None,
                None,
                None,
            ),
            Role::Other => ("other", None, None, None, None, None, None, None),
        };
        let pin_id = int(pin.pin_id)?;
        sqlx::query(
            "INSERT INTO colonies_pins (workspace_id, character_id, planet_id, pin_id, type_id, role,
                 schematic_id, product_type_id, cycle_secs, qty_per_cycle, heads, install_at,
                 expiry_at, contents_observed)
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)",
        )
        .bind(w.as_str())
        .bind(c)
        .bind(planet)
        .bind(pin_id)
        .bind(i64::from(pin.type_id.get()))
        .bind(role)
        .bind(schematic)
        .bind(product)
        .bind(cycle)
        .bind(qty)
        .bind(heads)
        .bind(install)
        .bind(expiry)
        .bind(i64::from(pin.contents.is_some()))
        .execute(&mut *tx)
        .await?;
        for (ty, amount) in pin.contents.iter().flatten() {
            sqlx::query(
                "INSERT INTO colonies_pin_contents (workspace_id, character_id, planet_id, pin_id,
                     type_id, amount)
                 VALUES ($1, $2, $3, $4, $5, $6)
                 ON CONFLICT (workspace_id, character_id, planet_id, pin_id, type_id)
                 DO UPDATE SET amount = colonies_pin_contents.amount + EXCLUDED.amount",
            )
            .bind(w.as_str())
            .bind(c)
            .bind(planet)
            .bind(pin_id)
            .bind(i64::from(ty.get()))
            .bind(int(*amount)?)
            .execute(&mut *tx)
            .await?;
        }
    }
    for route in &layout.routes {
        sqlx::query(
            "INSERT INTO colonies_routes (workspace_id, character_id, planet_id, route_id,
                 source_pin, destination_pin, content_type, quantity)
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
        )
        .bind(w.as_str())
        .bind(c)
        .bind(planet)
        .bind(int(route.route_id)?)
        .bind(int(route.source)?)
        .bind(int(route.destination)?)
        .bind(i64::from(route.content_type.get()))
        .bind(int(route.quantity)?)
        .execute(&mut *tx)
        .await?;
    }
    Ok(())
}

/// A failure while writing a layout: a database error (retried by the caller when transient) or
/// a value that does not fit the column.
enum InsertError {
    Value,
    Db(sqlx::Error),
}

impl From<ColonyError> for InsertError {
    fn from(_: ColonyError) -> Self {
        Self::Value
    }
}

impl From<sqlx::Error> for InsertError {
    fn from(e: sqlx::Error) -> Self {
        Self::Db(e)
    }
}

async fn reconcile_reminders(
    tx: &mut PgConnection,
    w: &WorkspaceId,
    c: i64,
    now: UnixMillis,
) -> Result<(), sqlx::Error> {
    // Close what no longer matches an extractor of the current layout: the extractor was
    // restarted (new expiry), removed or replaced.
    sqlx::query(
        "UPDATE colonies_reminders r SET state = 'closed', closed_at = $3, claimed_until = NULL
         WHERE r.workspace_id = $1 AND r.character_id = $2 AND r.state = 'pending'
           AND NOT EXISTS (
               SELECT 1 FROM colonies_pins p
               WHERE p.workspace_id = r.workspace_id AND p.character_id = r.character_id
                 AND p.planet_id = r.planet_id AND p.pin_id = r.pin_id
                 AND p.expiry_at = r.expiry_at)",
    )
    .bind(w.as_str())
    .bind(c)
    .bind(now.as_i64())
    .execute(&mut *tx)
    .await?;
    let candidates: Vec<(i64, i64, i64)> = sqlx::query_as(
        "SELECT planet_id, pin_id, expiry_at FROM colonies_pins
         WHERE workspace_id = $1 AND character_id = $2 AND role = 'extractor'
           AND expiry_at > $3",
    )
    .bind(w.as_str())
    .bind(c)
    .bind(now.as_i64())
    .fetch_all(&mut *tx)
    .await?;
    for lead in REMINDER_LEADS {
        let lead = i64::try_from(lead.as_secs()).unwrap_or(i64::MAX);
        // A conflict means the reminder already exists and is kept as it is.
        for (planet, pin, expiry) in &candidates {
            sqlx::query(
                "INSERT INTO colonies_reminders (reminder_id, workspace_id, character_id, planet_id,
                     pin_id, expiry_at, lead_secs, state, created_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8)
                 ON CONFLICT (workspace_id, character_id, planet_id, pin_id, expiry_at, lead_secs)
                 DO NOTHING",
            )
            .bind(uuid::Uuid::new_v4().simple().to_string())
            .bind(w.as_str())
            .bind(c)
            .bind(planet)
            .bind(pin)
            .bind(expiry)
            .bind(lead)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
        }
    }
    Ok(())
}
