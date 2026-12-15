//! The alert commands. Each is thin: it identifies the caller from the interaction, parses the
//! arguments, calls `AlertService` and renders the answer. Alert ids are checked against the
//! caller's own alerts in the service; an id is never proof of ownership.

use std::sync::Arc;

use kernel::{DiscordUserId, MarketId, PriceSide, Scope};
use platform_discord::{apply_contexts, ephemeral_reply, BotData, MissingService};
use poise::serenity_prelude as serenity;

use super::input;
use super::render::{self, Reply};
use crate::domain::{Direction, Threshold};
use crate::{AlertError, AlertService, AlertSpec};

pub type Error = Box<dyn std::error::Error + Send + Sync>;
type Context<'a> = poise::Context<'a, BotData, Error>;

fn alerts(ctx: Context<'_>) -> Result<Arc<AlertService>, Error> {
    ctx.data()
        .get::<AlertService>()
        .ok_or_else(|| Box::new(MissingService("market-alerts")) as Error)
}

fn caller(ctx: Context<'_>) -> DiscordUserId {
    DiscordUserId::new(ctx.author().id.get())
}

async fn send(ctx: Context<'_>, reply: &Reply) -> Result<(), Error> {
    let embed = serenity::CreateEmbed::new()
        .title(&reply.title)
        .description(reply.lines.join("\n\n"));
    ctx.send(ephemeral_reply("").embed(embed)).await?;
    Ok(())
}

async fn report(ctx: Context<'_>, error: &AlertError) -> Result<(), Error> {
    tracing::warn!(
        command = %ctx.command().name,
        category = ?error.category(),
        "alert command failed"
    );
    ctx.send(ephemeral_reply(&error.user_message())).await?;
    Ok(())
}

/// The shared command limit; runs before anything else in every command.
async fn admit(ctx: Context<'_>) -> Result<bool, Error> {
    match alerts(ctx)?.admit_command(caller(ctx)) {
        Ok(()) => Ok(true),
        Err(error) => {
            ctx.send(ephemeral_reply(&error.user_message())).await?;
            Ok(false)
        }
    }
}

#[derive(Debug, Clone, Copy, poise::ChoiceParameter)]
pub enum DirectionChoice {
    #[name = "above"]
    Above,
    #[name = "below"]
    Below,
}

#[derive(Debug, Clone, Copy, poise::ChoiceParameter)]
pub enum PriceTypeChoice {
    #[name = "sell (lowest sell order)"]
    Sell,
    #[name = "buy (highest buy order)"]
    Buy,
}

#[derive(Debug, Clone, Copy, poise::ChoiceParameter)]
pub enum ScopeChoice {
    #[name = "whole region (includes player structures)"]
    Region,
    #[name = "NPC stations only"]
    NpcStations,
}

fn period_days(period: Option<u32>, supported: &[u32]) -> u32 {
    period.unwrap_or_else(|| {
        if supported.contains(&7) {
            7
        } else {
            supported.first().copied().unwrap_or(7)
        }
    })
}

fn direction_of(choice: Option<DirectionChoice>) -> Direction {
    match choice {
        Some(DirectionChoice::Below) => Direction::Below,
        None | Some(DirectionChoice::Above) => Direction::Above,
    }
}

fn side_of(choice: Option<PriceTypeChoice>) -> PriceSide {
    match choice {
        Some(PriceTypeChoice::Buy) => PriceSide::Buy,
        None | Some(PriceTypeChoice::Sell) => PriceSide::Sell,
    }
}

/// A station narrows to that location; otherwise the scope option decides (default: region).
fn scope_of(station: Option<&str>, choice: Option<ScopeChoice>) -> Result<Scope, AlertError> {
    match (station, choice) {
        (Some(raw), _) => Ok(Scope::Location(input::location(raw)?)),
        (None, Some(ScopeChoice::NpcStations)) => Ok(Scope::NpcStations),
        (None, _) => Ok(Scope::Region),
    }
}

async fn complete_item(ctx: Context<'_>, partial: &str) -> serenity::CreateAutocompleteResponse {
    let hits = match alerts(ctx) {
        Ok(s) => s.catalog().items(partial, 25).await.unwrap_or_default(),
        Err(_) => Vec::new(),
    };
    serenity::CreateAutocompleteResponse::new().set_choices(
        hits.into_iter()
            .map(|h| serenity::AutocompleteChoice::new(h.name, h.type_id.get().to_string()))
            .collect(),
    )
}

async fn complete_region(ctx: Context<'_>, partial: &str) -> serenity::CreateAutocompleteResponse {
    let hits = match alerts(ctx) {
        Ok(s) => s.catalog().regions(partial, 25).await.unwrap_or_default(),
        Err(_) => Vec::new(),
    };
    serenity::CreateAutocompleteResponse::new().set_choices(
        hits.into_iter()
            .map(|h| serenity::AutocompleteChoice::new(h.name, h.region_id.get().to_string()))
            .collect(),
    )
}

async fn complete_station(ctx: Context<'_>, partial: &str) -> serenity::CreateAutocompleteResponse {
    let hits = match alerts(ctx) {
        Ok(s) => s
            .catalog()
            .stations(partial, None, 25)
            .await
            .unwrap_or_default(),
        Err(_) => Vec::new(),
    };
    serenity::CreateAutocompleteResponse::new().set_choices(
        hits.into_iter()
            .map(|h| serenity::AutocompleteChoice::new(h.name, h.station_id.to_string()))
            .collect(),
    )
}

/// Only the caller's own alerts are offered.
async fn complete_alert(ctx: Context<'_>, _partial: &str) -> serenity::CreateAutocompleteResponse {
    let choices = match alerts(ctx) {
        Ok(s) => s.choices(caller(ctx)).await.unwrap_or_default(),
        Err(_) => Vec::new(),
    };
    serenity::CreateAutocompleteResponse::new().set_choices(
        choices
            .into_iter()
            .take(25)
            .map(|(id, label)| serenity::AutocompleteChoice::new(label, id.0.to_string()))
            .collect(),
    )
}

/// The arguments shared by both create commands.
struct CreateRequest<'a> {
    item: &'a str,
    region: Option<&'a str>,
    station: Option<&'a str>,
    scope: Option<ScopeChoice>,
    side: PriceSide,
    threshold: Result<Threshold, AlertError>,
    repeat: bool,
}

/// Builds, stores and confirms a new alert.
async fn create(ctx: Context<'_>, request: CreateRequest<'_>) -> Result<(), Error> {
    let service = alerts(ctx)?;
    let owner = caller(ctx);
    let spec = (|| {
        Ok::<_, AlertError>(AlertSpec {
            market: MarketId {
                region: input::region(request.region, service.settings().default_region)?,
                type_id: input::item(request.item)?,
            },
            scope: scope_of(request.station, request.scope)?,
            side: request.side,
            threshold: request.threshold?,
            repeat: request.repeat,
        })
    })();
    let spec = match spec {
        Ok(spec) => spec,
        Err(error) => return report(ctx, &error).await,
    };
    let id = match service.create(owner, spec.clone()).await {
        Ok(id) => id,
        Err(error) => return report(ctx, &error).await,
    };
    let catalog = service.catalog();
    let item_name = catalog
        .item_name(spec.market.type_id)
        .await
        .ok()
        .flatten()
        .unwrap_or_default();
    let region_name = catalog
        .region_name(spec.market.region)
        .await
        .ok()
        .flatten()
        .unwrap_or_default();
    let location_name = match spec.scope {
        Scope::Location(id) => catalog.station(id).await.ok().flatten().map(|s| s.name),
        _ => None,
    };
    let scope_text = render::scope_text(spec.scope, &region_name, location_name.as_deref());
    let permission = match service.permission(owner).await {
        Ok(p) => p,
        Err(error) => return report(ctx, &error).await,
    };
    send(
        ctx,
        &render::created(id, &item_name, &spec, &scope_text, permission),
    )
    .await
}

/// Alert when an item's price crosses a fixed ISK amount
#[poise::command(slash_command, rename = "eve-market-price-alert", check = "admit")]
#[allow(clippy::too_many_arguments)]
async fn price_alert(
    ctx: Context<'_>,
    #[description = "Item to watch"]
    #[autocomplete = "complete_item"]
    item: String,
    #[description = "Price in ISK, such as 180000 or 4.50"] price: String,
    #[description = "Trigger when the price is at or above (default) or at or below"]
    direction: Option<DirectionChoice>,
    #[description = "Region (default: The Forge)"]
    #[autocomplete = "complete_region"]
    region: Option<String>,
    #[description = "Sell (default) or buy orders"] price_type: Option<PriceTypeChoice>,
    #[description = "One station only (or a structure id)"]
    #[autocomplete = "complete_station"]
    station: Option<String>,
    #[description = "Which orders count when no station is given"] scope: Option<ScopeChoice>,
    #[description = "Notify every time the price crosses again (default: yes)"] repeat: Option<
        bool,
    >,
) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let dir = direction_of(direction);
    let threshold = input::price(&price).and_then(|amount| {
        Threshold::absolute(amount, dir)
            .map_err(|_| AlertError::Validation("The price must be above zero.".into()))
    });
    create(
        ctx,
        CreateRequest {
            item: &item,
            region: region.as_deref(),
            station: station.as_deref(),
            scope,
            side: side_of(price_type),
            threshold,
            repeat: repeat.unwrap_or(true),
        },
    )
    .await
}

/// Alert when an item's price deviates from its historical average by a percentage
#[poise::command(slash_command, rename = "eve-market-average-alert", check = "admit")]
#[allow(clippy::too_many_arguments)]
async fn average_alert(
    ctx: Context<'_>,
    #[description = "Item to watch"]
    #[autocomplete = "complete_item"]
    item: String,
    #[description = "Deviation in percent, such as 15 or 2.5"] percentage: String,
    #[description = "Above (default) or below the average"] direction: Option<DirectionChoice>,
    #[description = "Region (default: The Forge)"]
    #[autocomplete = "complete_region"]
    region: Option<String>,
    #[description = "Sell (default) or buy orders"] price_type: Option<PriceTypeChoice>,
    #[description = "Averaging period in days (defaults to 7 if supported, otherwise the first configured period)"]
    period: Option<u32>,
    #[description = "One station only (or a structure id)"]
    #[autocomplete = "complete_station"]
    station: Option<String>,
    #[description = "Which orders count when no station is given"] scope: Option<ScopeChoice>,
    #[description = "Notify every time the price crosses again (default: yes)"] repeat: Option<
        bool,
    >,
) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let dir = direction_of(direction);
    let days = period_days(period, &alerts(ctx)?.settings().periods_days);
    let threshold = input::percent(&percentage).and_then(|amount| {
        Threshold::percentage(amount, dir, days).map_err(|_| {
            AlertError::Validation(
                "Use a percentage above zero; below the average it can be at most 100.".into(),
            )
        })
    });
    create(
        ctx,
        CreateRequest {
            item: &item,
            region: region.as_deref(),
            station: station.as_deref(),
            scope,
            side: side_of(price_type),
            threshold,
            repeat: repeat.unwrap_or(true),
        },
    )
    .await
}

/// Show your alerts with current prices
#[poise::command(slash_command, rename = "eve-list-alerts", check = "admit")]
async fn list_alerts(
    ctx: Context<'_>,
    #[description = "Page number (default: 1)"]
    #[min = 1]
    page: Option<u32>,
) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let service = alerts(ctx)?;
    let owner = caller(ctx);
    let summaries = match service.list(owner).await {
        Ok(s) => s,
        Err(error) => return report(ctx, &error).await,
    };
    let permission = match service.permission(owner).await {
        Ok(p) => p,
        Err(error) => return report(ctx, &error).await,
    };
    let page = usize::try_from(page.unwrap_or(1)).unwrap_or(1);
    send(
        ctx,
        &render::list_page(&summaries, page, permission, service.now()),
    )
    .await
}

async fn change(
    ctx: Context<'_>,
    alert: &str,
    what: &str,
    action: impl AsyncFnOnce(&AlertService, DiscordUserId, crate::AlertId) -> Result<(), AlertError>,
) -> Result<(), Error> {
    let service = alerts(ctx)?;
    let id = match input::alert_id(alert) {
        Ok(id) => id,
        Err(error) => return report(ctx, &error).await,
    };
    match action(&service, caller(ctx), id).await {
        Ok(()) => send(ctx, &render::changed(id, what)).await,
        Err(error) => report(ctx, &error).await,
    }
}

/// Pause one of your alerts
#[poise::command(slash_command, rename = "eve-pause-alert", check = "admit")]
async fn pause_alert(
    ctx: Context<'_>,
    #[description = "The alert"]
    #[autocomplete = "complete_alert"]
    alert: String,
) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    change(ctx, &alert, "paused", async |s, owner, id| {
        s.pause(owner, id).await
    })
    .await
}

/// Resume one of your paused alerts
#[poise::command(slash_command, rename = "eve-resume-alert", check = "admit")]
async fn resume_alert(
    ctx: Context<'_>,
    #[description = "The alert"]
    #[autocomplete = "complete_alert"]
    alert: String,
) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    change(ctx, &alert, "resumed", async |s, owner, id| {
        s.resume(owner, id).await
    })
    .await
}

/// Delete one of your alerts
#[poise::command(slash_command, rename = "eve-delete-alert", check = "admit")]
async fn delete_alert(
    ctx: Context<'_>,
    #[description = "The alert"]
    #[autocomplete = "complete_alert"]
    alert: String,
) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    change(ctx, &alert, "deleted", async |s, owner, id| {
        s.delete(owner, id).await
    })
    .await
}

/// Every alert command, installable to a guild or a user.
#[must_use]
pub fn commands() -> Vec<poise::Command<BotData, Error>> {
    vec![
        price_alert(),
        average_alert(),
        list_alerts(),
        pause_alert(),
        resume_alert(),
        delete_alert(),
    ]
    .into_iter()
    .map(apply_contexts)
    .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn commands_are_named_as_specified_and_installable_for_users() {
        let average = average_alert();
        let period = average
            .parameters
            .iter()
            .find(|p| p.name == "period")
            .unwrap();
        assert!(
            period.choices.is_empty(),
            "custom day counts must be selectable"
        );
        let names: Vec<String> = commands().iter().map(|c| c.name.to_string()).collect();
        assert_eq!(
            names,
            [
                "eve-market-price-alert",
                "eve-market-average-alert",
                "eve-list-alerts",
                "eve-pause-alert",
                "eve-resume-alert",
                "eve-delete-alert"
            ]
        );
        for c in commands() {
            assert!(c.install_context.is_some());
            assert!(c.description.is_some(), "{} needs a description", c.name);
        }
    }

    #[test]
    fn defaults_and_scope_selection() {
        assert_eq!(period_days(None, &[10, 45]), 10);
        assert_eq!(period_days(Some(45), &[10, 45]), 45);
        assert_eq!(period_days(None, &[10, 7]), 7);
        assert_eq!(direction_of(None), Direction::Above);
        assert_eq!(side_of(None), PriceSide::Sell);
        assert_eq!(scope_of(None, None).unwrap(), Scope::Region);
        assert_eq!(
            scope_of(None, Some(ScopeChoice::NpcStations)).unwrap(),
            Scope::NpcStations
        );
        assert_eq!(
            scope_of(Some("60003760"), Some(ScopeChoice::NpcStations)).unwrap(),
            Scope::Location(60_003_760)
        );
        assert!(scope_of(Some("Jita"), None).is_err());
    }
}
