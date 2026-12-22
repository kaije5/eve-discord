//! Resolves a flat asset list into root locations and categories, and groups it into stock.
//!
//! ESI reports where each item is, not what it is inside of: a container or ship is another
//! row, and `location_id` of its contents points at it. Resolution walks that chain to the first
//! location that is not an item. A chain that loops or runs too deep is `Unresolved`: its
//! quantity stays visible but is never eligible. A chain that leaves the snapshot is the same,
//! except when its last item sits in a `Hangar`: ESI reports the items of a corporation structure
//! as children of the structure's item id, which is not in the character's list, so that id is
//! taken as the root place (`RootKind::Other`).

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

/// The only flag that lets a missing parent stand as a structure root.
const STRUCTURE_HANGAR_FLAG: &str = "Hangar";

/// Where a flag puts a unit, ignoring what it sits inside.
fn flag_category(flag: &str) -> Category {
    const FITTED: [&str; 8] = [
        "HiSlot",
        "MedSlot",
        "LoSlot",
        "RigSlot",
        "SubSystemSlot",
        "ServiceSlot",
        "FighterTube",
        "StructureFuel",
    ];
    const HOLDS: [&str; 14] = [
        "Cargo",
        "DroneBay",
        "FleetHangar",
        "ShipHangar",
        "FrigateEscapeBay",
        "SubSystemBay",
        "QuafeBay",
        "CorpseBay",
        "BoosterBay",
        "MobileDepotHold",
        "ColonyResourcesHold",
        "MoonMaterialBay",
        "InfrastructureHangar",
        "ExpeditionHold",
    ];
    const BLOCKED: [&str; 11] = [
        "AutoFit",
        "Deliveries",
        "AssetSafety",
        "Impounded",
        "Implant",
        "Skill",
        "Wardrobe",
        "CorpDeliveries",
        "CapsuleerDeliveries",
        "HiddenModifiers",
        "StructureDeedBay",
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
    resolve_counted(rows).0
}

/// How many rows a sync resolved through the structure rule and how many stayed unresolved.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ResolveStats {
    pub structure_roots: usize,
    pub missing_parent: usize,
    pub unknown_flag: usize,
    /// Top-item `location_flag` counts for chains that stopped at a missing parent.
    pub missing_parent_flags: BTreeMap<String, usize>,
    /// Unrecognized `location_flag` counts that caused `UnknownFlag`.
    pub unknown_flags: BTreeMap<String, usize>,
}

struct WalkOutcome<'a> {
    asset: ResolvedAsset,
    by_rule: bool,
    missing_parent_flag: Option<&'a str>,
    unknown_flag: Option<&'a str>,
}

/// Like [`resolve`], and counts the rows whose chain ended at a missing parent or unknown flag.
/// Without type categories every singleton in a hangar is `Assembled`.
#[must_use]
pub fn resolve_counted(rows: &[AssetRow]) -> (Vec<ResolvedAsset>, ResolveStats) {
    resolve_counted_with(rows, &HashMap::new())
}

/// SDE categories whose singletons in a hangar can be used as they are: modules, charges,
/// blueprints, drones, subsystems and fighters. A module is a singleton only because it was
/// unfitted or unpacked, and repackaging it is free; a blueprint cannot be packaged at all and
/// moves like any other item. Ships, deployables, structures and containers stay assembled: they
/// have to be repackaged or emptied first. See ADR 0030, "Assembled modules and blueprints".
const USABLE_AS_IS: [u32; 6] = [7, 8, 9, 18, 32, 87];

fn usable_as_is(categories: &HashMap<TypeId, u32>, type_id: TypeId) -> bool {
    categories
        .get(&type_id)
        .is_some_and(|category| USABLE_AS_IS.contains(category))
}

/// Like [`resolve_counted`], with the SDE category of each type. A type missing from
/// `categories` is unknown and counts as assembled, never as usable.
#[must_use]
pub fn resolve_counted_with(
    rows: &[AssetRow],
    categories: &HashMap<TypeId, u32>,
) -> (Vec<ResolvedAsset>, ResolveStats) {
    let mut index: HashMap<u64, usize> = HashMap::with_capacity(rows.len());
    for (i, row) in rows.iter().enumerate() {
        index.entry(row.item_id).or_insert(i);
    }
    let walks: Vec<WalkOutcome<'_>> = rows
        .iter()
        .map(|row| resolve_one(rows, &index, categories, row))
        .collect();
    // An id accepted as a structure is one place: orphans under it join its group, still
    // unresolved and so never available.
    let structures: std::collections::HashSet<u64> = walks
        .iter()
        .filter(|w| w.by_rule)
        .map(|w| w.asset.root_location_id)
        .collect();
    let mut stats = ResolveStats::default();
    let mut resolved = Vec::with_capacity(walks.len());
    for mut walk in walks {
        if walk.by_rule {
            stats.structure_roots += 1;
        }
        if matches!(
            walk.asset.category,
            Category::Unresolved(UnresolvedReason::MissingParent)
        ) {
            stats.missing_parent += 1;
            if let Some(flag) = walk.missing_parent_flag {
                *stats
                    .missing_parent_flags
                    .entry(flag.to_owned())
                    .or_insert(0) += 1;
            }
            if structures.contains(&walk.asset.root_location_id) {
                walk.asset.root_kind = RootKind::Other;
            }
        } else if matches!(
            walk.asset.category,
            Category::Unresolved(UnresolvedReason::UnknownFlag)
        ) {
            stats.unknown_flag += 1;
            if let Some(flag) = walk.unknown_flag {
                *stats.unknown_flags.entry(flag.to_owned()).or_insert(0) += 1;
            }
        }
        resolved.push(walk.asset);
    }
    (resolved, stats)
}

/// Resolves one row. Tracks whether the walk took the structure rule (a missing parent
/// accepted because its last item sits in a `Hangar`) and any flag that left it unresolved.
fn resolve_one<'a>(
    rows: &'a [AssetRow],
    index: &HashMap<u64, usize>,
    categories: &HashMap<TypeId, u32>,
    start: &'a AssetRow,
) -> WalkOutcome<'a> {
    let mut category = flag_category(&start.flag);
    let mut unknown_flag = (category == Category::Unresolved(UnresolvedReason::UnknownFlag))
        .then_some(start.flag.as_str());
    if category == Category::Eligible && start.singleton && !usable_as_is(categories, start.type_id)
    {
        category = Category::Assembled;
    }
    let mut seen = vec![start.item_id];
    let mut current = start;
    let mut by_rule = false;
    let mut missing_parent_flag = None;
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
            // A corporation structure arrives as an item that is not in the character's own
            // list. Only a row the game says sits in a hangar proves the missing parent is a
            // place; any other flag leaves the chain unresolved. See ADR 0030.
            if current.flag == STRUCTURE_HANGAR_FLAG {
                by_rule = true;
                break Ok((current.location_id, RootKind::Other));
            }
            missing_parent_flag = Some(current.flag.as_str());
            break Err((current.location_id, UnresolvedReason::MissingParent));
        };
        let parent = &rows[parent];
        seen.push(parent.item_id);
        let inherited = flag_category(&parent.flag);
        if restriction(inherited) > restriction(category) {
            category = inherited;
            if inherited == Category::Unresolved(UnresolvedReason::UnknownFlag) {
                unknown_flag = Some(parent.flag.as_str());
            }
        }
        current = parent;
    };
    let asset = match outcome {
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
    };
    WalkOutcome {
        asset,
        by_rule,
        missing_parent_flag,
        unknown_flag,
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

    const MISSING_STRUCTURE: u64 = 1_048_286_371_646;

    #[test]
    fn hangar_item_under_a_missing_parent_roots_at_that_structure() {
        let stack = row(2, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 40);
        let resolved = resolve(&[stack]);
        assert_eq!(resolved[0].root_location_id, MISSING_STRUCTURE);
        assert_eq!(resolved[0].root_kind, RootKind::Other);
        assert_eq!(resolved[0].category, Category::Eligible);
        assert_eq!(resolved[0].quantity, 40);
    }

    const SHIP: u32 = 6;
    const MODULE: u32 = 7;
    const BLUEPRINT: u32 = 9;
    const CELESTIAL: u32 = 2;

    fn typed(mut row: AssetRow, type_id: u32) -> AssetRow {
        row.type_id = TypeId::new(type_id);
        row.singleton = true;
        row
    }

    fn categories(pairs: &[(u32, u32)]) -> HashMap<TypeId, u32> {
        pairs.iter().map(|(t, c)| (TypeId::new(*t), *c)).collect()
    }

    fn category_of(rows: &[AssetRow], types: &HashMap<TypeId, u32>, item: u64) -> Category {
        let (resolved, _) = resolve_counted_with(rows, types);
        by_item(&resolved, item).category
    }

    #[test]
    fn loose_module_and_blueprint_in_a_hangar_are_eligible() {
        let types = categories(&[(100, MODULE), (200, BLUEPRINT)]);
        let rows = [
            typed(row(1, JITA, LocationKind::Station, "Hangar", 1), 100),
            typed(row(2, JITA, LocationKind::Station, "Hangar", 1), 200),
        ];
        assert_eq!(category_of(&rows, &types, 1), Category::Eligible);
        assert_eq!(category_of(&rows, &types, 2), Category::Eligible);
    }

    #[test]
    fn ships_containers_and_unknown_types_stay_assembled() {
        let types = categories(&[(300, SHIP), (400, CELESTIAL)]);
        let rows = [
            typed(row(1, JITA, LocationKind::Station, "Hangar", 1), 300),
            typed(row(2, JITA, LocationKind::Station, "Hangar", 1), 400),
            // Not in the map at all: an unknown type is never assumed usable.
            typed(row(3, JITA, LocationKind::Station, "Hangar", 1), 999),
        ];
        for item in 1..=3 {
            assert_eq!(category_of(&rows, &types, item), Category::Assembled);
        }
    }

    #[test]
    fn without_categories_every_singleton_stays_assembled() {
        let rows = [typed(row(1, JITA, LocationKind::Station, "Hangar", 1), 100)];
        assert_eq!(resolve(&rows)[0].category, Category::Assembled);
    }

    #[test]
    fn the_flag_still_decides_for_a_module_that_is_fitted_or_in_a_hold() {
        let types = categories(&[(100, MODULE), (300, SHIP)]);
        let rows = [
            typed(row(1, JITA, LocationKind::Station, "Hangar", 1), 300),
            typed(row(2, 1, LocationKind::Item, "HiSlot0", 1), 100),
            typed(row(3, 1, LocationKind::Item, "Cargo", 1), 100),
            typed(row(4, JITA, LocationKind::Station, "Deliveries", 1), 100),
        ];
        assert_eq!(category_of(&rows, &types, 2), Category::Fitted);
        assert_eq!(category_of(&rows, &types, 3), Category::Hold);
        assert_eq!(category_of(&rows, &types, 4), Category::NonTransferable);
    }

    #[test]
    fn a_loose_module_inside_a_container_follows_the_container() {
        let types = categories(&[(100, MODULE), (400, CELESTIAL)]);
        let rows = [
            typed(row(1, JITA, LocationKind::Station, "Hangar", 1), 400),
            typed(row(2, 1, LocationKind::Item, "Unlocked", 1), 100),
        ];
        assert_eq!(category_of(&rows, &types, 1), Category::Assembled);
        assert_eq!(category_of(&rows, &types, 2), Category::Eligible);
    }

    #[test]
    fn a_loose_module_in_a_structure_hangar_is_eligible() {
        let types = categories(&[(100, MODULE)]);
        let rows = [typed(
            row(1, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 1),
            100,
        )];
        assert_eq!(category_of(&rows, &types, 1), Category::Eligible);
    }

    #[test]
    fn singleton_hangar_item_under_a_missing_parent_is_assembled() {
        let mut ship = row(2, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 1);
        ship.singleton = true;
        let resolved = resolve(&[ship]);
        assert_eq!(resolved[0].root_kind, RootKind::Other);
        assert_eq!(resolved[0].root_location_id, MISSING_STRUCTURE);
        assert_eq!(resolved[0].category, Category::Assembled);
    }

    #[test]
    fn container_contents_in_a_missing_parent_hangar_share_its_root() {
        let mut can = row(1, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 1);
        can.singleton = true;
        let ore = row(2, 1, LocationKind::Item, "Unlocked", 500);
        let resolved = resolve(&[can, ore]);
        let ore = by_item(&resolved, 2);
        assert_eq!(ore.root_location_id, MISSING_STRUCTURE);
        assert_eq!(ore.root_kind, RootKind::Other);
        assert_eq!(ore.category, Category::Eligible);
    }

    #[test]
    fn contents_of_a_hull_in_a_missing_parent_hangar_keep_their_restriction() {
        let mut ship = row(1, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 1);
        ship.singleton = true;
        let ore = row(2, 1, LocationKind::Item, "Cargo", 9);
        let resolved = resolve(&[ship, ore]);
        assert_eq!(by_item(&resolved, 2).category, Category::Hold);
        assert_eq!(by_item(&resolved, 2).root_kind, RootKind::Other);
    }

    #[test]
    fn other_flags_under_a_missing_parent_stay_unresolved() {
        for flag in [
            "Cargo",
            "DroneBay",
            "HiSlot0",
            "Deliveries",
            "AssetSafety",
            "Unlocked",
            "Locked",
            "SomethingNew",
        ] {
            let stack = row(2, MISSING_STRUCTURE, LocationKind::Item, flag, 5);
            let resolved = resolve(&[stack]);
            assert_eq!(
                resolved[0].category,
                Category::Unresolved(UnresolvedReason::MissingParent),
                "flag {flag}"
            );
            assert_eq!(resolved[0].root_kind, RootKind::Missing, "flag {flag}");
            assert_eq!(resolved[0].root_location_id, MISSING_STRUCTURE);
        }
    }

    #[test]
    fn content_of_a_container_whose_own_parent_is_missing_stays_unresolved() {
        // The container's flag is Unlocked, so nothing says the missing parent is a hangar.
        let can = row(1, MISSING_STRUCTURE, LocationKind::Item, "Unlocked", 1);
        let ore = row(2, 1, LocationKind::Item, "Hangar", 5);
        let resolved = resolve(&[can, ore]);
        assert_eq!(
            by_item(&resolved, 2).category,
            Category::Unresolved(UnresolvedReason::MissingParent)
        );
    }

    #[test]
    fn unresolved_rows_join_the_group_of_a_structure_accepted_at_the_same_id() {
        // One id must not be two places: the stock page keys lines by location and type.
        let rows = [
            row(1, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 3),
            row(2, MISSING_STRUCTURE, LocationKind::Item, "Cargo", 4),
        ];
        let groups = group(&resolve(&rows));
        assert_eq!(groups.len(), 1);
        assert_eq!(groups[0].root_kind, RootKind::Other);
        assert_eq!((groups[0].eligible, groups[0].unresolved), (3, 4));
    }

    #[test]
    fn explicit_other_roots_are_not_counted_as_structure_rule_hits() {
        let mut can = row(1, STRUCTURE, LocationKind::Other, "Hangar", 1);
        can.singleton = true;
        let ore = row(2, 1, LocationKind::Item, "Unlocked", 5);
        let (resolved, stats) = resolve_counted(&[can, ore]);
        assert_eq!(by_item(&resolved, 2).root_kind, RootKind::Other);
        assert_eq!(stats, ResolveStats::default());
    }

    #[test]
    fn an_orphan_alone_keeps_the_missing_root_kind() {
        let rows = [row(2, MISSING_STRUCTURE, LocationKind::Item, "Cargo", 4)];
        assert_eq!(resolve(&rows)[0].root_kind, RootKind::Missing);
    }

    #[test]
    fn ship_in_space_with_autofit_and_its_fittings_are_not_unresolved() {
        const WORMHOLE: u64 = 31_001_743;
        let mut ship = row(1, WORMHOLE, LocationKind::SolarSystem, "AutoFit", 1);
        ship.singleton = true;
        let gun = row(2, 1, LocationKind::Item, "HiSlot0", 2);
        let rig = row(3, 1, LocationKind::Item, "RigSlot0", 1);
        let ore = row(4, 1, LocationKind::Item, "Cargo", 50);
        let can_item = row(5, 1, LocationKind::Item, "Unlocked", 10);
        let (resolved, stats) = resolve_counted(&[ship, gun, rig, ore, can_item]);
        for item in &resolved {
            assert_eq!(item.root_location_id, WORMHOLE);
            assert_eq!(item.root_kind, RootKind::SolarSystem);
            assert_eq!(item.category, Category::NonTransferable);
        }
        assert_eq!(stats.unknown_flag, 0);
        assert!(stats.unknown_flags.is_empty());
    }

    #[test]
    fn counted_resolution_reports_missing_parent_and_unknown_flags() {
        let rows = [
            row(1, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 3),
            row(2, MISSING_STRUCTURE, LocationKind::Item, "Deliveries", 4),
            row(3, JITA, LocationKind::Station, "BrandNewFlag", 5),
        ];
        let (resolved, stats) = resolve_counted(&rows);
        assert_eq!(resolved, resolve(&rows));
        assert_eq!(stats.structure_roots, 1);
        assert_eq!(stats.missing_parent, 1);
        assert_eq!(stats.unknown_flag, 1);
        assert_eq!(
            stats.missing_parent_flags,
            BTreeMap::from([("Deliveries".to_owned(), 1)])
        );
        assert_eq!(
            stats.unknown_flags,
            BTreeMap::from([("BrandNewFlag".to_owned(), 1)])
        );
    }

    #[test]
    fn counted_resolution_reports_both_outcomes() {
        let rows = [
            row(1, MISSING_STRUCTURE, LocationKind::Item, "Hangar", 3),
            row(2, MISSING_STRUCTURE, LocationKind::Item, "Cargo", 4),
            row(3, JITA, LocationKind::Station, "Hangar", 5),
        ];
        let (resolved, stats) = resolve_counted(&rows);
        assert_eq!(resolved, resolve(&rows));
        assert_eq!(
            stats,
            ResolveStats {
                structure_roots: 1,
                missing_parent: 1,
                unknown_flag: 0,
                missing_parent_flags: BTreeMap::from([("Cargo".to_owned(), 1)]),
                unknown_flags: BTreeMap::new(),
            }
        );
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
        fn only_a_hangar_last_hop_is_ever_trusted_under_a_missing_parent(rows in arb_rows()) {
            let ids: std::collections::HashSet<u64> = rows.iter().map(|r| r.item_id).collect();
            let resolved = resolve(&rows);
            for (row, res) in rows.iter().zip(&resolved) {
                if res.root_kind == RootKind::Other
                    && res.root_location_id != JITA
                    && !matches!(res.category, Category::Unresolved(_))
                {
                    // Rooted at an id outside the snapshot: the chain must end in a Hangar item.
                    prop_assert!(!ids.contains(&res.root_location_id));
                    let mut cur = row;
                    let mut hops = 0;
                    while ids.contains(&cur.location_id) && hops <= MAX_DEPTH {
                        cur = rows.iter().find(|r| r.item_id == cur.location_id).unwrap();
                        hops += 1;
                    }
                    prop_assert_eq!(cur.location_id, res.root_location_id);
                    prop_assert_eq!(cur.flag.as_str(), "Hangar");
                }
                if matches!(res.category, Category::Eligible | Category::Assembled)
                    && !ids.contains(&row.location_id)
                    && row.location_kind == LocationKind::Item
                {
                    prop_assert_eq!(row.flag.as_str(), "Hangar");
                }
            }
        }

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
