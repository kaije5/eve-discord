//! Button identifiers. A custom id only says which action a button stands for and for whom it was
//! made; it is never proof of authorization. The handler compares the owner with the user who
//! actually pressed the button (master prompt section 8.8).

use kernel::DiscordUserId;

const PREFIX: &str = "acct";
/// Discord allows 100 characters.
const MAX_LEN: usize = 100;
const MAX_NONCE: usize = 32;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Action {
    ConfirmLogout,
    CancelLogout,
    ConfirmTest,
    CancelTest,
    ConfirmDeletion,
    CancelDeletion,
}

impl Action {
    fn token(self) -> &'static str {
        match self {
            Self::ConfirmLogout => "logout_yes",
            Self::CancelLogout => "logout_no",
            Self::ConfirmTest => "test_yes",
            Self::CancelTest => "test_no",
            Self::ConfirmDeletion => "delete_yes",
            Self::CancelDeletion => "delete_no",
        }
    }

    fn from_token(token: &str) -> Option<Self> {
        [
            Self::ConfirmLogout,
            Self::CancelLogout,
            Self::ConfirmTest,
            Self::CancelTest,
            Self::ConfirmDeletion,
            Self::CancelDeletion,
        ]
        .into_iter()
        .find(|a| a.token() == token)
    }
}

/// Why a button press was refused. The variants carry no ids.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Denied {
    Malformed,
    UnknownAction,
    WrongUser,
}

/// `acct:{action}:{owner}:{nonce}`. The nonce ties the button to one command invocation.
#[must_use]
pub fn encode(action: Action, owner: DiscordUserId, nonce: &str) -> String {
    format!("{PREFIX}:{}:{}:{nonce}", action.token(), owner.get())
}

/// Parses `custom_id` and checks that `actor`, the user who pressed the button, is its owner.
pub fn authorize(custom_id: &str, actor: DiscordUserId) -> Result<Action, Denied> {
    if custom_id.len() > MAX_LEN {
        return Err(Denied::Malformed);
    }
    let parts: Vec<&str> = custom_id.split(':').collect();
    let [prefix, action, owner, nonce] = parts.as_slice() else {
        return Err(Denied::Malformed);
    };
    if *prefix != PREFIX
        || nonce.is_empty()
        || nonce.len() > MAX_NONCE
        || !nonce.bytes().all(|b| b.is_ascii_alphanumeric())
    {
        return Err(Denied::Malformed);
    }
    let owner: u64 = owner.parse().map_err(|_| Denied::Malformed)?;
    let action = Action::from_token(action).ok_or(Denied::UnknownAction)?;
    if owner != actor.get() {
        return Err(Denied::WrongUser);
    }
    Ok(action)
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::DiscordUserId;

    fn u(n: u64) -> DiscordUserId {
        DiscordUserId::new(n)
    }

    #[test]
    fn encode_then_authorize_round_trips_for_owner() {
        for action in [
            Action::ConfirmLogout,
            Action::CancelLogout,
            Action::ConfirmTest,
            Action::CancelTest,
            Action::ConfirmDeletion,
            Action::CancelDeletion,
        ] {
            let id = encode(action, u(123_456_789_012_345_678), "99887766");
            assert_eq!(authorize(&id, u(123_456_789_012_345_678)), Ok(action));
        }
    }

    #[test]
    fn authorize_rejects_other_user() {
        for action in [Action::ConfirmLogout, Action::ConfirmDeletion] {
            let id = encode(action, u(1), "n1");
            assert_eq!(authorize(&id, u(2)), Err(Denied::WrongUser));
        }
    }

    #[test]
    fn authorize_rejects_malformed_unknown_and_oversized_ids() {
        let long = format!("acct:logout_yes:1:{}", "n".repeat(90));
        assert!(long.len() > 100);
        for (id, expected) in [
            ("", Denied::Malformed),
            ("other:logout_yes:1:n", Denied::Malformed),
            ("acct:logout_yes:abc:n", Denied::Malformed),
            ("acct:logout_yes:18446744073709551616:n", Denied::Malformed),
            ("acct:logout_yes:1", Denied::Malformed),
            ("acct:logout_yes:1:n:extra", Denied::Malformed),
            ("acct:logout_yes:1:", Denied::Malformed),
            ("acct:logout_yes:1:bad nonce", Denied::Malformed),
            (long.as_str(), Denied::Malformed),
            ("acct:format_disk:1:n", Denied::UnknownAction),
        ] {
            assert_eq!(authorize(id, u(1)), Err(expected), "{id:?}");
        }
    }

    #[test]
    fn custom_id_is_at_most_100_chars() {
        let id = encode(Action::ConfirmTest, u(u64::MAX), &"1".repeat(32));
        assert!(id.len() <= 100, "{}", id.len());
        assert_eq!(authorize(&id, u(u64::MAX)), Ok(Action::ConfirmTest));
    }

    #[test]
    fn a_denied_press_reveals_nothing_about_the_owner() {
        let id = encode(Action::ConfirmLogout, u(42_000_000_000_001), "n");
        let reason = format!("{:?}", authorize(&id, u(2)).unwrap_err());
        assert!(!reason.contains("42000000000001"));
    }
}
