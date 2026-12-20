//! Process-environment loading. Kept in its own test binary because it mutates the environment.
#![cfg(unix)]
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::ffi::OsString;
use std::os::unix::ffi::OsStringExt;

use base64::{engine::general_purpose::STANDARD, Engine};
use companion::config::{AppConfig, ConfigError};

fn set_valid_environment() {
    let pairs = [
        ("EVE_COMPANION__APP__ENVIRONMENT", "development".to_owned()),
        ("EVE_COMPANION__DISCORD__APPLICATION_ID", "123".to_owned()),
        ("EVE_COMPANION__DISCORD__BOT_TOKEN", "fake".to_owned()),
        ("EVE_COMPANION__EVE__CLIENT_ID", "fake".to_owned()),
        ("EVE_COMPANION__EVE__CLIENT_SECRET", "fake".to_owned()),
        (
            "EVE_COMPANION__EVE__REDIRECT_URI",
            "http://localhost:1/cb".to_owned(),
        ),
        (
            "EVE_COMPANION__APP__PUBLIC_BASE_URL",
            "http://localhost:1".to_owned(),
        ),
        (
            "EVE_COMPANION__SECURITY__ENCRYPTION_KEY",
            STANDARD.encode([7u8; 32]),
        ),
        (
            "EVE_COMPANION__REDIS__URL",
            "redis://127.0.0.1:6379".to_owned(),
        ),
        (
            "EVE_COMPANION__DATABASE__URL",
            "postgres://eve:fixture@127.0.0.1:5432/eve_companion".to_owned(),
        ),
    ];
    for (key, value) in pairs {
        std::env::set_var(key, value);
    }
}

#[test]
fn load_never_panics_on_non_utf8_environment_values() {
    set_valid_environment();

    // An unrelated variable that is not UTF-8 must not stop startup.
    std::env::set_var("UNRELATED_JUNK", OsString::from_vec(vec![0x66, 0xff, 0x6f]));
    assert!(AppConfig::load().is_ok());

    // A prefixed variable that is not UTF-8 is a configuration error naming the key,
    // and the value (which may be a secret) is never printed.
    let key = "EVE_COMPANION__DISCORD__BOT_TOKEN";
    std::env::set_var(key, OsString::from_vec(b"SENTINEL_SECRET\xff".to_vec()));
    let err = AppConfig::load().unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { key: ref got, .. } if got == key),
        "{err}"
    );
    assert!(!format!("{err} {err:?}").contains("SENTINEL"));
}
