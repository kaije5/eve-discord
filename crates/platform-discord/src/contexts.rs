//! Installation and interaction contexts, and reply helpers shared by every command.

use poise::serenity_prelude::{CreateAllowedMentions, InstallationContext, InteractionContext};

/// Makes a command installable to a guild or a user, and usable in guilds, bot DMs and private
/// channels, so a user who installed the app only for themselves can use it anywhere.
#[must_use]
pub fn apply_contexts<D, E>(mut command: poise::Command<D, E>) -> poise::Command<D, E> {
    command.install_context = Some(vec![InstallationContext::Guild, InstallationContext::User]);
    command.interaction_context = Some(vec![
        InteractionContext::Guild,
        InteractionContext::BotDm,
        InteractionContext::PrivateChannel,
    ]);
    command
}

/// A reply only the invoking user sees, and that cannot ping anyone.
#[must_use]
pub fn ephemeral_reply(text: &str) -> poise::CreateReply {
    poise::CreateReply::default()
        .content(text)
        .ephemeral(true)
        .allowed_mentions(CreateAllowedMentions::new())
}

#[cfg(test)]
mod tests {
    use super::*;
    use poise::serenity_prelude::{InstallationContext, InteractionContext};

    type Error = Box<dyn std::error::Error + Send + Sync>;

    #[poise::command(slash_command)]
    async fn ping(_ctx: poise::Context<'_, (), Error>) -> Result<(), Error> {
        Ok(())
    }

    #[test]
    fn apply_contexts_sets_user_and_guild_install_and_all_three_interaction_contexts() {
        let command = apply_contexts(ping());
        assert_eq!(
            command.install_context,
            Some(vec![InstallationContext::Guild, InstallationContext::User])
        );
        assert_eq!(
            command.interaction_context,
            Some(vec![
                InteractionContext::Guild,
                InteractionContext::BotDm,
                InteractionContext::PrivateChannel
            ])
        );
    }

    #[test]
    fn ephemeral_reply_is_ephemeral_and_suppresses_mentions() {
        let reply = ephemeral_reply("hello @everyone <@123>");
        let body = reply.to_slash_initial_response(Default::default());
        let json = serde_json::to_value(&body).unwrap();
        assert_eq!(json["flags"], 64);
        assert_eq!(json["content"], "hello @everyone <@123>");
        assert_eq!(json["allowed_mentions"]["parse"], serde_json::json!([]));
    }
}
