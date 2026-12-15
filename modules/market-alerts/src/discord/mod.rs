//! Discord adapter: the alert commands. Only this folder imports `poise` (ADR 0018).

mod actions;
pub(crate) use actions::actions;
mod commands;
mod input;
mod render;

pub use commands::{commands, Error};
pub use render::notification;
