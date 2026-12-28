//! Contracts module (P04): the obligations a workspace owes or is owed, from ESI character
//! contracts and manual entries, with an honest appraisal of item exchanges, sealed courier
//! volume, deadlines, private reminders and a manual-review step after a contract settles.
//! Nothing here moves goods or ISK, and nothing creates stock (ADR 0031). Other modules are
//! reached only through `kernel` ports. Domain code knows no ESI, PostgreSQL or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod appraisal;
mod attention;
mod demand;
mod domain;
mod eraser;
mod error;
mod model;
mod pg;
mod reminders;
#[cfg(test)]
mod reminders_tests;
mod service;
#[cfg(test)]
mod service_tests;
mod source;
#[cfg(test)]
mod store_tests;
#[cfg(test)]
mod testkit;

pub use appraisal::{
    appraise, appraise_line, Appraisal, AppraisedLine, Basis, ItemKind, LineInput, LineStatus, Side,
};
pub use attention::ContractsAttention;
pub use demand::{DemandPublisher, MAX_HOLDS};
pub use domain::{
    deadline, normalize_status, perspective, phase, side_of, ContractKind, Perspective, Phase,
    Role, Status,
};
pub use eraser::ContractsEraser;
pub use error::ContractsError;
pub use model::{
    CommitReport, Evidence, EvidenceKind, Imported, ItemsState, NewItem, NewManual, Obligation,
    Origin, PendingReminder, SourceInfo, SyncCommit,
};
pub use pg::PgContractsStore;
pub use reminders::{ReminderReport, ReminderRunner};
pub use service::{ObligationsDeps, ObligationsService, MAX_MANUAL};
pub use source::{
    ContractsApi, ContractsSource, EsiContractsApi, CONTRACTS_FEATURE, CONTRACTS_SCOPE,
    MAX_ITEM_FETCHES,
};
