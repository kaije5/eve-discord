use thiserror::Error;

/// A numeric id could not be stored in or read from SQLite's signed 64-bit integer.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Error)]
pub enum IdError {
    #[error("id does not fit in a signed 64-bit database integer")]
    Overflow,
    #[error("database id is negative")]
    Negative,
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

    proptest! {
        #[test]
        fn id_db_round_trip(v in 0u64..(1u64 << 63)) {
            let id = EveCharacterId::new(v);
            prop_assert_eq!(EveCharacterId::from_db(id.to_db().unwrap()).unwrap(), id);
        }
    }
}
