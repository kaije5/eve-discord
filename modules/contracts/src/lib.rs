//! Contracts module (P04): the obligations a workspace owes or is owed, from ESI character
//! contracts and manual entries, with an honest appraisal of item exchanges, sealed courier
//! volume, deadlines, private reminders and a manual-review step after a contract settles.
//! Nothing here moves goods or ISK, and nothing creates stock (ADR 0031). Other modules are
//! reached only through `kernel` ports. Domain code knows no ESI, SQLite or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod appraisal;
mod domain;

pub use appraisal::{
    appraise, appraise_line, Appraisal, AppraisedLine, Basis, ItemKind, LineInput, LineStatus, Side,
};
pub use domain::{
    deadline, normalize_status, perspective, phase, side_of, ContractKind, Perspective, Phase,
    Role, Status,
};
