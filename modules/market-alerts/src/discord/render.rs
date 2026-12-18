//! Turns alert data into reply text. Pure: no Discord types, so the wording is unit tested.

use kernel::{Freshness, NotificationPermission, PriceSide, Scope, UnixMillis};

use crate::domain::{Direction, Phase, Threshold};
use crate::model::{AlertSpec, Delivery, Status};
use crate::{format_isk, AlertId, AlertSummary};

/// Maximum entries per page. Long entries may fill the description sooner.
pub const PAGE_SIZE: usize = 8;

/// Bound each catalog label separately. A Unicode scalar takes at most two UTF-16 units.
fn label(name: &str) -> String {
    let mut chars = name.chars();
    let mut result: String = chars.by_ref().take(110).collect();
    if chars.next().is_some() {
        result.push('…');
    }
    result
}

/// Render the original crossing, even if the market has changed since evaluation.
#[must_use]
pub fn notification(
    event: &crate::AlertEvent,
    spec: &AlertSpec,
    item: &str,
    region: &str,
    location: Option<&str>,
) -> kernel::DirectMessage {
    let scope = scope_text(spec.scope, &label(region), location.map(label).as_deref());
    let observed = event.observed_at.as_i64().div_euclid(1000);
    let mut lines = vec![
        format!("Alert #{} · {scope}", event.alert.0),
        format!(
            "Observed {} price: **{}**",
            side(spec.side),
            format_isk(event.price)
        ),
        format!("Threshold: {}", threshold_text(&spec.threshold, spec.side)),
    ];
    if let Some(days) = spec.threshold.window_days() {
        if let Some(average) = event.baseline {
            lines.push(format!(
                "{days}-day regional average: {}",
                format_isk(average)
            ));
        }
        if let Some(deviation) = event.deviation {
            lines.push(format!("Deviation: {:+}%", deviation.normalize()));
        }
    }
    lines.push(format!("Observed <t:{observed}:F> (<t:{observed}:R>)"));
    if location_buy(spec.scope, spec.side) {
        lines.push(LOCATION_BUY_NOTE.into());
    }
    kernel::DirectMessage {
        nonce: None,
        actions: Vec::new(),
        title: format!("Market alert — {}", label(item)),
        body: lines.join("\n"),
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Reply {
    pub title: String,
    pub lines: Vec<String>,
}

fn side(side: PriceSide) -> &'static str {
    match side {
        PriceSide::Sell => "sell",
        PriceSide::Buy => "buy",
    }
}

fn direction(direction: Direction) -> &'static str {
    match direction {
        Direction::Above => "at or above",
        Direction::Below => "at or below",
    }
}

#[must_use]
pub fn threshold_text(threshold: &Threshold, price_side: PriceSide) -> String {
    match threshold {
        Threshold::Absolute {
            amount,
            direction: d,
        } => format!(
            "{} price {} {}",
            side(price_side),
            direction(*d),
            format_isk(*amount)
        ),
        Threshold::Percentage {
            amount,
            direction: d,
            days,
        } => format!(
            "{} price at least {}% {} the {days}-day regional average",
            side(price_side),
            amount.normalize(),
            match d {
                Direction::Above => "above",
                Direction::Below => "below",
            }
        ),
    }
}

/// Scope as stated in every list entry and notification (design section 6).
#[must_use]
pub fn scope_text(scope: Scope, region: &str, location: Option<&str>) -> String {
    match scope {
        Scope::Region => format!("all orders in {region}"),
        Scope::NpcStations => format!("NPC stations in {region}"),
        Scope::Location(id) => match location {
            Some(name) => format!("{name} ({region})"),
            None => format!("structure {id} ({region})"),
        },
    }
}

/// Buy orders elsewhere whose range reaches a location are not counted (market data price
/// rules), so a location buy price is a lower bound and every reply says so.
const LOCATION_BUY_NOTE: &str =
    "Buy price counts only orders placed at this location; buy orders elsewhere that reach it are not included, so the real best buy price may be higher.";

fn location_buy(scope: Scope, price_side: PriceSide) -> bool {
    matches!(scope, Scope::Location(_)) && price_side == PriceSide::Buy
}

fn permission_text(permission: NotificationPermission) -> &'static str {
    match permission {
        NotificationPermission::Allowed => "Notifications: on.",
        NotificationPermission::NoConsent => {
            "Notifications: off. Alerts are recorded but not sent until you run /eve-test-notification; alerts that fired before that are never sent later."
        }
        NotificationPermission::Blocked => {
            "Notifications: stopped because Discord refused the last message. Run /eve-test-notification to turn them back on."
        }
    }
}

fn ago(now: UnixMillis, then: UnixMillis) -> String {
    let secs = (now.as_i64() - then.as_i64()).max(0) / 1000;
    match secs {
        0..=59 => "just now".into(),
        60..=3599 => format!("{} min ago", secs / 60),
        3600..=86_399 => format!("{} h ago", secs / 3600),
        _ => format!("{} d ago", secs / 86_400),
    }
}

#[must_use]
pub fn created(
    id: AlertId,
    item: &str,
    spec: &AlertSpec,
    scope: &str,
    permission: NotificationPermission,
) -> Reply {
    let (threshold, price_side, scope_kind, repeat) =
        (&spec.threshold, spec.side, spec.scope, spec.repeat);
    let mut lines = vec![
        format!(
            "**#{}** {item}: {} ({scope}).",
            id.0,
            threshold_text(threshold, price_side)
        ),
        if repeat {
            "Repeats: notifies each time the condition is newly reached, at most once per cooldown."
                .into()
        } else {
            "One-time: completes after it fires once.".into()
        },
    ];
    if threshold.window_days().is_some() && scope_kind != Scope::Region {
        lines.push("The average is regional; it is not limited to this scope.".into());
    }
    if location_buy(scope_kind, price_side) {
        lines.push(LOCATION_BUY_NOTE.into());
    }
    lines.push(
        "If the condition already holds, it fires once as soon as fresh market data is available."
            .into(),
    );
    lines.push(permission_text(permission).into());
    Reply {
        title: "Alert created".into(),
        lines,
    }
}

fn status_text(status: Status, phase: Phase) -> String {
    let lifecycle = match status {
        Status::Active => "active",
        Status::Paused => "paused",
        Status::Completed => "completed",
        Status::Deleted => "deleted",
    };
    let evaluation = match phase {
        Phase::Unknown => "not evaluated yet",
        Phase::Armed => "armed",
        Phase::Met => "triggered (condition holds)",
        Phase::WaitingToRearm => "waiting to re-arm",
    };
    format!("{lifecycle}, {evaluation}")
}

fn delivery_text(delivery: Delivery) -> &'static str {
    match delivery {
        Delivery::Pending => "queued for delivery",
        Delivery::Sent => "sent",
        Delivery::Failed => "delivery failed",
        Delivery::Cancelled => "cancelled",
        Delivery::Sending => "delivery in progress or unconfirmed",
        Delivery::SuppressedCooldown => "not sent (cooldown)",
        Delivery::SuppressedNoConsent => "not sent (notifications off)",
        Delivery::SuppressedBlocked => "not sent (delivery blocked)",
    }
}

pub(super) fn entry(s: &AlertSummary, now: UnixMillis) -> String {
    let a = &s.alert;
    let scope = scope_text(a.spec.scope, &s.region_name, s.location_name.as_deref());
    let mut parts = vec![format!(
        "**#{}** {} — {}\nScope: {scope}. Status: {}.",
        a.id.0,
        s.item_name,
        threshold_text(&a.spec.threshold, a.spec.side),
        status_text(a.status, a.state.phase)
    )];
    let price = match (s.price.price, s.price.freshness) {
        (_, Freshness::Unavailable) => "Latest price: no market data yet.".to_owned(),
        (None, _) => "Latest price: no matching orders.".to_owned(),
        (Some(p), Freshness::Fresh) => format!(
            "Latest price: {} ({}).",
            format_isk(p),
            s.price
                .observed_at
                .map_or("unknown age".into(), |t| ago(now, t))
        ),
        (Some(p), Freshness::Stale { .. }) => format!(
            "Latest price: {} (stale, {}; alerts wait for fresh data).",
            format_isk(p),
            s.price
                .observed_at
                .map_or("unknown age".into(), |t| ago(now, t))
        ),
    };
    parts.push(price);
    if location_buy(a.spec.scope, a.spec.side) {
        parts.push(LOCATION_BUY_NOTE.into());
    }
    if a.spec.threshold.window_days().is_some() {
        parts.push(match (s.baseline, s.deviation) {
            (Some(b), Some(d)) => format!(
                "Regional average: {} over {} days; deviation {}%.",
                format_isk(b.average),
                b.days_used,
                d.round_dp(2).normalize()
            ),
            (Some(b), None) => format!(
                "Regional average: {} over {} days.",
                format_isk(b.average),
                b.days_used
            ),
            (None, _) => "Regional average: not available yet.".into(),
        });
    }
    parts.push(match s.last_trigger {
        Some((at, delivery)) => format!(
            "Last fired: {} ({}).",
            ago(now, at),
            delivery_text(delivery)
        ),
        None => "Last fired: never.".into(),
    });
    parts.join("\n")
}

/// One page of the list. `page` is 1-based and clamped to the pages that exist.
#[must_use]
pub fn list_page(
    summaries: &[AlertSummary],
    page: usize,
    permission: NotificationPermission,
    now: UnixMillis,
) -> Reply {
    if summaries.is_empty() {
        return Reply {
            title: "Your alerts".into(),
            lines: vec![
                "You have no alerts. Create one with /eve-market-price-alert or /eve-market-average-alert.".into(),
                permission_text(permission).into(),
            ],
        };
    }
    let permission = permission_text(permission);
    // Reserve both separators and the longest possible page footer before packing entries.
    let max = summaries.len();
    let footer = format!("Page {max} of {max}. Use the page option to see more.");
    let budget = 4096 - permission.encode_utf16().count() - footer.len() - 4;
    let mut groups = vec![Vec::new()];
    let mut used = 0;
    for summary in summaries {
        let mut line = entry(summary, now);
        if line.encode_utf16().count() > budget {
            // Even a malformed catalog name must not make the entire page unsendable.
            line = line.chars().take((budget - 1) / 2).collect();
            line.push('…');
        }
        let size = line.encode_utf16().count();
        let index = groups.len() - 1;
        if groups[index].len() == PAGE_SIZE || used + size > budget {
            groups.push(Vec::new());
            used = 0;
        }
        let index = groups.len() - 1;
        groups[index].push(line);
        used += size + 2;
    }
    let pages = groups.len();
    let page = page.clamp(1, pages);
    let mut lines = groups.swap_remove(page - 1);
    lines.push(permission.into());
    if pages > 1 {
        lines.push(format!(
            "Page {page} of {pages}. Use the page option to see more."
        ));
    }
    Reply {
        title: format!("Your alerts ({})", summaries.len()),
        lines,
    }
}

#[must_use]
pub fn changed(id: AlertId, what: &str) -> Reply {
    Reply {
        title: format!("Alert {what}"),
        lines: vec![format!("Alert #{} is {what}.", id.0)],
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::domain::EvalState;
    use crate::model::StoredAlert;
    use kernel::{BaselineView, DiscordUserId, Isk, MarketId, PriceObservation, RegionId, TypeId};
    use rust_decimal::Decimal;
    use std::time::Duration;

    fn spec(threshold: Threshold, side: PriceSide, scope: Scope) -> AlertSpec {
        AlertSpec {
            market: MarketId {
                region: RegionId::new(10_000_002),
                type_id: TypeId::new(34),
            },
            scope,
            side,
            threshold,
            repeat: true,
        }
    }

    fn summary(id: i64, threshold: Threshold, scope: Scope) -> AlertSummary {
        AlertSummary {
            alert: StoredAlert {
                id: AlertId(id),
                owner: DiscordUserId::new(1),
                demand_key: "k".into(),
                spec: AlertSpec {
                    market: MarketId {
                        region: RegionId::new(10_000_002),
                        type_id: TypeId::new(34),
                    },
                    scope,
                    side: PriceSide::Sell,
                    threshold,
                    repeat: true,
                },
                cooldown_ms: 0,
                hysteresis: Decimal::ZERO,
                status: Status::Active,
                state: EvalState {
                    phase: Phase::Armed,
                    ..EvalState::default()
                },
                version: 0,
                last_observed_at: None,
                last_evaluated_at: None,
                created_at: UnixMillis(0),
            },
            item_name: "Tritanium".into(),
            region_name: "The Forge".into(),
            location_name: Some("Jita IV - Moon 4".into()),
            price: PriceObservation {
                price: Some(Isk::from_hundredths(450)),
                observed_at: Some(UnixMillis(0)),
                freshness: Freshness::Stale {
                    age: Duration::from_secs(7200),
                },
            },
            baseline: Some(BaselineView {
                average: Isk::from_hundredths(400),
                days_used: 7,
                total_volume: 10,
                window_days: 7,
                computed_at: UnixMillis(0),
            }),
            deviation: Some(Decimal::new(125, 1)),
            last_trigger: Some((UnixMillis(0), Delivery::SuppressedNoConsent)),
        }
    }

    #[test]
    fn list_entries_show_every_required_field() {
        let threshold = Threshold::percentage(Decimal::from(15), Direction::Below, 7).unwrap();
        let s = summary(3, threshold, Scope::Location(60_003_760));
        let reply = list_page(
            &[s],
            1,
            NotificationPermission::NoConsent,
            UnixMillis(7_200_000),
        );
        let text = reply.lines.join("\n");
        for needle in [
            "#3",
            "Tritanium",
            "Jita IV - Moon 4 (The Forge)",
            "15% below the 7-day regional average",
            "active, armed",
            "4.50 ISK",
            "stale, 2 h ago",
            "Regional average: 4.00 ISK",
            "deviation 12.5%",
            "Last fired: 2 h ago (not sent (notifications off))",
            "Notifications: off",
        ] {
            assert!(text.contains(needle), "missing {needle:?} in\n{text}");
        }
    }

    #[test]
    fn pages_are_bounded_and_clamped() {
        let threshold = Threshold::absolute(Isk::from_hundredths(100), Direction::Above).unwrap();
        let all: Vec<AlertSummary> = (1..=20)
            .map(|n| summary(n, threshold, Scope::Region))
            .collect();
        let first = list_page(&all, 1, NotificationPermission::Allowed, UnixMillis(0));
        assert!(first.lines.iter().any(|l| l.contains("Page 1 of 3")));
        assert!(first.lines.join("\n").len() < 4096);
        let last = list_page(&all, 99, NotificationPermission::Allowed, UnixMillis(0));
        assert!(last.lines.iter().any(|l| l.contains("Page 3 of 3")));
        assert!(last.lines[0].contains("#17"));
        let rule = Threshold::percentage(Decimal::from(15), Direction::Below, 7).unwrap();
        let buys: Vec<_> = (1..=8)
            .map(|id| {
                let mut s = summary(id, rule, Scope::Location(60_003_760));
                s.alert.spec.side = PriceSide::Buy;
                s.location_name = Some("Jita IV - Moon 4 - Caldari Navy Assembly Plant".into());
                s.item_name = "Republic Fleet Large Shield Extender".into();
                s
            })
            .collect();
        let mut seen = 0;
        for page in 1..=8 {
            let reply = list_page(
                &buys,
                page,
                NotificationPermission::NoConsent,
                UnixMillis(7200000),
            );
            assert!(reply.lines.join("\n\n").encode_utf16().count() <= 4096);
            for line in reply
                .lines
                .iter()
                .filter(|l| l.contains("Buy price counts only"))
            {
                seen += 1;
                assert!(line.contains(&format!("#{seen}**")));
            }
            if seen == 8 {
                break;
            }
        }
        assert_eq!(seen, 8);
        let empty = list_page(&[], 1, NotificationPermission::Allowed, UnixMillis(0));
        assert!(empty.lines[0].contains("no alerts"));
    }

    #[test]
    fn created_reply_discloses_regional_baseline_and_consent() {
        let threshold = Threshold::percentage(Decimal::from(15), Direction::Above, 7).unwrap();
        let reply = created(
            AlertId(5),
            "Tritanium",
            &spec(threshold, PriceSide::Sell, Scope::NpcStations),
            "NPC stations in The Forge",
            NotificationPermission::NoConsent,
        );
        let text = reply.lines.join("\n");
        assert!(text.contains("The average is regional"));
        assert!(text.contains("/eve-test-notification"));
        assert!(!text.contains("Buy price counts only"));
    }

    #[test]
    fn location_buy_prices_are_disclosed_as_a_lower_bound() {
        let threshold = Threshold::absolute(Isk::from_hundredths(100), Direction::Above).unwrap();
        let reply = created(
            AlertId(1),
            "Tritanium",
            &spec(threshold, PriceSide::Buy, Scope::Location(60_003_760)),
            "Jita IV - Moon 4 (The Forge)",
            NotificationPermission::Allowed,
        );
        assert!(reply
            .lines
            .join("\n")
            .contains("Buy price counts only orders placed"));
        let mut s = summary(2, threshold, Scope::Location(60_003_760));
        s.alert.spec.side = PriceSide::Buy;
        let list = list_page(&[s], 1, NotificationPermission::Allowed, UnixMillis(0));
        assert!(list.lines[0].contains("Buy price counts only orders placed"));
    }
    fn crossing() -> crate::AlertEvent {
        crate::AlertEvent {
            alert: AlertId(42),
            owner: DiscordUserId::new(1),
            triggered: true,
            price: Isk::from_hundredths(120_001),
            baseline: None,
            deviation: None,
            observed_at: UnixMillis(1700000000999),
            created_at: UnixMillis(1700000010000),
            delivery: Delivery::Pending,
        }
    }

    #[test]
    fn notification_absolute_uses_observation_and_location_buy_warning() {
        let rule = spec(
            Threshold::Absolute {
                amount: Isk::from_hundredths(130_000),
                direction: Direction::Below,
            },
            PriceSide::Buy,
            Scope::Location(60003760),
        );
        let dm = notification(
            &crossing(),
            &rule,
            "Tritanium",
            "The Forge",
            Some("Jita IV"),
        );
        assert!(dm.title.contains("Tritanium"));
        for part in [
            "#42",
            "Jita IV (The Forge)",
            "buy price at or below 1,300.00 ISK",
            "1,200.01 ISK",
            "<t:1700000000:F>",
            "<t:1700000000:R>",
            LOCATION_BUY_NOTE,
        ] {
            assert!(dm.body.contains(part), "{part} missing in {}", dm.body);
        }
        assert!(!dm.body.contains("average"));
    }

    #[test]
    fn notification_percentage_shows_signed_deviation_and_regional_baseline() {
        let rule = spec(
            Threshold::Percentage {
                amount: Decimal::from(15),
                direction: Direction::Above,
                days: 7,
            },
            PriceSide::Sell,
            Scope::NpcStations,
        );
        let mut event = crossing();
        event.baseline = Some(Isk::from_hundredths(100_000));
        event.deviation = Some(Decimal::new(20001, 3));
        let dm = notification(&event, &rule, "Tritanium", "The Forge", None);
        for part in [
            "NPC stations in The Forge",
            "sell price at least 15% above",
            "7-day regional average",
            "1,000.00 ISK",
            "+20.001%",
        ] {
            assert!(dm.body.contains(part), "{part} missing in {}", dm.body);
        }
        assert!(!dm.body.contains(LOCATION_BUY_NOTE));
    }
    #[test]
    fn notification_limits_long_unicode_catalog_names_without_losing_rule() {
        let rule = spec(
            Threshold::Percentage {
                amount: Decimal::from(5),
                direction: Direction::Below,
                days: 7,
            },
            PriceSide::Buy,
            Scope::Region,
        );
        let mut event = crossing();
        event.price = Isk::from_hundredths(120_000);
        event.baseline = Some(Isk::from_hundredths(150_000));
        event.deviation = Some(Decimal::from(-20));
        let long = "🚀".repeat(5000);
        let dm = notification(&event, &rule, &long, &long, None);
        assert!(dm.title.encode_utf16().count() <= 256);
        assert!(dm.body.encode_utf16().count() <= 4096);
        assert!(dm.body.contains("all orders in"));
        assert!(dm.body.contains("-20%"));
        assert!(dm.body.contains("5% below"));
    }
}
