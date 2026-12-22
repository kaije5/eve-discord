//! Pure colony rules: forecasts, flags and reminder timing. No SQL, ESI or Discord types.
//! Every derived number is `Assumed` and says why; nothing here reads or writes stock.

use std::collections::BTreeSet;
use std::time::Duration;

use kernel::{ColonyFlag, ExpectedKind, TypeId, UnixMillis};

use crate::model::{Layout, Role, SchematicBook};

/// A forecast before it is attached to a character and layout time.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Forecast {
    pub pin_id: u64,
    pub type_id: TypeId,
    pub kind: ExpectedKind,
    pub amount: u64,
    pub until: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct Analysis {
    pub flags: Vec<ColonyFlag>,
    pub forecasts: Vec<Forecast>,
}

/// Reminder lead times, tightest last. A reminder is unique per extractor, expiry and lead.
pub const REMINDER_LEADS: [Duration; 2] = [Duration::from_secs(86_400), Duration::from_secs(7_200)];

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReminderState {
    NotYet,
    Due,
    /// Too late for this lead: the extractor expired or a tighter reminder covers it.
    Lapsed,
}

/// Derives flags and forecasts from one observed layout at `now`.
///
/// Assumptions, all `Assumed` in every view: an extractor yields its observed `qty_per_cycle` every
/// cycle until it expires (real yield decays); a factory makes whole cycles only from inputs
/// already inside it, and inflow is not simulated; storage capacity is not modeled.
#[must_use]
pub fn analyze(
    layout: &Layout,
    book: &SchematicBook,
    now: UnixMillis,
    stale_after: Duration,
) -> Analysis {
    let mut flags = BTreeSet::new();
    let mut forecasts = Vec::new();

    let age = now.as_i64().saturating_sub(layout.last_update.as_i64());
    if age > i64::try_from(stale_after.as_millis()).unwrap_or(i64::MAX) {
        flags.insert(ColonyFlag::StaleLayout);
    }

    for pin in &layout.pins {
        match &pin.role {
            Role::Extractor(e) => {
                if !layout.routes.iter().any(|r| r.source == pin.pin_id) {
                    flags.insert(ColonyFlag::UnroutedExtractor);
                }
                let Some(expiry) = e.expiry else { continue };
                if expiry <= now {
                    flags.insert(ColonyFlag::ExtractorExpired);
                    continue;
                }
                let (Some(product), Some(cycle_ms)) = (
                    e.product,
                    e.cycle_secs.checked_mul(1_000).filter(|c| *c > 0),
                ) else {
                    continue;
                };
                let left = u64::try_from(expiry.as_i64().saturating_sub(now.as_i64())).unwrap_or(0);
                let amount = (left / cycle_ms).saturating_mul(e.qty_per_cycle);
                if amount > 0 {
                    forecasts.push(Forecast {
                        pin_id: pin.pin_id,
                        type_id: product,
                        kind: ExpectedKind::Extraction,
                        amount,
                        until: Some(expiry),
                    });
                }
            }
            Role::Factory {
                schematic_id: Some(id),
            } => {
                let Some(recipe) = book.recipe(*id) else {
                    flags.insert(ColonyFlag::UnknownRecipe);
                    continue;
                };
                for (input, _) in &recipe.inputs {
                    let routed = layout
                        .routes
                        .iter()
                        .any(|r| r.destination == pin.pin_id && r.content_type == *input);
                    if !routed {
                        flags.insert(ColonyFlag::MissingInput(*input));
                    }
                }
                let Some(contents) = &pin.contents else {
                    continue;
                };
                let cycles = recipe
                    .inputs
                    .iter()
                    .map(|(ty, need)| {
                        let have: u64 = contents
                            .iter()
                            .filter(|(c, _)| c == ty)
                            .map(|(_, n)| *n)
                            .sum();
                        have / need
                    })
                    .min()
                    .unwrap_or(0);
                let amount = cycles.saturating_mul(recipe.output.1);
                if amount > 0 {
                    forecasts.push(Forecast {
                        pin_id: pin.pin_id,
                        type_id: recipe.output.0,
                        kind: ExpectedKind::Production,
                        amount,
                        until: None,
                    });
                }
            }
            Role::Factory { schematic_id: None } | Role::Other => {}
        }
    }

    // Storage is uncertain when something is routed into a pin whose contents were not observed.
    let unobserved = |id: u64| {
        layout
            .pins
            .iter()
            .any(|p| p.pin_id == id && matches!(p.role, Role::Other) && p.contents.is_none())
    };
    if layout.routes.iter().any(|r| unobserved(r.destination)) {
        flags.insert(ColonyFlag::StorageUncertain);
    }

    Analysis {
        flags: flags.into_iter().collect(),
        forecasts,
    }
}

/// Where a reminder with `lead` stands for an extractor that expires at `expiry`. The longer lead
/// lapses once the tighter one's window has begun, so one expiry never produces two messages at
/// once; nothing is due at or after expiry.
#[must_use]
pub fn reminder_state(lead: Duration, expiry: UnixMillis, now: UnixMillis) -> ReminderState {
    let left = expiry.as_i64().saturating_sub(now.as_i64());
    if left <= 0 {
        return ReminderState::Lapsed;
    }
    let ms = |d: Duration| i64::try_from(d.as_millis()).unwrap_or(i64::MAX);
    let tightest = REMINDER_LEADS[REMINDER_LEADS.len() - 1];
    if left > ms(lead) {
        ReminderState::NotYet
    } else if lead != tightest && left <= ms(tightest) {
        ReminderState::Lapsed
    } else {
        ReminderState::Due
    }
}

#[cfg(test)]
mod tests {
    use kernel::EveCharacterId;

    use super::*;
    use crate::model::{Extractor, Pin, Role, Route};

    const NOW: UnixMillis = UnixMillis(1_000_000_000);
    const HOUR: i64 = 3_600_000;
    const STALE: Duration = Duration::from_secs(6 * 3_600);

    const ORE_ID: u32 = 2268;
    const OUT_ID: u32 = 2389;

    fn t(id: u32) -> TypeId {
        TypeId::new(id)
    }

    fn ore() -> TypeId {
        t(ORE_ID)
    }

    fn out() -> TypeId {
        t(OUT_ID)
    }

    fn at(offset_ms: i64) -> UnixMillis {
        UnixMillis(NOW.as_i64() + offset_ms)
    }

    fn extractor(pin_id: u64, expiry: Option<UnixMillis>) -> Pin {
        Pin {
            pin_id,
            type_id: t(1),
            role: Role::Extractor(Extractor {
                product: Some(ore()),
                cycle_secs: 1800,
                qty_per_cycle: 100,
                heads: 4,
                install: Some(at(-HOUR)),
                expiry,
            }),
            contents: None,
        }
    }

    fn storage(pin_id: u64, contents: Option<Vec<(TypeId, u64)>>) -> Pin {
        Pin {
            pin_id,
            type_id: t(2),
            role: Role::Other,
            contents,
        }
    }

    fn factory(pin_id: u64, schematic: Option<u32>, contents: Option<Vec<(TypeId, u64)>>) -> Pin {
        Pin {
            pin_id,
            type_id: t(3),
            role: Role::Factory {
                schematic_id: schematic,
            },
            contents,
        }
    }

    fn route(id: u64, source: u64, destination: u64, ty: TypeId) -> Route {
        Route {
            route_id: id,
            source,
            destination,
            content_type: ty,
            quantity: 5,
        }
    }

    fn layout(pins: Vec<Pin>, routes: Vec<Route>, last_update: UnixMillis) -> Layout {
        Layout {
            character: EveCharacterId::new(1),
            planet_id: 40_000_001,
            planet_type: "barren".into(),
            solar_system_id: 30_000_001,
            upgrade_level: 4,
            last_update,
            pins,
            routes,
        }
    }

    fn book() -> SchematicBook {
        SchematicBook::from_json(
            r#"{"version":"t","schematics":[{"schematic_id":1,"cycle_secs":1800,
            "inputs":[{"type_id":100,"quantity":10},{"type_id":101,"quantity":20}],
            "output":{"type_id":2389,"quantity":5}}]}"#,
        )
        .unwrap()
    }

    #[test]
    fn extractor_forecast_counts_whole_cycles_before_expiry() {
        // 2h30m left, 30 min cycles: 5 whole cycles of 100.
        let l = layout(
            vec![
                extractor(1, Some(at(2 * HOUR + HOUR / 2))),
                storage(2, Some(vec![])),
            ],
            vec![route(1, 1, 2, ore())],
            at(-1000),
        );
        let a = analyze(&l, &SchematicBook::default(), NOW, STALE);
        assert_eq!(
            a.forecasts,
            vec![Forecast {
                pin_id: 1,
                type_id: ore(),
                kind: ExpectedKind::Extraction,
                amount: 500,
                until: Some(at(2 * HOUR + HOUR / 2)),
            }]
        );
        assert!(!a.flags.contains(&ColonyFlag::ExtractorExpired));
    }

    #[test]
    fn partial_last_cycle_is_not_counted() {
        let l = layout(
            vec![extractor(1, Some(at(1_799_000))), storage(2, Some(vec![]))],
            vec![route(1, 1, 2, ore())],
            at(-1000),
        );
        assert!(analyze(&l, &SchematicBook::default(), NOW, STALE)
            .forecasts
            .is_empty());
    }

    #[test]
    fn expired_extractor_forecasts_nothing() {
        let l = layout(
            vec![extractor(1, Some(at(-1))), storage(2, Some(vec![]))],
            vec![route(1, 1, 2, ore())],
            at(-1000),
        );
        let a = analyze(&l, &SchematicBook::default(), NOW, STALE);
        assert!(a.forecasts.is_empty());
        assert!(a.flags.contains(&ColonyFlag::ExtractorExpired));
    }

    #[test]
    fn unrouted_extractor_is_flagged() {
        let l = layout(vec![extractor(1, Some(at(3 * HOUR)))], vec![], at(-1000));
        let a = analyze(&l, &SchematicBook::default(), NOW, STALE);
        assert!(a.flags.contains(&ColonyFlag::UnroutedExtractor));
    }

    #[test]
    fn storage_without_contents_is_uncertain() {
        let l = layout(
            vec![extractor(1, Some(at(3 * HOUR))), storage(2, None)],
            vec![route(1, 1, 2, ore())],
            at(-1000),
        );
        let a = analyze(&l, &SchematicBook::default(), NOW, STALE);
        assert!(a.flags.contains(&ColonyFlag::StorageUncertain));
    }

    #[test]
    fn observed_storage_is_not_uncertain() {
        let l = layout(
            vec![extractor(1, Some(at(3 * HOUR))), storage(2, Some(vec![]))],
            vec![route(1, 1, 2, ore())],
            at(-1000),
        );
        let a = analyze(&l, &SchematicBook::default(), NOW, STALE);
        assert!(!a.flags.contains(&ColonyFlag::StorageUncertain));
    }

    #[test]
    fn unknown_recipe_forecasts_nothing() {
        let l = layout(
            vec![factory(3, Some(999), Some(vec![(t(100), 1000)]))],
            vec![],
            at(-1000),
        );
        let a = analyze(&l, &book(), NOW, STALE);
        assert!(a.forecasts.is_empty());
        assert!(a.flags.contains(&ColonyFlag::UnknownRecipe));
    }

    #[test]
    fn empty_book_makes_every_recipe_unknown() {
        let l = layout(
            vec![factory(3, Some(1), Some(vec![(t(100), 1000)]))],
            vec![],
            at(-1000),
        );
        let a = analyze(&l, &SchematicBook::default(), NOW, STALE);
        assert!(a.flags.contains(&ColonyFlag::UnknownRecipe));
        assert!(a.forecasts.is_empty());
    }

    #[test]
    fn missing_recipe_input_is_flagged() {
        // Input 101 has no route into the factory.
        let l = layout(
            vec![
                storage(2, Some(vec![])),
                factory(3, Some(1), Some(vec![(t(100), 100), (t(101), 100)])),
            ],
            vec![route(1, 2, 3, t(100))],
            at(-1000),
        );
        let a = analyze(&l, &book(), NOW, STALE);
        assert!(a.flags.contains(&ColonyFlag::MissingInput(t(101))));
        assert!(!a.flags.contains(&ColonyFlag::MissingInput(t(100))));
    }

    #[test]
    fn factory_forecast_is_limited_to_inputs_already_inside() {
        // 100/10 = 10 cycles of input 100 but 40/20 = 2 cycles of input 101: 2 cycles * 5.
        let l = layout(
            vec![
                storage(2, Some(vec![])),
                factory(3, Some(1), Some(vec![(t(100), 100), (t(101), 40)])),
            ],
            vec![route(1, 2, 3, t(100)), route(2, 2, 3, t(101))],
            at(-1000),
        );
        let a = analyze(&l, &book(), NOW, STALE);
        assert_eq!(
            a.forecasts,
            vec![Forecast {
                pin_id: 3,
                type_id: out(),
                kind: ExpectedKind::Production,
                amount: 10,
                until: None,
            }]
        );
    }

    #[test]
    fn factory_with_unobserved_contents_forecasts_nothing() {
        let l = layout(
            vec![factory(3, Some(1), None)],
            vec![route(1, 2, 3, t(100)), route(2, 2, 3, t(101))],
            at(-1000),
        );
        assert!(analyze(&l, &book(), NOW, STALE).forecasts.is_empty());
    }

    #[test]
    fn stale_layout_is_flagged() {
        let old = at(-7 * HOUR);
        let l = layout(vec![], vec![], old);
        assert!(analyze(&l, &SchematicBook::default(), NOW, STALE)
            .flags
            .contains(&ColonyFlag::StaleLayout));
        let fresh = layout(vec![], vec![], at(-5 * HOUR));
        assert!(!analyze(&fresh, &SchematicBook::default(), NOW, STALE)
            .flags
            .contains(&ColonyFlag::StaleLayout));
    }

    #[test]
    fn reminder_leads_are_24h_and_2h() {
        assert_eq!(
            REMINDER_LEADS,
            [Duration::from_secs(86_400), Duration::from_secs(7_200)]
        );
    }

    #[test]
    fn reminder_state_follows_the_lead() {
        let h24 = REMINDER_LEADS[0];
        let h2 = REMINDER_LEADS[1];
        // 30h left: neither is due.
        assert_eq!(
            reminder_state(h24, at(30 * HOUR), NOW),
            ReminderState::NotYet
        );
        assert_eq!(
            reminder_state(h2, at(30 * HOUR), NOW),
            ReminderState::NotYet
        );
        // 10h left: the 24h one is due, the 2h one not yet.
        assert_eq!(reminder_state(h24, at(10 * HOUR), NOW), ReminderState::Due);
        assert_eq!(
            reminder_state(h2, at(10 * HOUR), NOW),
            ReminderState::NotYet
        );
        // 1h left: the 2h one is due; the 24h one lapsed, the tighter one covers it.
        assert_eq!(reminder_state(h2, at(HOUR), NOW), ReminderState::Due);
        assert_eq!(reminder_state(h24, at(HOUR), NOW), ReminderState::Lapsed);
        // Expired: nothing is due.
        assert_eq!(reminder_state(h2, at(-1), NOW), ReminderState::Lapsed);
        assert_eq!(reminder_state(h24, at(0), NOW), ReminderState::Lapsed);
    }
}
