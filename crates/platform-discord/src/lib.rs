//! Discord transport: command registration helpers, private-message delivery and the gateway
//! service. Only this crate and module `discord` adapters import `poise` and `serenity` (ADR 0018).

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod contexts;
mod data;
mod delivery;
mod health;
mod service;

pub use contexts::{apply_contexts, ephemeral_reply};
pub use data::{ActionHandler, BotData, MissingService};
pub use delivery::{classify_send_failure, failure_from_error, DiscordDirectSink};
pub use health::GatewayHealth;
pub use serenity::gateway::ConnectionStage;
pub use service::{
    bot_http, registration_target, CommandError, DiscordError, DiscordService, Registration,
};
