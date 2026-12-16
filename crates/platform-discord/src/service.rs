//! The Discord gateway service: logs in, registers the commands and runs until shutdown.

use std::sync::Arc;
use std::time::Duration;

use poise::serenity_prelude as serenity;
use secrecy::{ExposeSecret, SecretString};
use tokio_util::sync::CancellationToken;

use crate::ephemeral_reply;

/// A Discord failure. Messages never contain the bot token.
#[derive(Debug, thiserror::Error)]
pub enum DiscordError {
    /// The token was refused, commands could not be registered or the client could not be built.
    #[error("discord login failed: {0}")]
    Login(String),
    /// The gateway connection failed while running.
    #[error("discord gateway failed: {0}")]
    Run(String),
}

/// Where commands are registered.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Registration {
    /// Global commands: every installation sees them (changes can take up to an hour to appear).
    Global,
    /// One development guild: changes appear immediately.
    Guild(u64),
}

#[must_use]
pub fn registration_target(dev_guild: Option<u64>) -> Registration {
    dev_guild.map_or(Registration::Global, Registration::Guild)
}

/// An HTTP client for the Discord REST API with the bot token and application id. It makes no
/// network call. Share it with the delivery sink so both use one rate-limit bucket set.
pub fn bot_http(
    token: &SecretString,
    application_id: u64,
) -> Result<Arc<serenity::Http>, DiscordError> {
    if application_id == 0 {
        return Err(DiscordError::Login(
            "the application id is not valid".into(),
        ));
    }
    let http = serenity::Http::new(token.expose_secret());
    http.set_application_id(serenity::ApplicationId::new(application_id));
    Ok(Arc::new(http))
}

/// How long to wait for the gateway to close after a shutdown request.
const GATEWAY_CLOSE_GRACE: Duration = Duration::from_secs(5);

pub struct DiscordService {
    client: serenity::Client,
}

/// Selects the process-wide TLS crypto provider (aws-lc-rs, the same one `platform-eve` uses).
/// The gateway's rustls finds both `ring` and `aws-lc-rs` in the build and refuses to guess, so
/// the first TLS handshake would panic without this. Safe to call more than once.
pub fn install_tls_provider() {
    // `Err` means a provider is already installed, which is what we want.
    let _already_installed = rustls::crypto::aws_lc_rs::default_provider().install_default();
}

/// The error type every command returns.
pub type CommandError = Box<dyn std::error::Error + Send + Sync>;

async fn on_error<D>(error: poise::FrameworkError<'_, D, CommandError>) {
    match error {
        poise::FrameworkError::Command { error, ctx, .. } => {
            tracing::warn!(command = %ctx.command().name, error = %error, "command failed");
            // Never show internals to the user.
            let reply = ephemeral_reply("Something went wrong. Please try again in a moment.");
            if let Err(send_error) = ctx.send(reply).await {
                tracing::warn!(error = %send_error, "could not tell the user that a command failed");
            }
        }
        other => {
            if let Err(e) = poise::builtins::on_error(other).await {
                tracing::warn!(error = %e, "framework error could not be reported");
            }
        }
    }
}

impl DiscordService {
    /// Registers the commands over REST first, which proves the token and application id before
    /// anything else starts, then prepares the gateway client. Does not connect to the gateway yet.
    /// The client keeps its own HTTP client (and rate-limit buckets); the delivery sink uses another
    /// from [`bot_http`], which is fine at this volume.
    pub async fn connect(
        token: &SecretString,
        application_id: u64,
        commands: Vec<poise::Command<crate::BotData, CommandError>>,
        dev_guild: Option<u64>,
        data: crate::BotData,
    ) -> Result<DiscordService, DiscordError> {
        install_tls_provider();
        let http = bot_http(token, application_id)?;
        let registered = match registration_target(dev_guild) {
            Registration::Global => poise::builtins::register_globally(&http, &commands).await,
            Registration::Guild(id) => {
                poise::builtins::register_in_guild(&http, &commands, serenity::GuildId::new(id))
                    .await
            }
        };
        if let Err(error) = registered {
            tracing::warn!(error = %error, "discord command registration failed");
            return Err(DiscordError::Login(
                "commands could not be registered (check the bot token and application id)".into(),
            ));
        }
        let framework = poise::Framework::builder()
            .options(poise::FrameworkOptions {
                commands,
                event_handler: |framework, event| {
                    Box::pin(async move {
                        let data = framework.user_data;
                        let ctx = framework.serenity_context;
                        if let serenity::FullEvent::ShardStageUpdate { event } = event {
                            if let Some(health) = data.get::<crate::GatewayHealth>() {
                                health.observe(event.shard_id.0, event.new);
                            }
                        }
                        if let serenity::FullEvent::InteractionCreate {
                            interaction: serenity::Interaction::Component(button),
                        } = event
                        {
                            let id = &button.data.custom_id;
                            if let Some(handler) = id
                                .split_once(':')
                                .and_then(|(prefix, _)| data.actions.get(prefix))
                            {
                                if button.defer_ephemeral(ctx).await.is_ok() {
                                    let user = kernel::DiscordUserId::new(button.user.id.get());
                                    let text = handler.handle(user, id).await;
                                    let reply = serenity::EditInteractionResponse::new()
                                        .allowed_mentions(serenity::CreateAllowedMentions::new())
                                        .content(text.chars().take(1000).collect::<String>());
                                    if button.edit_response(ctx, reply).await.is_err() {
                                        tracing::warn!("could not reply to a notification action");
                                    }
                                }
                            }
                        }
                        Ok(())
                    })
                },
                on_error: |error| Box::pin(on_error(error)),
                ..Default::default()
            })
            .setup(move |_ctx, _ready, _framework| Box::pin(async move { Ok(data) }))
            .build();
        let client =
            serenity::ClientBuilder::new(token.expose_secret(), serenity::GatewayIntents::empty())
                .application_id(serenity::ApplicationId::new(application_id))
                .framework(framework)
                .await
                .map_err(|e| DiscordError::Login(format!("client could not be built: {e}")))?;
        Ok(DiscordService { client })
    }

    /// Runs the gateway connection until `shutdown` is cancelled or the connection fails.
    pub async fn run(mut self, shutdown: CancellationToken) -> Result<(), DiscordError> {
        let shards = self.client.shard_manager.clone();
        let start = self.client.start();
        tokio::pin!(start);
        tokio::select! {
            result = &mut start => result.map_err(|e| DiscordError::Run(e.to_string())),
            () = shutdown.cancelled() => {
                shards.shutdown_all().await;
                if tokio::time::timeout(GATEWAY_CLOSE_GRACE, &mut start).await.is_err() {
                    tracing::warn!("discord gateway did not close in time");
                }
                Ok(())
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn installing_the_tls_provider_twice_leaves_one_default() {
        install_tls_provider();
        install_tls_provider();
        assert!(rustls::crypto::CryptoProvider::get_default().is_some());
    }

    #[test]
    fn registration_is_global_unless_a_dev_guild_is_set() {
        assert_eq!(registration_target(None), Registration::Global);
        assert_eq!(registration_target(Some(42)), Registration::Guild(42));
    }

    #[test]
    fn errors_name_discord_and_never_echo_the_token() {
        let token = "super-secret-bot-token-value";
        let errors = [
            DiscordError::Login("registration was refused".into()),
            DiscordError::Run("gateway closed".into()),
        ];
        for e in errors {
            let shown = format!("{e} {e:?}");
            assert!(shown.to_lowercase().contains("discord"), "{shown}");
            assert!(!shown.contains(token));
        }
    }

    #[test]
    fn the_bot_http_client_carries_the_application_id_and_no_token_in_debug() {
        let token = secrecy::SecretString::from("super-secret-bot-token-value".to_owned());
        let http = bot_http(&token, 123_456_789_012_345_678).unwrap();
        assert_eq!(
            http.application_id().map(|id| id.get()),
            Some(123_456_789_012_345_678)
        );
        assert!(!format!("{http:?}").contains("super-secret-bot-token-value"));
    }

    #[test]
    fn a_zero_application_id_is_refused() {
        let token = secrecy::SecretString::from("t".to_owned());
        assert!(matches!(bot_http(&token, 0), Err(DiscordError::Login(_))));
    }
}
