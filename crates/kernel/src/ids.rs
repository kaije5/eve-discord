use thiserror::Error;

/// A numeric id could not be stored in or read from PostgreSQL's signed 64-bit integer.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Error)]
pub enum IdError {
    #[error("id does not fit in a signed 64-bit database integer")]
    Overflow,
    #[error("database id is negative")]
    Negative,
    #[error("workspace id must be 32 lowercase hexadecimal characters")]
    InvalidWorkspace,
    #[error("grant id must be 32 lowercase hexadecimal characters")]
    InvalidGrant,
    #[error("reservation id must be 32 lowercase hexadecimal characters")]
    InvalidReservation,
}

macro_rules! wide_id {
    ($(#[$m:meta])* $name:ident) => {
        $(#[$m])*
        #[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
        pub struct $name(u64);

        impl $name {
            #[must_use]
            pub fn new(value: u64) -> Self {
                Self(value)
            }

            #[must_use]
            pub fn get(self) -> u64 {
                self.0
            }

            /// Converts to the `INTEGER` representation; never wraps.
            pub fn to_db(self) -> Result<i64, IdError> {
                i64::try_from(self.0).map_err(|_| IdError::Overflow)
            }

            /// Reads the `INTEGER` representation; negative values are an error.
            pub fn from_db(value: i64) -> Result<Self, IdError> {
                u64::try_from(value).map(Self).map_err(|_| IdError::Negative)
            }
        }
    };
}

wide_id!(/// A Discord user snowflake.
    DiscordUserId);
wide_id!(/// An EVE character id.
    EveCharacterId);

macro_rules! small_id {
    ($(#[$m:meta])* $name:ident) => {
        $(#[$m])*
        #[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
        pub struct $name(u32);

        impl $name {
            #[must_use]
            pub fn new(value: u32) -> Self {
                Self(value)
            }

            #[must_use]
            pub fn get(self) -> u32 {
                self.0
            }
        }
    };
}

small_id!(/// An EVE region id.
    RegionId);
small_id!(/// An EVE item type id.
    TypeId);

/// The owner of a player's private data (ADR 0028): 128 random bits as 32 lowercase hex
/// characters. It is an identifier, not a credential: knowing it grants nothing, every access is
/// authorized against the actor's own workspace.
#[derive(Debug, Clone, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct WorkspaceId(String);

impl WorkspaceId {
    const LEN: usize = 32;

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl std::str::FromStr for WorkspaceId {
    type Err = IdError;

    fn from_str(raw: &str) -> Result<Self, Self::Err> {
        let valid = raw.len() == Self::LEN
            && raw
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b));
        if valid {
            Ok(Self(raw.to_owned()))
        } else {
            Err(IdError::InvalidWorkspace)
        }
    }
}

impl std::fmt::Display for WorkspaceId {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.0)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    #[test]
    fn discord_id_round_trips_through_i64() {
        let id = DiscordUserId::new(123_456_789_012_345_678);
        assert_eq!(DiscordUserId::from_db(id.to_db().unwrap()).unwrap(), id);
    }

    #[test]
    fn discord_id_above_i64_max_is_rejected() {
        assert_eq!(DiscordUserId::new(u64::MAX).to_db(), Err(IdError::Overflow));
        assert_eq!(DiscordUserId::new(1 << 63).to_db(), Err(IdError::Overflow));
    }

    #[test]
    fn from_db_rejects_negative() {
        assert_eq!(DiscordUserId::from_db(-1), Err(IdError::Negative));
        assert_eq!(EveCharacterId::from_db(i64::MIN), Err(IdError::Negative));
    }

    #[test]
    fn small_ids_expose_their_value() {
        assert_eq!(RegionId::new(10_000_002).get(), 10_000_002);
        assert_eq!(TypeId::new(34).get(), 34);
    }

    #[test]
    fn workspace_id_accepts_32_lowercase_hex() {
        let raw = "0123456789abcdef0123456789abcdef";
        let id: WorkspaceId = raw.parse().unwrap();
        assert_eq!(id.as_str(), raw);
        assert_eq!(id.to_string(), raw);
    }

    #[test]
    fn workspace_id_rejects_other_shapes() {
        for raw in [
            "",
            "0123456789abcdef0123456789abcde",
            "0123456789abcdef0123456789abcdef0",
            "0123456789ABCDEF0123456789ABCDEF",
            "0123456789abcdef0123456789abcdeg",
            "../../etc/passwd0123456789abcdef",
        ] {
            assert_eq!(
                raw.parse::<WorkspaceId>(),
                Err(IdError::InvalidWorkspace),
                "{raw}"
            );
        }
    }

    proptest! {
        #[test]
        fn id_db_round_trip(v in 0u64..(1u64 << 63)) {
            let id = EveCharacterId::new(v);
            prop_assert_eq!(EveCharacterId::from_db(id.to_db().unwrap()).unwrap(), id);
        }
    }
}
