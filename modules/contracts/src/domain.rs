//! Pure contract rules: who is on which side, what the status means now, and when it is due.

use kernel::UnixMillis;

use crate::Side;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ContractKind {
    ItemExchange,
    Courier,
}

/// How the character relates to a contract. A contract the character merely sees is not one of
/// these: ownership is never inferred from visibility.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Role {
    Issuer,
    /// Offered to the character, not yet accepted.
    Assignee,
    Acceptor,
}

/// ESI's statuses folded into what the page needs.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Status {
    Outstanding,
    InProgress,
    Finished,
    /// Cancelled, rejected, failed, deleted or reversed.
    Closed,
}

/// What a contract is now, with the clock applied. ESI keeps `outstanding` after the expiry.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Phase {
    Open,
    Expired,
    InProgress,
    /// An accepted courier past its time to complete.
    Overdue,
    Settled,
    Closed,
}

/// ISK as the character sees it, in hundredths.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Perspective {
    pub isk_in: i64,
    pub isk_out: i64,
}

/// Milliseconds in a day, for "days to complete".
const DAY_MS: i64 = 86_400_000;

#[must_use]
pub fn normalize_status(raw: &str) -> Option<Status> {
    match raw {
        "outstanding" => Some(Status::Outstanding),
        "in_progress" => Some(Status::InProgress),
        "finished" | "finished_issuer" | "finished_contractor" => Some(Status::Finished),
        "cancelled" | "rejected" | "failed" | "deleted" | "reversed" => Some(Status::Closed),
        _ => None,
    }
}

/// ESI terms are the issuer's: the issuer receives `price` and pays `reward`; the assignee or
/// acceptor receives the reward and pays the price. Courier rewards follow the same rule.
#[must_use]
pub fn perspective(role: Role, price: i64, reward: i64) -> Perspective {
    match role {
        Role::Issuer => Perspective {
            isk_in: price,
            isk_out: reward,
        },
        Role::Assignee | Role::Acceptor => Perspective {
            isk_in: reward,
            isk_out: price,
        },
    }
}

/// Included items come from the issuer; the others are asked of the other side.
#[must_use]
pub fn side_of(role: Role, is_included: bool) -> Side {
    match (role, is_included) {
        (Role::Issuer, true) | (Role::Assignee | Role::Acceptor, false) => Side::Give,
        (Role::Issuer, false) | (Role::Assignee | Role::Acceptor, true) => Side::Receive,
    }
}

/// When the obligation must be settled: an open contract's expiry, or an accepted courier's
/// acceptance plus its days. Settled and closed contracts are not due.
#[must_use]
pub fn deadline(
    kind: ContractKind,
    status: Status,
    expires_at: UnixMillis,
    accepted_at: Option<UnixMillis>,
    days_to_complete: Option<u32>,
) -> Option<UnixMillis> {
    match status {
        Status::Outstanding => Some(expires_at),
        Status::InProgress if kind == ContractKind::Courier => {
            let accepted = accepted_at?;
            let span = i64::from(days_to_complete?).checked_mul(DAY_MS)?;
            accepted.as_i64().checked_add(span).map(UnixMillis)
        }
        Status::InProgress => Some(expires_at),
        Status::Finished | Status::Closed => None,
    }
}

#[must_use]
pub fn phase(status: Status, deadline: Option<UnixMillis>, now: UnixMillis) -> Phase {
    let late = deadline.is_some_and(|due| now >= due);
    match status {
        Status::Outstanding if late => Phase::Expired,
        Status::Outstanding => Phase::Open,
        // A courier is late strictly after its deadline, not at it.
        Status::InProgress if deadline.is_some_and(|due| now > due) => Phase::Overdue,
        Status::InProgress => Phase::InProgress,
        Status::Finished => Phase::Settled,
        Status::Closed => Phase::Closed,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const DAY: i64 = 86_400_000;

    #[test]
    fn statuses_fold_and_unknown_ones_are_not_guessed() {
        assert_eq!(normalize_status("outstanding"), Some(Status::Outstanding));
        assert_eq!(normalize_status("in_progress"), Some(Status::InProgress));
        for finished in ["finished", "finished_issuer", "finished_contractor"] {
            assert_eq!(normalize_status(finished), Some(Status::Finished));
        }
        for closed in ["cancelled", "rejected", "failed", "deleted", "reversed"] {
            assert_eq!(normalize_status(closed), Some(Status::Closed));
        }
        assert_eq!(normalize_status("teleported"), None);
    }

    #[test]
    fn the_issuer_receives_price_and_pays_reward_everyone_else_the_reverse() {
        let issuer = perspective(Role::Issuer, 1_000, 300);
        assert_eq!((issuer.isk_in, issuer.isk_out), (1_000, 300));
        for role in [Role::Assignee, Role::Acceptor] {
            let other = perspective(role, 1_000, 300);
            assert_eq!((other.isk_in, other.isk_out), (300, 1_000));
        }
    }

    #[test]
    fn included_items_are_given_by_the_issuer_and_received_by_the_other_side() {
        assert_eq!(side_of(Role::Issuer, true), Side::Give);
        assert_eq!(side_of(Role::Issuer, false), Side::Receive);
        assert_eq!(side_of(Role::Acceptor, true), Side::Receive);
        assert_eq!(side_of(Role::Assignee, false), Side::Give);
    }

    #[test]
    fn an_open_contract_is_due_at_its_expiry_and_an_accepted_courier_by_its_days() {
        let expires = UnixMillis(100 * DAY);
        let accepted = UnixMillis(10 * DAY);
        assert_eq!(
            deadline(
                ContractKind::Courier,
                Status::Outstanding,
                expires,
                None,
                Some(3)
            ),
            Some(expires)
        );
        assert_eq!(
            deadline(
                ContractKind::Courier,
                Status::InProgress,
                expires,
                Some(accepted),
                Some(3)
            ),
            Some(UnixMillis(13 * DAY))
        );
        // An accepted courier without its days has no deadline of its own.
        assert_eq!(
            deadline(
                ContractKind::Courier,
                Status::InProgress,
                expires,
                Some(accepted),
                None
            ),
            None
        );
        // Settled and closed contracts are not due.
        assert_eq!(
            deadline(
                ContractKind::ItemExchange,
                Status::Finished,
                expires,
                None,
                None
            ),
            None
        );
        assert_eq!(
            deadline(
                ContractKind::ItemExchange,
                Status::Closed,
                expires,
                None,
                None
            ),
            None
        );
    }

    #[test]
    fn expiry_is_applied_by_the_clock_not_by_esi() {
        let due = Some(UnixMillis(1_000));
        assert_eq!(
            phase(Status::Outstanding, due, UnixMillis(999)),
            Phase::Open
        );
        assert_eq!(
            phase(Status::Outstanding, due, UnixMillis(1_000)),
            Phase::Expired
        );
        assert_eq!(
            phase(Status::InProgress, due, UnixMillis(999)),
            Phase::InProgress
        );
        assert_eq!(
            phase(Status::InProgress, due, UnixMillis(1_001)),
            Phase::Overdue
        );
        assert_eq!(
            phase(Status::InProgress, None, UnixMillis(5)),
            Phase::InProgress
        );
        assert_eq!(
            phase(Status::Finished, due, UnixMillis(5_000)),
            Phase::Settled
        );
        assert_eq!(phase(Status::Closed, due, UnixMillis(5)), Phase::Closed);
    }
}
