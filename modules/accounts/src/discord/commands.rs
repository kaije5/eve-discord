//! The five account commands. Each is thin: it identifies the caller from the interaction, calls
//! `AccountsService` and renders the answer. Buttons are checked against the user who pressed
//! them, not against anything in the button.

use std::sync::Arc;
use std::time::Duration;

use futures_util::StreamExt;
use kernel::DiscordUserId;
use platform_discord::{apply_contexts, ephemeral_reply, BotData, MissingService};
use poise::serenity_prelude as serenity;

use crate::discord::custom_id::{authorize, encode, Action, Denied};
use crate::discord::render::{self, ReplyText};
use crate::{AccountsError, AccountsService};

pub type Error = Box<dyn std::error::Error + Send + Sync>;
type Context<'a> = poise::Context<'a, BotData, Error>;

/// The accounts service registered with the Discord client.
fn accounts(ctx: Context<'_>) -> Result<Arc<AccountsService>, Error> {
    ctx.data()
        .get::<AccountsService>()
        .ok_or_else(|| Box::new(MissingService("accounts")) as Error)
}

/// How long a confirmation button stays usable.
const CONFIRM_TIMEOUT: Duration = Duration::from_secs(60);

fn caller(ctx: Context<'_>) -> DiscordUserId {
    DiscordUserId::new(ctx.author().id.get())
}

fn embed(text: &ReplyText) -> serenity::CreateEmbed {
    serenity::CreateEmbed::new()
        .title(&text.title)
        .description(text.lines.join("\n\n"))
}

fn to_reply(text: &ReplyText, owner: DiscordUserId, nonce: &str) -> poise::CreateReply {
    let mut reply = ephemeral_reply("").embed(embed(text));
    if !text.buttons.is_empty() {
        let buttons = text
            .buttons
            .iter()
            .map(|b| {
                serenity::CreateButton::new(encode(b.action, owner, nonce))
                    .label(b.label)
                    .style(if b.danger {
                        serenity::ButtonStyle::Danger
                    } else {
                        serenity::ButtonStyle::Primary
                    })
            })
            .collect();
        reply = reply.components(vec![serenity::CreateActionRow::Buttons(buttons)]);
    }
    reply
}

async fn report(ctx: Context<'_>, error: &AccountsError) -> Result<(), Error> {
    tracing::warn!(
        command = %ctx.command().name,
        category = ?error.category(),
        "account command failed"
    );
    ctx.send(ephemeral_reply(&error.user_message())).await?;
    Ok(())
}

/// The shared command limit. Every command runs it first (`check = "admit"`), before it defers,
/// creates a prompt or starts a button listener, and counts exactly once per invocation.
async fn admit(ctx: Context<'_>) -> Result<bool, Error> {
    match accounts(ctx)?.admit_command(caller(ctx)) {
        Ok(()) => Ok(true),
        Err(error) => {
            tracing::warn!(command = %ctx.command().name, "command refused by the rate limit");
            ctx.send(ephemeral_reply(&error.user_message())).await?;
            Ok(false)
        }
    }
}

enum Choice {
    Confirmed(serenity::ComponentInteraction),
    Cancelled(serenity::ComponentInteraction),
    TimedOut,
}

/// Shows `prompt` with its buttons and waits for the owner to press one. A press by anyone else
/// gets a private refusal and changes nothing; the wait continues.
async fn ask<'a>(
    ctx: Context<'a>,
    prompt: &ReplyText,
    yes: Action,
    no: Action,
) -> Result<(poise::ReplyHandle<'a>, Choice), Error> {
    let owner = caller(ctx);
    let nonce = ctx.id().to_string();
    let handle = ctx.send(to_reply(prompt, owner, &nonce)).await?;
    let message = handle.message().await?.into_owned();
    let mut presses = Box::pin(
        serenity::ComponentInteractionCollector::new(ctx.serenity_context())
            .message_id(message.id)
            .timeout(CONFIRM_TIMEOUT)
            .stream(),
    );
    while let Some(press) = presses.next().await {
        let actor = DiscordUserId::new(press.user.id.get());
        match authorize(&press.data.custom_id, actor) {
            Ok(action) if action == yes => return Ok((handle, Choice::Confirmed(press))),
            Ok(action) if action == no => return Ok((handle, Choice::Cancelled(press))),
            Ok(_) | Err(Denied::Malformed | Denied::UnknownAction) => {}
            Err(Denied::WrongUser) => {
                tracing::warn!("button pressed by a user who does not own it");
                let refusal = serenity::CreateInteractionResponse::Message(
                    serenity::CreateInteractionResponseMessage::new()
                        .content("This button belongs to someone else. Run the command yourself.")
                        .ephemeral(true),
                );
                press
                    .create_response(ctx.serenity_context(), refusal)
                    .await?;
            }
        }
    }
    Ok((handle, Choice::TimedOut))
}

async fn finish(
    ctx: Context<'_>,
    handle: &poise::ReplyHandle<'_>,
    result: &ReplyText,
) -> Result<(), Error> {
    handle
        .edit(
            ctx,
            poise::CreateReply::default()
                .embed(embed(result))
                .components(Vec::new()),
        )
        .await?;
    Ok(())
}

fn simple(title: &str, line: &str) -> ReplyText {
    ReplyText {
        title: title.into(),
        lines: vec![line.into()],
        buttons: Vec::new(),
    }
}

async fn acknowledge(
    ctx: Context<'_>,
    press: &serenity::ComponentInteraction,
) -> Result<(), Error> {
    press
        .create_response(
            ctx.serenity_context(),
            serenity::CreateInteractionResponse::Acknowledge,
        )
        .await?;
    Ok(())
}

/// Link your EVE character to your Discord account
#[poise::command(slash_command, rename = "eve-login", check = "admit")]
async fn eve_login(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let accounts = accounts(ctx)?;
    let owner = caller(ctx);
    match accounts.begin_login(owner).await {
        Ok(url) => {
            let text = render::login_reply(&url, accounts.login_ttl(), accounts.requested_scopes());
            ctx.send(to_reply(&text, owner, "login")).await?;
            Ok(())
        }
        Err(error) => report(ctx, &error).await,
    }
}

/// Unlink your EVE character
#[poise::command(slash_command, rename = "eve-logout", check = "admit")]
async fn eve_logout(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let (handle, choice) = ask(
        ctx,
        &render::logout_confirmation(),
        Action::ConfirmLogout,
        Action::CancelLogout,
    )
    .await?;
    match choice {
        Choice::Confirmed(press) => {
            acknowledge(ctx, &press).await?;
            match accounts(ctx)?.logout(caller(ctx)).await {
                Ok(count) => finish(ctx, &handle, &render::logout_result(count)).await,
                Err(error) => {
                    tracing::warn!(category = ?error.category(), "logout failed");
                    finish(
                        ctx,
                        &handle,
                        &simple("Could not unlink", &error.user_message()),
                    )
                    .await
                }
            }
        }
        Choice::Cancelled(press) => {
            acknowledge(ctx, &press).await?;
            finish(ctx, &handle, &simple("Cancelled", "Nothing was changed.")).await
        }
        Choice::TimedOut => {
            finish(
                ctx,
                &handle,
                &simple(
                    "Expired",
                    "Nothing was changed. Run /eve-logout again if you still want to unlink.",
                ),
            )
            .await
        }
    }
}

/// Delete your character link, settings and alerts
#[poise::command(slash_command, rename = "eve-delete-account", check = "admit")]
async fn eve_delete_account(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let (handle, choice) = ask(
        ctx,
        &render::deletion_confirmation(),
        Action::ConfirmDeletion,
        Action::CancelDeletion,
    )
    .await?;
    match choice {
        Choice::Confirmed(press) => {
            acknowledge(ctx, &press).await?;
            match accounts(ctx)?.delete_account(caller(ctx)).await {
                Ok(_) => finish(ctx, &handle, &render::deletion_result()).await,
                Err(error) => {
                    tracing::warn!(category = ?error.category(), "account deletion failed");
                    finish(
                        ctx,
                        &handle,
                        &simple(
                            "Could not delete everything",
                            "Something went wrong part way. Run /eve-delete-account again to finish; nothing is deleted twice.",
                        ),
                    )
                    .await
                }
            }
        }
        Choice::Cancelled(press) => {
            acknowledge(ctx, &press).await?;
            finish(ctx, &handle, &simple("Cancelled", "Nothing was changed.")).await
        }
        Choice::TimedOut => {
            finish(
                ctx,
                &handle,
                &simple(
                    "Expired",
                    "Nothing was changed. Run /eve-delete-account again if you still want to delete your data.",
                ),
            )
            .await
        }
    }
}

/// Show your linked EVE character and notification status
#[poise::command(slash_command, rename = "eve-profile", check = "admit")]
async fn eve_profile(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    match accounts(ctx)?.profile(caller(ctx)).await {
        Ok(profile) => {
            ctx.send(to_reply(
                &render::profile_reply(&profile),
                caller(ctx),
                "profile",
            ))
            .await?;
            Ok(())
        }
        Err(error) => report(ctx, &error).await,
    }
}

/// Turn on private notifications and send yourself a test message
#[poise::command(slash_command, rename = "eve-test-notification", check = "admit")]
async fn eve_test_notification(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let (handle, choice) = ask(
        ctx,
        &render::test_confirmation(),
        Action::ConfirmTest,
        Action::CancelTest,
    )
    .await?;
    match choice {
        Choice::Confirmed(press) => {
            acknowledge(ctx, &press).await?;
            match accounts(ctx)?
                .send_test_notification(caller(ctx), true)
                .await
            {
                Ok(outcome) => finish(ctx, &handle, &render::test_result(outcome)).await,
                Err(error) => {
                    tracing::warn!(category = ?error.category(), "test notification failed");
                    finish(
                        ctx,
                        &handle,
                        &simple("Could not send the test message", &error.user_message()),
                    )
                    .await
                }
            }
        }
        Choice::Cancelled(press) => {
            acknowledge(ctx, &press).await?;
            finish(
                ctx,
                &handle,
                &simple(
                    "Cancelled",
                    "No message was sent and notifications stay off.",
                ),
            )
            .await
        }
        Choice::TimedOut => {
            finish(
                ctx,
                &handle,
                &simple(
                    "Expired",
                    "No message was sent. Run /eve-test-notification again when you are ready.",
                ),
            )
            .await
        }
    }
}

/// Show the commands and how to get started
#[poise::command(slash_command, rename = "eve-help", check = "admit")]
async fn eve_help(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    // Every command registered on the client, from every module.
    let entries: Vec<(String, String)> = ctx
        .framework()
        .options()
        .commands
        .iter()
        .map(|c| {
            (
                c.name.to_string(),
                c.description.as_deref().unwrap_or_default().to_owned(),
            )
        })
        .collect();
    ctx.send(to_reply(&render::help_reply(&entries), caller(ctx), "help"))
        .await?;
    Ok(())
}

/// Get the link to your web dashboard
#[poise::command(slash_command, rename = "eve-dashboard", check = "admit")]
async fn eve_dashboard(ctx: Context<'_>) -> Result<(), Error> {
    ctx.defer_ephemeral().await?;
    let link = ctx
        .data()
        .get::<crate::discord::DashboardLink>()
        .ok_or_else(|| Box::new(MissingService("dashboard link")) as Error)?;
    let character = match accounts(ctx)?.linked_character(caller(ctx)).await {
        Ok(character) => character,
        Err(error) => return report(ctx, &error).await,
    };
    ctx.send(to_reply(
        &render::dashboard_reply(&link, character.as_ref().map(|c| c.name.as_str())),
        caller(ctx),
        "dashboard",
    ))
    .await?;
    Ok(())
}

/// The dashboard command. Registered only when the web interface is enabled, so it is not part of
/// [`commands`].
#[must_use]
pub fn dashboard_command() -> poise::Command<BotData, Error> {
    apply_contexts(eve_dashboard())
}

/// Every account command, installable to a guild or a user.
#[must_use]
pub fn commands() -> Vec<poise::Command<BotData, Error>> {
    vec![
        eve_login(),
        eve_logout(),
        eve_profile(),
        eve_test_notification(),
        eve_delete_account(),
        eve_help(),
    ]
    .into_iter()
    .map(apply_contexts)
    .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use poise::serenity_prelude::{InstallationContext, InteractionContext};

    #[test]
    fn every_command_runs_the_shared_rate_check_before_its_body() {
        for command in commands() {
            assert_eq!(
                command.checks.len(),
                1,
                "{} must run the shared command limit",
                command.name
            );
        }
    }

    #[test]
    fn commands_have_the_six_names_and_descriptions_within_discord_limits() {
        let found: Vec<String> = commands().iter().map(|c| c.name.to_string()).collect();
        assert_eq!(
            found,
            [
                "eve-login",
                "eve-logout",
                "eve-profile",
                "eve-test-notification",
                "eve-delete-account",
                "eve-help"
            ]
        );
        for c in commands() {
            let description = c.description.as_deref().unwrap_or_default();
            assert!((1..=32).contains(&c.name.len()), "{}", c.name);
            assert!(
                (1..=100).contains(&description.chars().count()),
                "{}",
                c.name
            );
            assert!(c.slash_action.is_some(), "{} is a slash command", c.name);
        }
    }

    #[test]
    fn the_dashboard_command_is_separate_limited_and_installable_like_the_others() {
        let command = dashboard_command();
        assert_eq!(command.name, "eve-dashboard");
        assert_eq!(command.checks.len(), 1, "must run the shared command limit");
        assert!(command.slash_action.is_some());
        let description = command.description.as_deref().unwrap_or_default();
        assert!((1..=100).contains(&description.chars().count()));
        assert_eq!(
            command.install_context,
            Some(vec![InstallationContext::Guild, InstallationContext::User])
        );
        // Web off must leave the command out, so it is never part of the default set.
        assert!(commands().iter().all(|c| c.name != "eve-dashboard"));
    }

    #[test]
    fn all_commands_apply_contexts() {
        for c in commands() {
            assert_eq!(
                c.install_context,
                Some(vec![InstallationContext::Guild, InstallationContext::User])
            );
            assert_eq!(
                c.interaction_context,
                Some(vec![
                    InteractionContext::Guild,
                    InteractionContext::BotDm,
                    InteractionContext::PrivateChannel
                ])
            );
        }
    }
}
