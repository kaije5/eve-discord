//! The Discord side of start-up, behind a trait so tests never reach the network.

use std::sync::Arc;

use accounts::{AccountsService, DashboardLink};
use futures_util::future::BoxFuture;
use kernel::NotificationSink;
use market_alerts::AlertService;
use platform_discord::{bot_http, BotData, DiscordDirectSink, DiscordService, GatewayHealth};
use secrecy::{ExposeSecret, SecretString};
use tokio_util::sync::CancellationToken;

use crate::config::DiscordSection;
use crate::error::RunError;

/// A connected Discord client, ready to run.
pub trait DiscordRunner: Send {
    /// Runs until `shutdown` is cancelled or the connection fails.
    fn run(
        self: Box<Self>,
        shutdown: CancellationToken,
    ) -> BoxFuture<'static, Result<(), RunError>>;
}

/// The services the commands of every enabled module use.
#[derive(Clone)]
pub struct CommandServices {
    pub accounts: Arc<AccountsService>,
    pub alerts: Arc<AlertService>,
    /// Present only when the web interface is enabled; it adds `/eve-dashboard`.
    pub dashboard: Option<DashboardLink>,
    /// Updated by the gateway's stage events; read by monitoring.
    pub gateway: Arc<GatewayHealth>,
    /// Present only when logistics is enabled; it adds `/eve-trips` and its buttons.
    pub trips: Option<Arc<logistics::TripService>>,
    /// Finds a Discord user's workspace without creating one. Used by the trip buttons.
    pub workspaces: Arc<dyn kernel::DiscordWorkspaces>,
}

/// The slash commands of every enabled module. `/eve-dashboard` is included only with the web
/// interface, so disabling web removes it from Discord again.
#[must_use]
pub fn command_set(
    dashboard: bool,
    trips: bool,
) -> Vec<poise::Command<BotData, Box<dyn std::error::Error + Send + Sync>>> {
    let mut commands = accounts::commands();
    if dashboard {
        commands.push(accounts::dashboard_command());
    }
    commands.extend(market_alerts::commands());
    if trips {
        commands.extend(logistics::commands());
    }
    commands
}

/// How the app reaches Discord.
pub trait DiscordGateway: Send + Sync {
    /// Sends private messages. Makes no network call until used.
    fn sink(&self) -> Arc<dyn NotificationSink>;
    /// Logs in and registers the commands. Fails when the token or application id is refused, so
    /// a bad credential stops the app at start-up.
    fn connect(
        &self,
        services: CommandServices,
    ) -> BoxFuture<'_, Result<Box<dyn DiscordRunner>, RunError>>;
}

/// The real gateway over Serenity.
pub struct SerenityGateway {
    token: SecretString,
    application_id: u64,
    dev_guild: Option<u64>,
    sink: Arc<DiscordDirectSink>,
}

impl SerenityGateway {
    pub fn new(config: &DiscordSection) -> Result<Self, RunError> {
        let token = SecretString::from(config.bot_token.expose_secret().to_owned());
        let http = bot_http(&token, config.application_id)?;
        Ok(Self {
            token,
            application_id: config.application_id,
            dev_guild: config.dev_guild_id,
            sink: Arc::new(DiscordDirectSink::new(http)),
        })
    }
}

struct SerenityRunner(DiscordService);

impl DiscordRunner for SerenityRunner {
    fn run(
        self: Box<Self>,
        shutdown: CancellationToken,
    ) -> BoxFuture<'static, Result<(), RunError>> {
        Box::pin(async move { Ok(self.0.run(shutdown).await?) })
    }
}

impl DiscordGateway for SerenityGateway {
    fn sink(&self) -> Arc<dyn NotificationSink> {
        self.sink.clone()
    }

    fn connect(
        &self,
        services: CommandServices,
    ) -> BoxFuture<'_, Result<Box<dyn DiscordRunner>, RunError>> {
        Box::pin(async move {
            let commands = command_set(services.dashboard.is_some(), services.trips.is_some());
            let mut data = BotData::new()
                .with(services.accounts.clone())
                .with(services.gateway)
                .with_actions("market", services.alerts.clone())
                .with(services.alerts);
            if let Some(trips) = services.trips {
                let actions = Arc::new(logistics::TripActions::new(trips, services.workspaces));
                data = data
                    .with(Arc::new(logistics::discord::TripCommandAdmission(
                        services.accounts,
                    )))
                    .with_actions(logistics::ACTION_PREFIX, actions.clone())
                    .with(actions);
            }
            if let Some(link) = services.dashboard {
                data = data.with(Arc::new(link));
            }
            let service = DiscordService::connect(
                &self.token,
                self.application_id,
                commands,
                self.dev_guild,
                data,
            )
            .await?;
            Ok(Box::new(SerenityRunner(service)) as Box<dyn DiscordRunner>)
        })
    }
}
