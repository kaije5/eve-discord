//! Observed colony layout and the versioned static recipe data. No ESI, SQL or Discord types.

use std::collections::HashMap;

use kernel::{EveCharacterId, TypeId, UnixMillis};
use serde::Deserialize;

/// One colony as ESI reported it: what is built and what is routed where. Nothing here is a
/// forecast.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Layout {
    pub character: EveCharacterId,
    pub planet_id: u64,
    pub planet_type: String,
    pub solar_system_id: u64,
    pub upgrade_level: u8,
    /// ESI's `last_update` for the colony.
    pub last_update: UnixMillis,
    pub pins: Vec<Pin>,
    pub routes: Vec<Route>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Pin {
    pub pin_id: u64,
    pub type_id: TypeId,
    pub role: Role,
    /// Observed contents; `None` when ESI sent none for the pin.
    pub contents: Option<Vec<(TypeId, u64)>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Role {
    Extractor(Extractor),
    /// `schematic_id` is `None` while the factory has no recipe set.
    Factory {
        schematic_id: Option<u32>,
    },
    Other,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Extractor {
    pub product: Option<TypeId>,
    pub cycle_secs: u64,
    pub qty_per_cycle: u64,
    pub heads: u32,
    pub install: Option<UnixMillis>,
    pub expiry: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Route {
    pub route_id: u64,
    pub source: u64,
    pub destination: u64,
    pub content_type: TypeId,
    /// A transfer batch, not units per cycle.
    pub quantity: u64,
}

/// What a factory consumes and makes in one cycle.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Recipe {
    pub cycle_secs: u64,
    pub inputs: Vec<(TypeId, u64)>,
    pub output: (TypeId, u64),
}

/// Versioned recipe data derived from the SDE. Empty when the operator supplied none: a missing
/// recipe is a state ("unknown"), never invented data.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct SchematicBook {
    version: String,
    recipes: HashMap<u32, Recipe>,
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum BookError {
    #[error("the schematics file is not valid")]
    Invalid,
}

#[derive(Deserialize)]
struct RawBook {
    version: String,
    schematics: Vec<RawSchematic>,
}

#[derive(Deserialize)]
struct RawSchematic {
    schematic_id: u32,
    cycle_secs: u64,
    inputs: Vec<RawStack>,
    output: RawStack,
}

#[derive(Deserialize)]
struct RawStack {
    type_id: u32,
    quantity: u64,
}

impl SchematicBook {
    /// Reads the JSON format `{"version": "...", "schematics": [{"schematic_id", "cycle_secs",
    /// "inputs": [{"type_id", "quantity"}], "output": {"type_id", "quantity"}}]}`. A duplicate id,
    /// a zero cycle or a zero quantity is rejected: guessing would forecast wrong numbers.
    pub fn from_json(text: &str) -> Result<Self, BookError> {
        let raw: RawBook = serde_json::from_str(text).map_err(|_| BookError::Invalid)?;
        if raw.version.trim().is_empty() {
            return Err(BookError::Invalid);
        }
        let mut recipes = HashMap::new();
        for s in raw.schematics {
            let valid = s.cycle_secs > 0
                && s.output.quantity > 0
                && !s.inputs.is_empty()
                && s.inputs.iter().all(|i| i.quantity > 0);
            if !valid {
                return Err(BookError::Invalid);
            }
            let recipe = Recipe {
                cycle_secs: s.cycle_secs,
                inputs: s
                    .inputs
                    .iter()
                    .map(|i| (TypeId::new(i.type_id), i.quantity))
                    .collect(),
                output: (TypeId::new(s.output.type_id), s.output.quantity),
            };
            if recipes.insert(s.schematic_id, recipe).is_some() {
                return Err(BookError::Invalid);
            }
        }
        Ok(Self {
            version: raw.version,
            recipes,
        })
    }

    #[must_use]
    pub fn version(&self) -> &str {
        &self.version
    }

    #[must_use]
    pub fn recipe(&self, schematic_id: u32) -> Option<&Recipe> {
        self.recipes.get(&schematic_id)
    }

    #[must_use]
    pub fn len(&self) -> usize {
        self.recipes.len()
    }

    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.recipes.is_empty()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const GOOD: &str = r#"{"version":"v1","schematics":[{"schematic_id":1,"cycle_secs":1800,
        "inputs":[{"type_id":100,"quantity":3000}],"output":{"type_id":200,"quantity":20}}]}"#;

    #[test]
    fn book_reads_the_documented_format() {
        let book = SchematicBook::from_json(GOOD).unwrap();
        assert_eq!(book.version(), "v1");
        let r = book.recipe(1).unwrap();
        assert_eq!(r.cycle_secs, 1800);
        assert_eq!(r.output, (TypeId::new(200), 20));
        assert!(book.recipe(2).is_none());
    }

    #[test]
    fn book_rejects_guessable_garbage() {
        for bad in [
            "not json",
            r#"{"version":"","schematics":[]}"#,
            &GOOD.replace("1800", "0"),
            &GOOD.replace("3000", "0"),
            &GOOD.replace(r#""quantity":20"#, r#""quantity":0"#),
            &GOOD.replace(
                r#""inputs":[{"type_id":100,"quantity":3000}]"#,
                r#""inputs":[]"#,
            ),
        ] {
            assert_eq!(SchematicBook::from_json(bad), Err(BookError::Invalid));
        }
    }

    #[test]
    fn book_rejects_a_duplicate_schematic() {
        let one = GOOD
            .split_once("\"schematics\":[")
            .map(|(_, rest)| rest.trim_end_matches("]}"))
            .unwrap();
        let dup = format!(r#"{{"version":"v1","schematics":[{one},{one}]}}"#);
        assert_eq!(SchematicBook::from_json(&dup), Err(BookError::Invalid));
    }

    #[test]
    fn default_book_is_empty() {
        assert!(SchematicBook::default().is_empty());
    }
}
