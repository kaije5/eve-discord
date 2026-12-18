//! Resolves a flat asset list into root locations and categories, and groups it into stock.
//!
//! ESI reports where each item is, not what it is inside of: a container or ship is another
//! row, and `location_id` of its contents points at it. Resolution walks that chain to the first
//! location that is not an item. A chain that leaves the snapshot, loops or runs too deep is
//! `Unresolved`: its quantity stays visible but is never eligible.

use std::collections::{BTreeMap, HashMap};

use kernel::TypeId;

/// Most container hops followed from an item to its root location.
pub const MAX_DEPTH: usize = 24;

/// What a row's `location_id` refers to.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocationKind {
    Station,
    SolarSystem,
    /// Another row of the snapshot: a container, ship or module.
    Item,
    /// A structure or anything the character may not be able to name.
    Other,
}

/// One asset as observed, without ESI types.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AssetRow {
    pub item_id: u64,
    pub type_id: TypeId,
    pub quantity: u64,
    pub location_id: u64,
    pub location_kind: LocationKind,
    pub flag: String,
    pub singleton: bool,
}

/// What kind of place a resolved root is. `Missing` is an id that was not in the snapshot.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum RootKind {
    Station,
    SolarSystem,
    Other,
    Missing,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum UnresolvedReason {
    MissingParent,
    Cycle,
    TooDeep,
    UnknownFlag,
}

/// How a unit may be used. Only `Eligible` can be available stock.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Category {
    /// Packaged or stackable, in a hangar or an unlocked or locked container there.
    Eligible,
    /// An assembled (singleton) item such as a ship or container in a hangar.
    Assembled,
    /// Fitted to a ship or module.
    Fitted,
    /// In a ship's cargo, drone bay or specialised hold.
    Hold,
    /// Deliveries, asset safety and the like.
    NonTransferable,
    Unresolved(UnresolvedReason),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResolvedAsset {
    pub item_id: u64,
    pub type_id: TypeId,
    pub quantity: u64,
    pub root_location_id: u64,
    pub root_kind: RootKind,
    pub category: Category,
}

/// Quantities of one type at one root location, split by category.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StockGroup {
    pub root_location_id: u64,
    pub root_kind: RootKind,
    pub type_id: TypeId,
    pub eligible: u64,
    pub assembled: u64,
    pub fitted: u64,
    pub hold: u64,
    pub non_transferable: u64,
    pub unresolved: u64,
}

impl StockGroup {
    /// Every unit in the group, whatever its category.
    #[must_use]
    pub fn total(&self) -> u64 {
        [
            self.eligible,
            self.assembled,
            self.fitted,
            self.hold,
            self.non_transferable,
            self.unresolved,
        ]
        .iter()
        .fold(0u64, |acc, n| acc.saturating_add(*n))
    }
}

/// Where a flag puts a unit, ignoring what it sits inside.
fn flag_category(flag: &str) -> Category {
    const FITTED: [&str; 7] = [
        "HiSlot",
        "MedSlot",
        "LoSlot",
        "RigSlot",
        "SubSystemSlot",
        "ServiceSlot",
        "FighterTube",
    ];
    const HOLDS: [&str; 5] = [
        "Cargo",
        "DroneBay",
        "FleetHangar",
        "ShipHangar",
        "FrigateEscapeBay",
    ];
    const BLOCKED: [&str; 6] = [
        "Deliveries",
        "AssetSafety",
        "Impounded",
        "Implant",
        "Skill",
        "Wardrobe",
    ];
    match flag {
        "Hangar" | "Unlocked" | "Locked" => Category::Eligible,
        f if BLOCKED.contains(&f) => Category::NonTransferable,
        f if HOLDS.contains(&f) || f.starts_with("Specialized") || f == "FighterBay" => {
            Category::Hold
        }
        f if FITTED.iter().any(|p| f.starts_with(p)) => Category::Fitted,
        _ => Category::Unresolved(UnresolvedReason::UnknownFlag),
    }
}

/// How strongly a category restricts what is inside it; only these propagate to contents.
fn restriction(category: Category) -> u8 {
    match category {
        Category::Unresolved(_) => 4,
        Category::NonTransferable => 3,
        Category::Fitted => 2,
        Category::Hold => 1,
        Category::Eligible | Category::Assembled => 0,
    }
}

/// Finds the root location and category of every row. Never panics and never loops: a chain is
/// followed for at most [`MAX_DEPTH`] hops and a repeated item ends it as a cycle.
#[must_use]
pub fn resolve(rows: &[AssetRow]) -> Vec<ResolvedAsset> {
    let mut index: HashMap<u64, usize> = HashMap::with_capacity(rows.len());
    for (i, row) in rows.iter().enumerate() {
        index.entry(row.item_id).or_insert(i);
    }
    rows.iter()
        .map(|row| resolve_one(rows, &index, row))
        .collect()
}

fn resolve_one(rows: &[AssetRow], index: &HashMap<u64, usize>, start: &AssetRow) -> ResolvedAsset {
    let mut category = flag_category(&start.flag);
    if category == Category::Eligible && start.singleton {
        category = Category::Assembled;
    }
    let mut seen = vec![start.item_id];
    let mut current = start;
    let outcome = loop {
        if current.location_kind != LocationKind::Item {
            let kind = match current.location_kind {
                LocationKind::Station => RootKind::Station,
                LocationKind::SolarSystem => RootKind::SolarSystem,
                LocationKind::Item | LocationKind::Other => RootKind::Other,
            };
            break Ok((current.location_id, kind));
        }
        if seen.contains(&current.location_id) {
            break Err((start.item_id, UnresolvedReason::Cycle));
        }
        if seen.len() > MAX_DEPTH {
            break Err((current.location_id, UnresolvedReason::TooDeep));
        }
        let Some(&parent) = index.get(&current.location_id) else {
            break Err((current.location_id, UnresolvedReason::MissingParent));
        };
        let parent = &rows[parent];
        seen.push(parent.item_id);
        let inherited = flag_category(&parent.flag);
        if restriction(inherited) > restriction(category) {
            category = inherited;
        }
        current = parent;
    };
    match outcome {
        Ok((root_location_id, root_kind)) => ResolvedAsset {
            item_id: start.item_id,
            type_id: start.type_id,
            quantity: start.quantity,
            root_location_id,
            root_kind,
            category,
        },
        Err((root_location_id, reason)) => ResolvedAsset {
            item_id: start.item_id,
            type_id: start.type_id,
            quantity: start.quantity,
            root_location_id,
            root_kind: RootKind::Missing,
            category: Category::Unresolved(reason),
        },
    }
}

/// Sums resolved assets per root location and type, in a stable order.
#[must_use]
pub fn group(resolved: &[ResolvedAsset]) -> Vec<StockGroup> {
    let mut groups: BTreeMap<(u64, RootKind, u32), StockGroup> = BTreeMap::new();
    for asset in resolved {
        let entry = groups
            .entry((asset.root_location_id, asset.root_kind, asset.type_id.get()))
            .or_insert_with(|| StockGroup {
                root_location_id: asset.root_location_id,
                root_kind: asset.root_kind,
                type_id: asset.type_id,
                eligible: 0,
                assembled: 0,
                fitted: 0,
                hold: 0,
                non_transferable: 0,
                unresolved: 0,
            });
        let slot = match asset.category {
            Category::Eligible => &mut entry.eligible,
            Category::Assembled => &mut entry.assembled,
            Category::Fitted => &mut entry.fitted,
            Category::Hold => &mut entry.hold,
            Category::NonTransferable => &mut entry.non_transferable,
            Category::Unresolved(_) => &mut entry.unresolved,
        };
        *slot = slot.saturating_add(asset.quantity);
    }
    groups.into_values().collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::TypeId;
    use proptest::prelude::*;

    const JITA: u64 = 60_003_760;
    const STRUCTURE: u64 = 1_030_000_000_001;

    fn row(item: u64, location: u64, kind: LocationKind, flag: &str, qty: u64) -> AssetRow {
        AssetRow {
            item_id: item,
            type_id: TypeId::new(34),
            quantity: qty,
            location_id: location,
            location_kind: kind,
            flag: flag.to_owned(),
            singleton: false,
        }
    }

    fn by_item(resolved: &[ResolvedAsset], item: u64) -> &ResolvedAsset {
        resolved.iter().find(|r| r.item_id == item).unwrap()
    }

    #[test]
    fn nested_container_in_ship_in_station_resolves_to_station() {
        let mut ship = row(1, JITA, LocationKind::Station, "Hangar", 1);
        ship.singleton = true;
        let mut can = row(2, 1, LocationKind::Item, "Cargo", 1);
        can.singleton = true;
        let ore = row(3, 2, LocationKind::Item, "Unlocked", 700);
        let resolved = resolve(&[ship, can, ore]);
        let ore = by_item(&resolved, 3);
        assert_eq!(ore.root_location_id, JITA);
        assert_eq!(ore.root_kind, RootKind::Station);
        // The container sits in the ship's cargo, so what is inside is hold contents.
        assert_eq!(ore.category, Category::Hold);
    }

    #[test]
    fn item_in_container_in_hangar_is_eligible() {
        let mut can = row(1, JITA, LocationKind::Station, "Hangar", 1);
        can.singleton = true;
        let ore = row(2, 1, LocationKind::Item, "Unlocked", 500);
        let resolved = resolve(&[can, ore]);
        let ore = by_item(&resolved, 2);
        assert_eq!(ore.category, Category::Eligible);
        assert_eq!(ore.root_location_id, JITA);
        // The assembled container itself is not fungible stock.
        assert_eq!(by_item(&resolved, 1).category, Category::Assembled);
    }

    #[test]
    fn missing_parent_is_unresolved_and_keeps_quantity() {
        let orphan = row(2, 999, LocationKind::Item, "Unlocked", 40);
        let resolved = resolve(&[orphan]);
        assert_eq!(
            resolved[0].category,
            Category::Unresolved(UnresolvedReason::MissingParent)
        );
        assert_eq!(resolved[0].quantity, 40);
        assert_eq!(resolved[0].root_kind, RootKind::Missing);
        assert_eq!(resolved[0].root_location_id, 999);
    }

    #[test]
    fn cycle_is_unresolved() {
        let a = row(1, 2, LocationKind::Item, "Unlocked", 1);
        let b = row(2, 1, LocationKind::Item, "Unlocked", 1);
        let resolved = resolve(&[a, b]);
        for r in &resolved {
            assert_eq!(r.category, Category::Unresolved(UnresolvedReason::Cycle));
        }
    }

    #[test]
    fn self_parent_is_a_cycle() {
        let a = row(1, 1, LocationKind::Item, "Unlocked", 1);
        assert_eq!(
            resolve(&[a])[0].category,
            Category::Unresolved(UnresolvedReason::Cycle)
        );
    }

    #[test]
    fn depth_over_limit_is_unresolved() {
        let mut rows = vec![row(1, JITA, LocationKind::Station, "Hangar", 1)];
        for id in 2..=(MAX_DEPTH as u64 + 3) {
            rows.push(row(id, id - 1, LocationKind::Item, "Unlocked", 1));
        }
        let last = rows.last().unwrap().item_id;
        let resolved = resolve(&rows);
        assert_eq!(
            by_item(&resolved, last).category,
            Category::Unresolved(UnresolvedReason::TooDeep)
        );
        assert_eq!(by_item(&resolved, 2).category, Category::Eligible);
    }

    #[test]
    fn fitted_hold_packaged_and_non_transferable_are_not_eligible() {
        let ship_loc = row(1, JITA, LocationKind::Station, "Hangar", 1);
        let cases = [
            ("HiSlot0", Category::Fitted),
            ("RigSlot2", Category::Fitted),
            ("Cargo", Category::Hold),
            ("DroneBay", Category::Hold),
            ("SpecializedOreHold", Category::Hold),
            ("Deliveries", Category::NonTransferable),
            ("AssetSafety", Category::NonTransferable),
            ("Hangar", Category::Eligible),
            ("Locked", Category::Eligible),
            (
                "SomethingNew",
                Category::Unresolved(UnresolvedReason::UnknownFlag),
            ),
        ];
        for (flag, want) in cases {
            let inside = row(2, 1, LocationKind::Item, flag, 3);
            let resolved = resolve(&[ship_loc.clone(), inside]);
            assert_eq!(by_item(&resolved, 2).category, want, "flag {flag}");
        }
    }

    #[test]
    fn contents_of_a_fitted_module_stay_fitted() {
        let hull = row(1, JITA, LocationKind::Station, "Hangar", 1);
        let module = row(2, 1, LocationKind::Item, "HiSlot0", 1);
        let charge = row(3, 2, LocationKind::Item, "Unlocked", 80);
        let resolved = resolve(&[hull, module, charge]);
        assert_eq!(by_item(&resolved, 3).category, Category::Fitted);
    }

    #[test]
    fn inaccessible_structure_keeps_id() {
        let a = row(1, STRUCTURE, LocationKind::Other, "Hangar", 9);
        let resolved = resolve(&[a]);
        assert_eq!(resolved[0].root_location_id, STRUCTURE);
        assert_eq!(resolved[0].root_kind, RootKind::Other);
        assert_eq!(resolved[0].category, Category::Eligible);
    }

    #[test]
    fn grouping_sums_per_location_type_and_category() {
        let rows = [
            row(1, JITA, LocationKind::Station, "Hangar", 10),
            row(2, JITA, LocationKind::Station, "Hangar", 5),
            row(3, JITA, LocationKind::Station, "Cargo", 7),
            row(4, STRUCTURE, LocationKind::Other, "Hangar", 2),
        ];
        let groups = group(&resolve(&rows));
        let jita = groups.iter().find(|g| g.root_location_id == JITA).unwrap();
        assert_eq!(jita.eligible, 15);
        assert_eq!(jita.hold, 7);
        let structure = groups
            .iter()
            .find(|g| g.root_location_id == STRUCTURE)
            .unwrap();
        assert_eq!(structure.eligible, 2);
        assert_eq!(groups.len(), 2);
    }

    fn arb_rows() -> impl Strategy<Value = Vec<AssetRow>> {
        // Ids 1..=12, each parent either another asset id (so cycles and orphans occur) or a
        // station.
        proptest::collection::vec(
            (
                0u64..=14,
                0u32..3,
                1u64..1000,
                prop::sample::select(vec!["Hangar", "Cargo", "HiSlot0", "Unlocked", "Weird"]),
            ),
            1..12,
        )
        .prop_map(|v| {
            v.into_iter()
                .enumerate()
                .map(|(i, (loc, ty, qty, flag))| {
                    let item_id = i as u64 + 1;
                    let (location_id, kind) = if loc == 0 {
                        (JITA, LocationKind::Station)
                    } else {
                        (loc, LocationKind::Item)
                    };
                    let mut r = row(item_id, location_id, kind, flag, qty);
                    r.type_id = TypeId::new(34 + ty);
                    r
                })
                .collect()
        })
    }

    proptest! {
        #[test]
        fn resolution_terminates_and_conserves_quantity(rows in arb_rows()) {
            let resolved = resolve(&rows);
            prop_assert_eq!(resolved.len(), rows.len());
            let groups = group(&resolved);
            let input: u64 = rows.iter().map(|r| r.quantity).sum();
            let output: u64 = groups.iter().map(StockGroup::total).sum();
            prop_assert_eq!(input, output);
        }
    }
}
