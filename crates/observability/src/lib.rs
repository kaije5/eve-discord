//! Logging and, later, metrics for EVE Companion.

/// Name of this crate, used by the scaffold smoke test.
pub fn crate_name() -> &'static str {
    "observability"
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn crate_name_is_observability() {
        assert_eq!(crate_name(), "observability");
    }
}
