//! The stock console behind the web API (`kernel::StockConsole`): the overview table with names,
//! volumes, availability and changes, and the owner's manual edits.

use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    CatalogLookup, Clock, EveCharacterId, FloorLine, GroupKey, LocationClass, ManualLine,
    SnapshotInfo, StockConsole, StockError, StockLine, StockOverview, StockSource, TypeId,
    TypeVolumes, WorkspaceId,
};

use crate::reservations::availability_all;
use crate::{InventoryError, InventoryStore, RootKind, StockGroup};

/// Structure ids start here; anything below that is an NPC station the SDE can name.
const FIRST_STRUCTURE_ID: u64 = 1_000_000_000_000;
/// Who a change made through the web console is attributed to.
const AUTHOR: &str = "web";

fn storage(error: impl std::fmt::Display) -> StockError {
    tracing::warn!(%error, "stock storage failure");
    StockError::Unavailable
}

fn console_error(error: InventoryError) -> StockError {
    match error {
        InventoryError::Invalid(text) => StockError::Invalid(text),
        InventoryError::NotFound => StockError::NotFound,
        InventoryError::Conflict => StockError::Conflict,
        other => storage(other),
    }
}

fn class_of(kind: RootKind) -> LocationClass {
    match kind {
        RootKind::Station => LocationClass::Station,
        RootKind::SolarSystem => LocationClass::SolarSystem,
        RootKind::Other => LocationClass::Other,
        RootKind::Missing => LocationClass::Missing,
    }
}

fn signed(value: u64) -> i64 {
    i64::try_from(value).unwrap_or(i64::MAX)
}

/// One row being built: counts by category, before names and availability are attached.
struct Draft {
    class: LocationClass,
    group: StockGroup,
    eligible_change: Option<i64>,
}

/// Builds the per-(source, location, type) draft rows from current/previous snapshots, manual
/// stock, and active availability records.
fn build_drafts(
    all: &crate::store::AllGroups,
    manual: &[crate::ManualEntry],
    availability: &[(GroupKey, kernel::Availability)],
) -> BTreeMap<GroupKey, Draft> {
    let mut drafts: BTreeMap<GroupKey, Draft> = BTreeMap::new();
    let has_previous: HashMap<EveCharacterId, bool> =
        all.snapshots.iter().map(|(c, _, p)| (*c, *p)).collect();
    for (character, group) in &all.current {
        let key = GroupKey {
            source: StockSource::Character(*character),
            location_id: group.root_location_id,
            type_id: group.type_id,
        };
        let change = has_previous
            .get(character)
            .copied()
            .unwrap_or(false)
            .then(|| signed(group.eligible));
        drafts.insert(
            key,
            Draft {
                class: class_of(group.root_kind),
                group: group.clone(),
                eligible_change: change,
            },
        );
    }
    for (character, before) in &all.previous {
        let key = GroupKey {
            source: StockSource::Character(*character),
            location_id: before.root_location_id,
            type_id: before.type_id,
        };
        match drafts.get_mut(&key) {
            Some(draft) => {
                draft.eligible_change = draft
                    .eligible_change
                    .map(|c| c.saturating_sub(signed(before.eligible)));
            }
            None => {
                // Gone since the previous snapshot: listed at zero only when usable stock
                // actually dropped. A disappeared non-eligible or unresolved group has no
                // eligible change to show; any reservation on it is still added below.
                if before.eligible == 0 {
                    continue;
                }
                let mut gone = before.clone();
                gone.eligible = 0;
                gone.assembled = 0;
                gone.fitted = 0;
                gone.hold = 0;
                gone.non_transferable = 0;
                gone.unresolved = 0;
                drafts.insert(
                    key,
                    Draft {
                        class: class_of(before.root_kind),
                        group: gone,
                        eligible_change: Some(-signed(before.eligible)),
                    },
                );
            }
        }
    }
    for entry in manual {
        let key = GroupKey {
            source: StockSource::Manual,
            location_id: entry.location_id,
            type_id: entry.type_id,
        };
        drafts.insert(
            key,
            Draft {
                class: LocationClass::Other,
                group: StockGroup {
                    root_location_id: entry.location_id,
                    root_kind: RootKind::Other,
                    type_id: entry.type_id,
                    eligible: entry.quantity,
                    assembled: 0,
                    fitted: 0,
                    hold: 0,
                    non_transferable: 0,
                    unresolved: 0,
                },
                eligible_change: None,
            },
        );
    }
    // A reservation on a group that no longer exists still has to be visible.
    for (key, _) in availability {
        drafts.entry(*key).or_insert_with(|| Draft {
            class: LocationClass::Other,
            group: StockGroup {
                root_location_id: key.location_id,
                root_kind: RootKind::Other,
                type_id: key.type_id,
                eligible: 0,
                assembled: 0,
                fitted: 0,
                hold: 0,
                non_transferable: 0,
                unresolved: 0,
            },
            eligible_change: None,
        });
    }
    drafts
}

pub struct StockService {
    store: InventoryStore,
    catalog: Arc<dyn CatalogLookup>,
    volumes: Arc<dyn TypeVolumes>,
    clock: Arc<dyn Clock>,
    reservations_enabled: bool,
}

impl StockService {
    #[must_use]
    pub fn new(
        store: InventoryStore,
        catalog: Arc<dyn CatalogLookup>,
        volumes: Arc<dyn TypeVolumes>,
        clock: Arc<dyn Clock>,
        reservations_enabled: bool,
    ) -> Self {
        Self {
            store,
            catalog,
            volumes,
            clock,
            reservations_enabled,
        }
    }

    async fn type_name(
        &self,
        cache: &mut HashMap<u32, Option<String>>,
        type_id: TypeId,
    ) -> Result<Option<String>, StockError> {
        if let Some(name) = cache.get(&type_id.get()) {
            return Ok(name.clone());
        }
        let name = self.catalog.item_name(type_id).await.map_err(storage)?;
        cache.insert(type_id.get(), name.clone());
        Ok(name)
    }

    /// The NPC station name of `location_id`, cached; `None` for structures and unknown ids.
    async fn station_name(
        &self,
        cache: &mut HashMap<u64, Option<String>>,
        location_id: u64,
    ) -> Result<Option<String>, StockError> {
        if let Some(name) = cache.get(&location_id) {
            return Ok(name.clone());
        }
        let name = self
            .catalog
            .station(location_id)
            .await
            .map_err(storage)?
            .map(|s| s.name);
        cache.insert(location_id, name.clone());
        Ok(name)
    }

    async fn check_item(&self, type_id: TypeId) -> Result<(), StockError> {
        if self
            .catalog
            .item_name(type_id)
            .await
            .map_err(storage)?
            .is_some()
        {
            Ok(())
        } else {
            Err(StockError::Invalid("choose an item from the list"))
        }
    }

    async fn check_location(&self, location_id: u64) -> Result<(), StockError> {
        if location_id >= FIRST_STRUCTURE_ID
            || self
                .catalog
                .station(location_id)
                .await
                .map_err(storage)?
                .is_some()
        {
            Ok(())
        } else {
            Err(StockError::Invalid(
                "choose a station, or enter the id of a structure",
            ))
        }
    }

    async fn manual_line(
        &self,
        entry: crate::ManualEntry,
        aliases: &BTreeMap<u64, String>,
        names: &mut HashMap<u32, Option<String>>,
        stations: &mut HashMap<u64, Option<String>>,
    ) -> Result<ManualLine, StockError> {
        let label = match aliases.get(&entry.location_id) {
            Some(alias) => Some(alias.clone()),
            None => self.station_name(stations, entry.location_id).await?,
        };
        Ok(ManualLine {
            stock_id: entry.stock_id,
            location_id: entry.location_id,
            location_label: label,
            type_id: entry.type_id,
            type_name: self.type_name(names, entry.type_id).await?,
            quantity: entry.quantity,
            author: entry.author,
            updated_at: entry.updated_at,
            version: entry.version,
        })
    }

    async fn aliases(&self, w: &WorkspaceId) -> Result<BTreeMap<u64, String>, StockError> {
        Ok(self
            .store
            .aliases(w)
            .await
            .map_err(console_error)?
            .into_iter()
            .map(|a| (a.location_id, a.alias))
            .collect())
    }
}

impl StockConsole for StockService {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<StockOverview, StockError>> {
        Box::pin(async move {
            // One read transaction, so the stock, holds, floors and names all come from the same
            // database state: a sync or an edit in between cannot make `eligible` and
            // `available` disagree.
            let (all, manual, floors, aliases, availability) = {
                let mut tx = crate::store::read_tx(self.store.db())
                    .await
                    .map_err(storage)?;
                let all = InventoryStore::all_groups_in(&mut tx, w)
                    .await
                    .map_err(console_error)?;
                let manual = InventoryStore::list_manual_in(&mut tx, w)
                    .await
                    .map_err(console_error)?;
                let floors = InventoryStore::floors_in(&mut tx, w)
                    .await
                    .map_err(console_error)?;
                let aliases: BTreeMap<u64, String> = InventoryStore::aliases_in(&mut tx, w)
                    .await
                    .map_err(console_error)?
                    .into_iter()
                    .map(|a| (a.location_id, a.alias))
                    .collect();
                let availability = availability_all(&mut tx, w).await.map_err(|e| {
                    tracing::warn!(error = %e, "availability failed");
                    StockError::Unavailable
                })?;
                (all, manual, floors, aliases, availability)
            };

            // Draft rows keyed by (source, location, type).
            let drafts = build_drafts(&all, &manual, &availability);
            let numbers: HashMap<GroupKey, kernel::Availability> =
                availability.into_iter().collect();

            let mut names: HashMap<u32, Option<String>> = HashMap::new();
            let mut stations: HashMap<u64, Option<String>> = HashMap::new();
            let mut volumes: HashMap<u32, Option<kernel::Volume>> = HashMap::new();
            let mut lines = Vec::with_capacity(drafts.len());
            for (key, draft) in drafts {
                let station = self.station_name(&mut stations, key.location_id).await?;
                let alias = aliases.get(&key.location_id);
                let mut class = draft.class;
                if class == LocationClass::Other && station.is_some() {
                    class = LocationClass::Station;
                }
                let volume = match volumes.get(&key.type_id.get()) {
                    Some(v) => *v,
                    None => {
                        let v = self.volumes.volume(key.type_id).await.map_err(storage)?;
                        volumes.insert(key.type_id.get(), v);
                        v
                    }
                };
                let n = numbers.get(&key).copied();
                let g = draft.group;
                lines.push(StockLine {
                    source: key.source,
                    location_id: key.location_id,
                    location_class: class,
                    location_label: alias.cloned().or(station),
                    has_alias: alias.is_some(),
                    type_id: key.type_id,
                    type_name: self.type_name(&mut names, key.type_id).await?,
                    eligible: g.eligible,
                    assembled: g.assembled,
                    fitted: g.fitted,
                    hold: g.hold,
                    non_transferable: g.non_transferable,
                    unresolved: g.unresolved,
                    reserved: n.map_or(0, |n| n.reserved),
                    available: n.map_or(g.eligible, |n| n.available),
                    deficit: n.map_or(0, |n| n.deficit),
                    floor: n.map_or(0, |n| n.floor),
                    eligible_change: draft.eligible_change,
                    eligible_volume_micro_m3: volume
                        .and_then(|v| v.checked_mul(g.eligible))
                        .map(|v| v.0),
                });
            }

            let mut manual_lines = Vec::with_capacity(manual.len());
            for entry in manual {
                manual_lines.push(
                    self.manual_line(entry, &aliases, &mut names, &mut stations)
                        .await?,
                );
            }
            let mut floor_lines = Vec::with_capacity(floors.len());
            for floor in floors {
                floor_lines.push(FloorLine {
                    type_id: floor.type_id,
                    type_name: self.type_name(&mut names, floor.type_id).await?,
                    quantity: floor.quantity,
                });
            }
            Ok(StockOverview {
                lines,
                snapshots: all
                    .snapshots
                    .iter()
                    .map(|(character, meta, _)| SnapshotInfo {
                        character_id: *character,
                        committed_at: meta.committed_at,
                        observed_at: meta.observed_at,
                        skipped_invalid: meta.skipped_invalid,
                    })
                    .collect(),
                manual: manual_lines,
                floors: floor_lines,
                reservations_enabled: self.reservations_enabled,
            })
        })
    }

    fn add_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
        type_id: TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<ManualLine, StockError>> {
        Box::pin(async move {
            self.check_item(type_id).await?;
            self.check_location(location_id).await?;
            let entry = self
                .store
                .add_manual(w, AUTHOR, location_id, type_id, quantity, self.clock.now())
                .await
                .map_err(console_error)?;
            let aliases = self.aliases(w).await?;
            self.manual_line(entry, &aliases, &mut HashMap::new(), &mut HashMap::new())
                .await
        })
    }

    fn update_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        stock_id: &'a str,
        quantity: u64,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<ManualLine, StockError>> {
        Box::pin(async move {
            let entry = self
                .store
                .update_manual(
                    w,
                    stock_id,
                    quantity,
                    expected_version,
                    AUTHOR,
                    self.clock.now(),
                )
                .await
                .map_err(console_error)?;
            let aliases = self.aliases(w).await?;
            self.manual_line(entry, &aliases, &mut HashMap::new(), &mut HashMap::new())
                .await
        })
    }

    fn delete_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        stock_id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async move {
            self.store
                .delete_manual(w, stock_id, expected_version)
                .await
                .map_err(console_error)
        })
    }

    fn set_alias<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
        alias: &'a str,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async move {
            self.store
                .set_alias(w, location_id, alias, self.clock.now())
                .await
                .map_err(console_error)
        })
    }

    fn clear_alias<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async move {
            self.store
                .clear_alias(w, location_id)
                .await
                .map_err(console_error)
        })
    }

    fn set_floor<'a>(
        &'a self,
        w: &'a WorkspaceId,
        type_id: TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async move {
            if quantity > 0 {
                self.check_item(type_id).await?;
            }
            self.store
                .set_floor(w, type_id, quantity, self.clock.now())
                .await
                .map_err(console_error)
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use futures_util::future::BoxFuture;
    use kernel::{
        CatalogLookup, EveCharacterId, GroupKey, InventoryReservations, ItemHit, LocationClass,
        ManualClock, PortError, RegionHit, RegionId, ReserveRequest, StationHit, StockConsole,
        StockError, StockSource, TypeId, TypeVolumes, UnixMillis, Volume,
    };

    use super::*;
    use crate::testkit::{character, group, test_db, ws, CHARACTER, JITA, OTHER_WS, WS};
    use crate::{InventoryStore, ReservationService, SnapshotCommit};

    const STRUCTURE: u64 = 1_030_000_000_001;

    struct FakeCatalog;

    impl CatalogLookup for FakeCatalog {
        fn items(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<ItemHit>, PortError>> {
            Box::pin(async { Ok(Vec::new()) })
        }
        fn regions(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<RegionHit>, PortError>> {
            Box::pin(async { Ok(Vec::new()) })
        }
        fn stations(
            &self,
            _p: &str,
            _r: Option<RegionId>,
            _l: u8,
        ) -> BoxFuture<'_, Result<Vec<StationHit>, PortError>> {
            Box::pin(async { Ok(Vec::new()) })
        }
        fn item_name(&self, t: TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
            Box::pin(async move {
                Ok(match t.get() {
                    34 => Some("Tritanium".to_owned()),
                    35 => Some("Pyerite".to_owned()),
                    _ => None,
                })
            })
        }
        fn region_name(&self, _r: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
            Box::pin(async { Ok(None) })
        }
        fn station(&self, id: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
            Box::pin(async move {
                Ok((id == JITA).then(|| StationHit {
                    station_id: JITA,
                    name: "Jita IV - Moon 4".to_owned(),
                    region_id: RegionId::new(10_000_002),
                }))
            })
        }
    }

    struct FakeVolumes;

    impl TypeVolumes for FakeVolumes {
        fn volume(&self, t: TypeId) -> BoxFuture<'_, Result<Option<Volume>, PortError>> {
            Box::pin(async move { Ok((t.get() == 34).then_some(Volume(10_000))) })
        }
    }

    struct Rig {
        _t: crate::testkit::TestDb,
        store: InventoryStore,
        console: StockService,
        reservations: ReservationService,
    }

    async fn rig() -> Rig {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        let clock = Arc::new(ManualClock::new(UnixMillis(50_000)));
        Rig {
            console: StockService::new(
                store.clone(),
                Arc::new(FakeCatalog),
                Arc::new(FakeVolumes),
                clock.clone(),
                true,
            ),
            reservations: ReservationService::new(store.clone(), clock, true),
            store,
            _t: t,
        }
    }

    async fn sync(store: &InventoryStore, groups: Vec<crate::StockGroup>, at: i64) {
        store
            .commit_snapshot(&SnapshotCommit {
                workspace: ws(WS),
                character: character(),
                observed_at: Some(UnixMillis(at - 5)),
                now: UnixMillis(at),
                skipped_invalid: 0,
                groups,
            })
            .await
            .unwrap();
    }

    fn line(
        lines: &[kernel::StockLine],
        source: StockSource,
        location: u64,
        type_id: u32,
    ) -> &kernel::StockLine {
        lines
            .iter()
            .find(|l| l.source == source && l.location_id == location && l.type_id.get() == type_id)
            .unwrap_or_else(|| panic!("no line {location}/{type_id}"))
    }

    const C: fn() -> StockSource = || StockSource::Character(EveCharacterId::new(CHARACTER));

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn overview_names_places_and_items_and_sums_volume() {
        let r = rig().await;
        let mut g = group(JITA, 34, 100);
        g.hold = 7;
        sync(&r.store, vec![g, group(STRUCTURE, 35, 3)], 1_000).await;
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let jita = line(&o.lines, C(), JITA, 34);
        assert_eq!(jita.location_label.as_deref(), Some("Jita IV - Moon 4"));
        assert_eq!(jita.location_class, LocationClass::Station);
        assert_eq!(jita.type_name.as_deref(), Some("Tritanium"));
        assert_eq!((jita.eligible, jita.hold, jita.available), (100, 7, 100));
        // 100 units at 0.01 m³.
        assert_eq!(jita.eligible_volume_micro_m3, Some(1_000_000));
        let structure = line(&o.lines, C(), STRUCTURE, 35);
        assert_eq!(structure.location_label, None);
        assert_eq!(structure.eligible_volume_micro_m3, None);
        assert_eq!(o.snapshots.len(), 1);
        assert_eq!(o.snapshots[0].committed_at, UnixMillis(1_000));
        assert!(o.reservations_enabled);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_alias_replaces_the_name_and_names_an_unresolved_place() {
        let r = rig().await;
        sync(
            &r.store,
            vec![group(JITA, 34, 1), group(STRUCTURE, 34, 1)],
            1_000,
        )
        .await;
        r.console
            .set_alias(&ws(WS), STRUCTURE, "Home")
            .await
            .unwrap();
        r.console
            .set_alias(&ws(WS), JITA, "Trade hub")
            .await
            .unwrap();
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let home = line(&o.lines, C(), STRUCTURE, 34);
        assert_eq!(home.location_label.as_deref(), Some("Home"));
        assert!(home.has_alias);
        assert_eq!(
            line(&o.lines, C(), JITA, 34).location_label.as_deref(),
            Some("Trade hub")
        );
        r.console.clear_alias(&ws(WS), JITA).await.unwrap();
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let jita = line(&o.lines, C(), JITA, 34);
        assert_eq!(jita.location_label.as_deref(), Some("Jita IV - Moon 4"));
        assert!(!jita.has_alias);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn changes_are_measured_against_the_previous_complete_snapshot() {
        let r = rig().await;
        sync(
            &r.store,
            vec![group(JITA, 34, 100), group(JITA, 35, 9)],
            1_000,
        )
        .await;
        // The first snapshot has nothing to compare with.
        let first = r.console.overview(&ws(WS)).await.unwrap();
        assert_eq!(line(&first.lines, C(), JITA, 34).eligible_change, None);
        sync(
            &r.store,
            vec![group(JITA, 34, 80), group(STRUCTURE, 34, 4)],
            2_000,
        )
        .await;
        let o = r.console.overview(&ws(WS)).await.unwrap();
        assert_eq!(line(&o.lines, C(), JITA, 34).eligible_change, Some(-20));
        assert_eq!(line(&o.lines, C(), STRUCTURE, 34).eligible_change, Some(4));
        // Gone since the previous snapshot with usable stock: still listed, at zero.
        let gone = line(&o.lines, C(), JITA, 35);
        assert_eq!((gone.eligible, gone.eligible_change), (0, Some(-9)));
    }

    #[test]
    fn build_drafts_omits_gone_groups_with_zero_eligible_stock() {
        let ch = character();
        let unresolved_gone = StockGroup {
            root_location_id: STRUCTURE,
            root_kind: RootKind::Missing,
            type_id: TypeId::new(35),
            eligible: 0,
            assembled: 0,
            fitted: 0,
            hold: 0,
            non_transferable: 0,
            unresolved: 12,
        };
        let all = crate::store::AllGroups {
            current: vec![(ch, group(JITA, 34, 80))],
            previous: vec![
                (ch, group(JITA, 34, 100)),
                (ch, group(JITA, 36, 5)),
                (ch, unresolved_gone),
            ],
            snapshots: vec![(
                ch,
                crate::SnapshotMeta {
                    committed_at: kernel::UnixMillis(2_000),
                    observed_at: Some(kernel::UnixMillis(2_000)),
                    skipped_invalid: 0,
                },
                true,
            )],
        };
        let drafts = build_drafts(&all, &[], &[]);
        // Current row keeps its eligible change.
        assert_eq!(
            drafts
                .get(&GroupKey {
                    source: C(),
                    location_id: JITA,
                    type_id: TypeId::new(34),
                })
                .unwrap()
                .eligible_change,
            Some(-20)
        );
        // Gone row with prior eligible stock is kept at zero with negative change.
        assert_eq!(
            drafts
                .get(&GroupKey {
                    source: C(),
                    location_id: JITA,
                    type_id: TypeId::new(36),
                })
                .unwrap()
                .eligible_change,
            Some(-5)
        );
        // Gone row with zero prior eligible stock is omitted instead of emitting 0/0/0/0.
        assert!(!drafts.contains_key(&GroupKey {
            source: C(),
            location_id: STRUCTURE,
            type_id: TypeId::new(35),
        }));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn gone_groups_without_eligible_stock_are_omitted() {
        let r = rig().await;
        let unresolved_only = StockGroup {
            root_location_id: STRUCTURE,
            root_kind: RootKind::Missing,
            type_id: TypeId::new(35),
            eligible: 0,
            assembled: 0,
            fitted: 0,
            hold: 0,
            non_transferable: 0,
            unresolved: 12,
        };
        sync(&r.store, vec![group(JITA, 34, 100), unresolved_only], 1_000).await;
        sync(&r.store, vec![group(JITA, 34, 100)], 2_000).await;
        let o = r.console.overview(&ws(WS)).await.unwrap();
        assert!(
            !o.lines
                .iter()
                .any(|l| l.location_id == STRUCTURE && l.type_id == TypeId::new(35)),
            "disappeared unresolved-only group should not leave an all-zero ghost row"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn reservations_floors_and_deficits_show_on_the_line() {
        let r = rig().await;
        sync(&r.store, vec![group(JITA, 34, 100)], 1_000).await;
        r.console
            .set_floor(&ws(WS), TypeId::new(34), 10)
            .await
            .unwrap();
        let k = GroupKey {
            source: C(),
            location_id: JITA,
            type_id: TypeId::new(34),
        };
        r.reservations
            .reserve(
                &ws(WS),
                ReserveRequest {
                    idempotency_key: "a".into(),
                    owner_ref: "trip".into(),
                    group: k,
                    quantity: 30,
                },
            )
            .await
            .unwrap();
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let l = line(&o.lines, C(), JITA, 34);
        assert_eq!(
            (l.reserved, l.floor, l.available, l.deficit),
            (30, 10, 60, 0)
        );
        // The goods vanish from the next snapshot: the shortfall is listed, not hidden.
        sync(&r.store, vec![], 2_000).await;
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let l = line(&o.lines, C(), JITA, 34);
        assert_eq!((l.eligible, l.available, l.deficit), (0, 0, 30));
        assert_eq!(o.floors[0].quantity, 10);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn stock_in_an_unlisted_structure_is_available_at_its_alias_and_reserved_once() {
        use crate::{group as group_rows, resolve, AssetRow, LocationKind};
        // A corporation structure is not in the character's own list: its hangar content points
        // at an item id that no row has, and a stack in a ship's cargo does the same.
        let missing = 1_048_286_371_646_u64;
        let asset = |item_id, location_id, flag: &str, quantity| AssetRow {
            item_id,
            type_id: TypeId::new(34),
            quantity,
            location_id,
            location_kind: LocationKind::Item,
            flag: flag.to_owned(),
            singleton: false,
        };
        let rows = [
            asset(1, missing, "Hangar", 100),
            asset(2, missing, "Cargo", 7),
        ];
        let r = rig().await;
        sync(&r.store, group_rows(&resolve(&rows)), 1_000).await;
        r.console
            .set_alias(&ws(WS), missing, "Muncher")
            .await
            .unwrap();
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let at = line(&o.lines, C(), missing, 34);
        assert_eq!(at.location_label.as_deref(), Some("Muncher"));
        assert_eq!(at.location_class, LocationClass::Other);
        // The cargo stack is unresolved under the same place and never available.
        assert_eq!((at.eligible, at.unresolved, at.available), (100, 7, 100));

        let key = GroupKey {
            source: C(),
            location_id: missing,
            type_id: TypeId::new(34),
        };
        let request = |idem: &str, quantity| ReserveRequest {
            idempotency_key: idem.into(),
            owner_ref: "trip".into(),
            group: key,
            quantity,
        };
        r.reservations
            .reserve(&ws(WS), request("first", 100))
            .await
            .unwrap();
        // Nothing is left.
        assert_eq!(
            r.reservations
                .reserve(&ws(WS), request("second", 1))
                .await
                .unwrap_err(),
            kernel::ReservationError::Insufficient { available: 0 }
        );
        // The same request replays instead of reserving twice.
        r.reservations
            .reserve(&ws(WS), request("first", 100))
            .await
            .unwrap();
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let at = line(&o.lines, C(), missing, 34);
        assert_eq!((at.reserved, at.available), (100, 0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_stock_is_its_own_source_with_validation() {
        let r = rig().await;
        sync(&r.store, vec![group(JITA, 34, 100)], 1_000).await;
        let added = r
            .console
            .add_manual(&ws(WS), JITA, TypeId::new(34), 25)
            .await
            .unwrap();
        assert_eq!(added.type_name.as_deref(), Some("Tritanium"));
        assert_eq!(added.author, "web");
        let o = r.console.overview(&ws(WS)).await.unwrap();
        let manual = line(&o.lines, StockSource::Manual, JITA, 34);
        assert_eq!((manual.eligible, manual.eligible_change), (25, None));
        // The synced line is untouched.
        assert_eq!(line(&o.lines, C(), JITA, 34).eligible, 100);
        assert_eq!(o.manual.len(), 1);
        // Unknown item, unknown place, zero units.
        for (loc, ty, qty) in [(JITA, 999, 1), (12_345, 34, 1), (JITA, 35, 0)] {
            assert!(matches!(
                r.console
                    .add_manual(&ws(WS), loc, TypeId::new(ty), qty)
                    .await,
                Err(StockError::Invalid(_))
            ));
        }
        // A structure id is accepted for a place the static data cannot name.
        assert!(r
            .console
            .add_manual(&ws(WS), STRUCTURE, TypeId::new(34), 1)
            .await
            .is_ok());
        assert_eq!(
            r.console
                .add_manual(&ws(WS), JITA, TypeId::new(34), 1)
                .await
                .unwrap_err(),
            StockError::Conflict
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_update_and_delete_are_guarded_by_version() {
        let r = rig().await;
        let e = r
            .console
            .add_manual(&ws(WS), JITA, TypeId::new(34), 25)
            .await
            .unwrap();
        let u = r
            .console
            .update_manual(&ws(WS), &e.stock_id, 30, e.version)
            .await
            .unwrap();
        assert_eq!((u.quantity, u.version), (30, 2));
        assert_eq!(
            r.console
                .update_manual(&ws(WS), &e.stock_id, 99, e.version)
                .await
                .unwrap_err(),
            StockError::Conflict
        );
        assert_eq!(
            r.console
                .delete_manual(&ws(OTHER_WS), &e.stock_id, 2)
                .await
                .unwrap_err(),
            StockError::NotFound
        );
        r.console
            .delete_manual(&ws(WS), &e.stock_id, 2)
            .await
            .unwrap();
        assert!(r.console.overview(&ws(WS)).await.unwrap().manual.is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn floors_need_a_known_item_and_zero_clears() {
        let r = rig().await;
        assert!(matches!(
            r.console.set_floor(&ws(WS), TypeId::new(999), 5).await,
            Err(StockError::Invalid(_))
        ));
        r.console
            .set_floor(&ws(WS), TypeId::new(34), 5)
            .await
            .unwrap();
        assert_eq!(r.console.overview(&ws(WS)).await.unwrap().floors.len(), 1);
        r.console
            .set_floor(&ws(WS), TypeId::new(34), 0)
            .await
            .unwrap();
        assert!(r.console.overview(&ws(WS)).await.unwrap().floors.is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn another_workspace_sees_and_changes_nothing() {
        let r = rig().await;
        sync(&r.store, vec![group(JITA, 34, 100)], 1_000).await;
        r.console
            .add_manual(&ws(WS), JITA, TypeId::new(34), 25)
            .await
            .unwrap();
        let o = r.console.overview(&ws(OTHER_WS)).await.unwrap();
        assert!(o.lines.is_empty() && o.manual.is_empty() && o.snapshots.is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn alias_text_is_validated_for_the_owner() {
        let r = rig().await;
        assert!(matches!(
            r.console.set_alias(&ws(WS), STRUCTURE, "   ").await,
            Err(StockError::Invalid(_))
        ));
    }
}
