//! What the colonies module tells the Today page (L02, ADR 0039): extractor programs that end
//! within a day or already ended, and colony conditions the pilot can fix. Items are derived from
//! the current layouts, so an extractor that a sync shows restarted simply stops being listed.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, Clock, ColoniesConsole, ColoniesOverview,
    ColonyError, ColonyFlag, UnixMillis, WorkspaceId,
};

/// An extractor is shown from this long before its program ends.
const HORIZON_MS: i64 = 24 * 3_600_000;
const LINK: &str = "/app/colonies";

/// Colonies' [`AttentionSource`], over the module's own console.
pub struct ColoniesAttention {
    console: Arc<dyn ColoniesConsole>,
    clock: Arc<dyn Clock>,
}

impl ColoniesAttention {
    #[must_use]
    pub fn new(console: Arc<dyn ColoniesConsole>, clock: Arc<dyn Clock>) -> Self {
        Self { console, clock }
    }
}

impl AttentionSource for ColoniesAttention {
    fn module(&self) -> &'static str {
        "colonies"
    }

    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            match self.console.overview(w).await {
                Ok(overview) => Ok(attention_items(&overview, self.clock.now())),
                Err(ColonyError::Disabled) => Err(AttentionError::Disabled),
                Err(_) => Err(AttentionError::Unavailable),
            }
        })
    }
}

fn flag_sentence(flag: ColonyFlag) -> Option<&'static str> {
    match flag {
        ColonyFlag::UnroutedExtractor => {
            Some("An extractor has no route out, so its output goes nowhere.")
        }
        ColonyFlag::MissingInput(_) => Some("A factory is missing an input."),
        ColonyFlag::StaleLayout => Some("The layout is out of date; the next sync refreshes it."),
        // Model limits the pilot cannot act on, and an expiry the extractor item already shows.
        ColonyFlag::UnknownRecipe | ColonyFlag::StorageUncertain | ColonyFlag::ExtractorExpired => {
            None
        }
    }
}

/// The items for one workspace's colonies at `now`.
/// A bounded fingerprint of the sorted flags: the full list can hold one entry per missing input
/// type and would not fit the 200-character evidence column.
fn flags_fingerprint(words: &[(ColonyFlag, &'static str)]) -> String {
    // FNV-1a over the debug text: unlike `DefaultHasher` it never changes between toolchains, so
    // a stored snooze keeps matching after an upgrade.
    let mut hash: u64 = 0xcbf2_9ce4_8422_2325;
    for (flag, _) in words {
        for byte in format!("{flag:?};").bytes() {
            hash ^= u64::from(byte);
            hash = hash.wrapping_mul(0x0100_0000_01b3);
        }
    }
    format!("flags={}:{hash:016x}", words.len())
}

pub(crate) fn attention_items(overview: &ColoniesOverview, now: UnixMillis) -> Vec<AttentionItem> {
    let mut items = Vec::new();
    for colony in &overview.colonies {
        let place = format!("{}:{}", colony.character.get(), colony.planet_id);
        for pin in &colony.pins {
            let Some(expiry) = pin.expiry else { continue };
            if expiry.as_i64() > now.as_i64().saturating_add(HORIZON_MS) {
                continue;
            }
            let ended = expiry.as_i64() <= now.as_i64();
            items.push(AttentionItem {
                key: format!("colonies:extractor:{place}:{}", pin.pin_id),
                source: "colonies",
                band: Band::NeedsNow,
                rank: 0,
                due: Some(expiry),
                title: if ended {
                    format!("An extractor on a {} planet has stopped", colony.planet_type)
                } else {
                    format!("An extractor on a {} planet stops soon", colony.planet_type)
                },
                detail: Some(
                    "Restart its program in game. This clears itself after the next colony sync shows it running."
                        .to_owned(),
                ),
                link: LINK.to_owned(),
                observed_at: Some(colony.observed_at),
                evidence: format!("expiry={};{}", expiry.as_i64(), if ended { "ended" } else { "ending" }),
            });
        }
        let mut words: Vec<(ColonyFlag, &'static str)> = colony
            .flags
            .iter()
            .filter_map(|f| flag_sentence(*f).map(|s| (*f, s)))
            .collect();
        words.sort();
        if !words.is_empty() {
            let mut sentences: Vec<&str> = words.iter().map(|(_, s)| *s).collect();
            sentences.dedup();
            items.push(AttentionItem {
                key: format!("colonies:flags:{place}"),
                source: "colonies",
                band: Band::WorthALook,
                rank: 5,
                due: None,
                title: format!("A colony on a {} planet needs a look", colony.planet_type),
                detail: Some(sentences.join(" ")),
                link: LINK.to_owned(),
                observed_at: Some(colony.observed_at),
                evidence: flags_fingerprint(&words),
            });
        }
    }
    items
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::{ColonyFlag, ColonyView, EveCharacterId, PinView, TypeId};

    const NOW: UnixMillis = UnixMillis(1_800_000_000_000);
    const HOUR: i64 = 3_600_000;

    fn colony(expiry: Option<i64>, flags: Vec<ColonyFlag>) -> ColonyView {
        ColonyView {
            character: EveCharacterId::new(2_112_625_428),
            planet_id: 40_000_001,
            planet_type: "barren".into(),
            last_update: UnixMillis(NOW.0 - HOUR),
            observed_at: UnixMillis(NOW.0 - HOUR),
            pins: vec![PinView {
                pin_id: 1,
                type_id: TypeId::new(2848),
                expiry: expiry.map(|e| UnixMillis(NOW.0 + e)),
                contents: None,
            }],
            flags,
            expected: vec![],
        }
    }

    fn overview(colony: ColonyView) -> ColoniesOverview {
        ColoniesOverview {
            colonies: vec![colony],
            pickups: vec![],
        }
    }

    #[test]
    fn extractor_ending_within_a_day_needs_you_now_with_due_and_link() {
        let items = attention_items(&overview(colony(Some(2 * HOUR), vec![])), NOW);
        assert_eq!(items.len(), 1);
        let i = &items[0];
        assert_eq!(i.band, Band::NeedsNow);
        assert_eq!(i.source, "colonies");
        assert_eq!(i.due, Some(UnixMillis(NOW.0 + 2 * HOUR)));
        assert_eq!(i.link, "/app/colonies");
        assert!(i.key.starts_with("colonies:extractor:"));
        assert_eq!(i.observed_at, Some(UnixMillis(NOW.0 - HOUR)));
    }

    #[test]
    fn extractor_beyond_the_horizon_has_no_item() {
        assert!(attention_items(&overview(colony(Some(30 * HOUR), vec![])), NOW).is_empty());
        assert!(attention_items(&overview(colony(None, vec![])), NOW).is_empty());
    }

    #[test]
    fn expired_extractor_stays_with_new_evidence_until_a_sync_shows_a_restart() {
        let ending = attention_items(&overview(colony(Some(HOUR), vec![])), NOW);
        let expired = attention_items(&overview(colony(Some(-HOUR), vec![])), NOW);
        assert_eq!(expired.len(), 1);
        assert_eq!(expired[0].key, ending[0].key);
        assert_ne!(expired[0].evidence, ending[0].evidence);
        // The proof: a sync shows the extractor restarted days ahead and the item is gone.
        let restarted = attention_items(&overview(colony(Some(72 * HOUR), vec![])), NOW);
        assert!(restarted.is_empty());
    }

    #[test]
    fn unrouted_extractor_and_missing_input_are_worth_a_look() {
        let flags = vec![
            ColonyFlag::UnroutedExtractor,
            ColonyFlag::MissingInput(TypeId::new(9)),
        ];
        let items = attention_items(&overview(colony(None, flags)), NOW);
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].band, Band::WorthALook);
        assert!(items[0].key.starts_with("colonies:flags:"));
    }

    #[test]
    fn flags_the_pilot_cannot_act_on_are_not_items() {
        let flags = vec![
            ColonyFlag::StorageUncertain,
            ColonyFlag::UnknownRecipe,
            ColonyFlag::ExtractorExpired,
        ];
        assert!(attention_items(&overview(colony(None, flags)), NOW).is_empty());
    }

    #[test]
    fn stale_layout_is_worth_a_look() {
        let items = attention_items(&overview(colony(None, vec![ColonyFlag::StaleLayout])), NOW);
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].band, Band::WorthALook);
    }

    #[test]
    fn evidence_stays_short_however_many_distinct_inputs_are_missing() {
        let flags: Vec<ColonyFlag> = (0..200)
            .map(|t| ColonyFlag::MissingInput(TypeId::new(2_000 + t)))
            .collect();
        let items = attention_items(&overview(colony(None, flags.clone())), NOW);
        assert_eq!(items.len(), 1);
        assert!(items[0].evidence.len() <= 64, "{}", items[0].evidence);
        // Same flags in a different order are the same evidence; a different set is not.
        let mut reversed = flags.clone();
        reversed.reverse();
        let again = attention_items(&overview(colony(None, reversed)), NOW);
        assert_eq!(items[0].evidence, again[0].evidence);
        let fewer = attention_items(&overview(colony(None, flags[1..].to_vec())), NOW);
        assert_ne!(items[0].evidence, fewer[0].evidence);
    }
}
