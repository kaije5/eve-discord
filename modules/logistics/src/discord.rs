//! The Discord side of trips: `/eve-trips` shows what is outstanding with version-checked buttons,
//! and the buttons confirm collection and delivery through the same console as the web.
//!
//! A button carries a line id and the totals it was drawn from (`trip:c:{line}:{from}:{to}`).
//! That is not proof of ownership: the line is looked up in the clicking user's own workspace, so
//! another user's id answers "not found". Pressing a button twice, or after the same step was
//! confirmed on the web, changes nothing.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    Channel, DiscordUserId, DiscordWorkspaces, Leg, TripConsole, TripError, TripPhase, TripView,
};
use platform_discord::{apply_contexts, ephemeral_reply, ActionHandler, BotData, MissingService};
use poise::serenity_prelude as serenity;

type Error = Box<dyn std::error::Error + Send + Sync>;

/// Namespace of the persistent component ids this module handles.
pub const ACTION_PREFIX: &str = "trip";
/// Discord allows 25 buttons per message (five rows of five).
const MAX_BUTTONS: usize = 25;
const MAX_TEXT: usize = 1_800;

/// What `/eve-trips` shows: text and the buttons under it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Card {
    pub text: String,
    /// `(custom id, label)`.
    pub buttons: Vec<(String, String)>,
}

fn name_of(line: &kernel::LineView) -> String {
    line.type_name
        .clone()
        .unwrap_or_else(|| format!("item {}", line.type_id.get()))
}

fn phase_word(phase: TripPhase) -> &'static str {
    match phase {
        TripPhase::Draft => "draft",
        TripPhase::Allocated => "allocated",
        TripPhase::PartiallyPickedUp => "partly collected",
        TripPhase::InTransit => "in transit",
        TripPhase::PartiallyDelivered => "partly delivered",
        TripPhase::Reconciled => "complete",
        TripPhase::Cancelled => "cancelled",
    }
}

fn label(text: String) -> String {
    text.chars().take(80).collect()
}

/// The card for a user's open trips. Collect buttons appear only for lines that can be collected
/// now; deliver buttons for goods the pilot holds.
#[must_use]
pub fn card(trips: &[TripView]) -> Card {
    if trips.is_empty() {
        return Card {
            text: "You have no trips in progress. Plan one on the web.".into(),
            buttons: Vec::new(),
        };
    }
    let mut text = String::new();
    let mut buttons = Vec::new();
    for trip in trips {
        text.push_str(&format!("**{}** · {}\n", trip.name, phase_word(trip.phase)));
        let cancelled = trip.phase == TripPhase::Cancelled;
        if cancelled && trip.custody_open {
            text.push_str("Cancelled. These goods are still with you: deliver them here or mark them returned or lost on the web.\n");
        }
        for line in &trip.lines {
            let name = name_of(line);
            let to_collect = if cancelled { 0 } else { line.to_collect() };
            let collectible = line.leg == Leg::Return || line.allocated;
            if to_collect > 0 {
                let verb = if line.leg == Leg::Outbound {
                    "Take"
                } else {
                    "Buy"
                };
                text.push_str(&format!(
                    "• {verb} {to_collect} × {name} ({})\n",
                    line.requirement_ref
                ));
                if collectible {
                    buttons.push((
                        format!(
                            "{ACTION_PREFIX}:c:{}:{}:{}",
                            line.id, line.collected, line.quantity
                        ),
                        label(format!("Collected {to_collect} {name}")),
                    ));
                }
            }
            let held = line.in_custody();
            if held > 0 {
                let place = match line.leg {
                    Leg::Outbound => &trip.destination_label,
                    Leg::Return => &trip.origin_label,
                };
                text.push_str(&format!("• Deliver {held} × {name} to {place}\n"));
                buttons.push((
                    format!(
                        "{ACTION_PREFIX}:d:{}:{}:{}",
                        line.id,
                        line.delivered,
                        line.delivered + held
                    ),
                    label(format!("Delivered {held} {name}")),
                ));
            }
        }
        text.push('\n');
    }
    if buttons.len() > MAX_BUTTONS {
        buttons.truncate(MAX_BUTTONS);
        text.push_str("More lines are on the web.\n");
    }
    Card {
        text: text.chars().take(MAX_TEXT).collect(),
        buttons,
    }
}

/// Handles `/eve-trips` and the buttons. Holds only ports.
pub struct TripActions {
    console: Arc<dyn TripConsole>,
    discord: Arc<dyn DiscordWorkspaces>,
}

impl TripActions {
    #[must_use]
    pub fn new(console: Arc<dyn TripConsole>, discord: Arc<dyn DiscordWorkspaces>) -> Self {
        Self { console, discord }
    }

    /// The caller's open trips as a card.
    pub async fn card_for(&self, user: DiscordUserId) -> Result<Card, TripError> {
        Ok(card(&self.console.open_trips_for_discord(user).await?))
    }

    /// Runs one button. The answer is always a fixed, safe sentence.
    pub async fn press(&self, user: DiscordUserId, id: &str) -> String {
        let parsed = id
            .strip_prefix(&format!("{ACTION_PREFIX}:"))
            .and_then(|rest| {
                let mut parts = rest.split(':');
                let verb = parts.next()?;
                let line = parts.next()?;
                let from = parts.next()?.parse::<u64>().ok()?;
                let to = parts.next()?.parse::<u64>().ok()?;
                (parts.next().is_none() && line.len() == 32).then_some((verb, line, from, to))
            });
        let Some((verb, line, from, to)) = parsed else {
            return not_found();
        };
        // The workspace is the clicking user's own; the line id is only looked up inside it.
        let Some(workspace) = self.discord.workspace_of(user).await else {
            return not_found();
        };
        let result = match verb {
            "c" => {
                self.console
                    .collect(&workspace, line, from, to, Channel::Discord)
                    .await
            }
            "d" => {
                self.console
                    .deliver(&workspace, line, from, to, Channel::Discord)
                    .await
            }
            _ => return not_found(),
        };
        match result {
            Ok(trip) => {
                let done = trip.lines.iter().find(|l| l.id == line);
                match (verb, done) {
                    ("c", Some(l)) => format!(
                        "Recorded: {} of {} × {} collected. {} is {}.",
                        l.collected,
                        l.quantity,
                        name_of(l),
                        trip.name,
                        phase_word(trip.phase)
                    ),
                    (_, Some(l)) => format!(
                        "Recorded: {} of {} × {} delivered. {} is {}.",
                        l.delivered,
                        l.quantity,
                        name_of(l),
                        trip.name,
                        phase_word(trip.phase)
                    ),
                    _ => "Recorded.".into(),
                }
            }
            Err(TripError::Conflict) => {
                "This changed since the message was sent. Run /eve-trips for the current state."
                    .into()
            }
            Err(TripError::NotFound) => not_found(),
            Err(TripError::Unavailable) => {
                "Trips are unavailable right now. Try again soon.".into()
            }
            Err(other) => other.to_string(),
        }
    }
}

fn not_found() -> String {
    "That trip line was not found. Run /eve-trips for your current trips.".into()
}

impl ActionHandler for TripActions {
    fn handle<'a>(&'a self, user: DiscordUserId, id: &'a str) -> BoxFuture<'a, String> {
        Box::pin(self.press(user, id))
    }
}

type Context<'a> = poise::Context<'a, BotData, Error>;

/// Shows your trips in progress, with buttons to confirm collection and delivery.
#[poise::command(slash_command, rename = "eve-trips")]
async fn eve_trips(ctx: Context<'_>) -> Result<(), Error> {
    let actions = ctx
        .data()
        .get::<TripActions>()
        .ok_or_else(|| Box::new(MissingService("logistics")) as Error)?;
    let user = DiscordUserId::new(ctx.author().id.get());
    let card = match actions.card_for(user).await {
        Ok(card) => card,
        Err(error) => {
            tracing::warn!(command = "eve-trips", "trip command failed");
            ctx.send(ephemeral_reply(&error.to_string())).await?;
            return Ok(());
        }
    };
    let mut reply = ephemeral_reply(&card.text);
    let rows: Vec<serenity::CreateActionRow> = card
        .buttons
        .chunks(5)
        .map(|row| {
            serenity::CreateActionRow::Buttons(
                row.iter()
                    .map(|(id, label)| serenity::CreateButton::new(id).label(label))
                    .collect(),
            )
        })
        .collect();
    if !rows.is_empty() {
        reply = reply.components(rows);
    }
    ctx.send(reply).await?;
    Ok(())
}

/// The trip commands, installable to a guild or a user.
#[must_use]
pub fn commands() -> Vec<poise::Command<BotData, Error>> {
    vec![eve_trips()].into_iter().map(apply_contexts).collect()
}
