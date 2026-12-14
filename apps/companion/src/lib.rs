//! EVE Companion application: composition root, configuration and HTTP server.

/// Name of this crate, used by the scaffold smoke test.
pub fn crate_name() -> &'static str {
    "companion"
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn crate_name_is_companion() {
        assert_eq!(crate_name(), "companion");
    }
}
