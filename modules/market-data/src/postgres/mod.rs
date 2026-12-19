//! PostgreSQL adapters. Only this folder imports `sqlx`.

pub(crate) mod catalog;
pub(crate) mod collect;
pub(crate) mod history;
pub(crate) mod read;
pub(crate) mod search;
pub(crate) mod subscriptions;
