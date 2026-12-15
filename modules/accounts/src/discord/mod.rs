//! Discord adapter: slash commands and button handling for the accounts module. Poise and
//! serenity types stay in this folder (ADR 0018).

mod commands;
mod custom_id;
mod render;

pub use commands::{commands, BotData, Error};
