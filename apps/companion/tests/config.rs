#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::time::Duration;

use base64::{engine::general_purpose::STANDARD, Engine};
use companion::config::{AppConfig, ConfigError, Environment, KNOWN_KEYS};
use secrecy::ExposeSecret;

const P: &str = "EVE_COMPANION__";

fn k(section: &str, name: &str) -> String {
    format!("{P}{section}__{name}")
}

fn valid_key() -> String {
    STANDARD.encode([7u8; 32])
}

fn required() -> Vec<(String, String)> {
    vec![
        (k("APP", "ENVIRONMENT"), "development".into()),
        (k("DISCORD", "APPLICATION_ID"), "123456789012345678".into()),
        (k("DISCORD", "BOT_TOKEN"), "fake-bot-token".into()),
        (k("EVE", "CLIENT_ID"), "fake-client-id".into()),
        (k("EVE", "CLIENT_SECRET"), "fake-client-secret".into()),
        (
            k("EVE", "REDIRECT_URI"),
            "http://localhost:10000/auth/callback".into(),
        ),
        (k("APP", "PUBLIC_BASE_URL"), "http://localhost:10000".into()),
        (k("SECURITY", "ENCRYPTION_KEY"), valid_key()),
        (k("REDIS", "URL"), "redis://127.0.0.1:6379".into()),
        (
            k("DATABASE", "URL"),
            "postgres://companion:pw@127.0.0.1:5432/companion".into(),
        ),
    ]
}

fn with(mut pairs: Vec<(String, String)>, key: &str, value: &str) -> Vec<(String, String)> {
    pairs.retain(|(existing, _)| existing != key);
    pairs.push((key.to_owned(), value.to_owned()));
    pairs
}

fn without(mut pairs: Vec<(String, String)>, key: &str) -> Vec<(String, String)> {
    pairs.retain(|(existing, _)| existing != key);
    pairs
}

#[test]
fn defaults_applied_with_only_required_keys() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert_eq!(cfg.app.environment, Environment::Development);
    assert_eq!(cfg.app.bind_addr.to_string(), "127.0.0.1:8080");
    assert_eq!(cfg.app.shutdown_timeout, Duration::from_secs(30));
    assert_eq!(cfg.app.log_level, "info");
    assert_eq!(cfg.market.default_region_id, 10_000_002);
    assert_eq!(cfg.market.supported_periods_days, vec![7, 14, 30, 90]);
    assert_eq!(cfg.market.alert_cooldown, Duration::from_secs(30 * 60));
    assert_eq!(cfg.market.freshness_limit, Duration::from_secs(15 * 60));
    assert_eq!(cfg.database.snapshot_retention_days, 30);
    assert_eq!(cfg.database.history_retention_days, 365);
    assert_eq!(cfg.database.job_retention_days, 14);
    assert_eq!(cfg.database.event_retention_days, 90);
    assert_eq!(cfg.security.oauth_state_ttl, Duration::from_secs(10 * 60));
    assert_eq!(cfg.discord.application_id, 123_456_789_012_345_678);
    assert_eq!(cfg.discord.bot_token.expose_secret(), "fake-bot-token");
    assert_eq!(cfg.security.encryption_key.expose(), &[7u8; 32]);
}

#[test]
fn missing_required_key_names_the_key() {
    for (key, _) in required() {
        let err = AppConfig::from_pairs(without(required(), &key)).unwrap_err();
        assert_eq!(err, ConfigError::Missing { key: key.clone() }, "for {key}");
        assert!(err.to_string().contains(&key));
    }
}

#[test]
fn empty_string_is_treated_as_missing() {
    for (key, _) in required() {
        let err = AppConfig::from_pairs(with(required(), &key, "")).unwrap_err();
        assert_eq!(err, ConfigError::Missing { key: key.clone() }, "for {key}");
        let err = AppConfig::from_pairs(with(required(), &key, "   ")).unwrap_err();
        assert_eq!(
            err,
            ConfigError::Missing { key: key.clone() },
            "whitespace for {key}"
        );
    }
}

#[test]
fn empty_optional_key_falls_back_to_default() {
    let cfg = AppConfig::from_pairs(with(required(), &k("APP", "BIND_ADDR"), "")).unwrap();
    assert_eq!(cfg.app.bind_addr.to_string(), "127.0.0.1:8080");
}

#[test]
fn surrounding_whitespace_is_trimmed() {
    let cfg = AppConfig::from_pairs(with(required(), &k("APP", "LOG_LEVEL"), "  WARN \n")).unwrap();
    assert_eq!(cfg.app.log_level, "warn");
}

#[test]
fn invalid_log_level_is_rejected() {
    let key = k("APP", "LOG_LEVEL");
    let err = AppConfig::from_pairs(with(required(), &key, "loud")).unwrap_err();
    assert!(matches!(err, ConfigError::Invalid { key: ref got, .. } if *got == key));
    for ok in ["trace", "debug", "info", "warn", "error"] {
        assert!(
            AppConfig::from_pairs(with(required(), &key, ok)).is_ok(),
            "{ok}"
        );
    }
}

#[test]
fn production_requires_https_public_base_url() {
    let prod = with(required(), &k("APP", "ENVIRONMENT"), "production");
    let err = AppConfig::from_pairs(prod.clone()).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("APP", "PUBLIC_BASE_URL"))
    );
    let https = with(
        prod,
        &k("APP", "PUBLIC_BASE_URL"),
        "https://example.ts.net:10000",
    );
    let err = AppConfig::from_pairs(https.clone()).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("EVE", "REDIRECT_URI")),
        "redirect uri must also be https in production: {err}"
    );
    let ok = with(
        https,
        &k("EVE", "REDIRECT_URI"),
        "https://example.ts.net:10000/auth/callback",
    );
    let ok = with(
        ok,
        &k("EVE", "USER_AGENT"),
        "eve-companion/0.1 (ops@example.invalid)",
    );
    assert!(AppConfig::from_pairs(ok).is_ok());
}

#[test]
fn production_requires_an_esi_user_agent_with_a_contact() {
    let prod = [
        (k("APP", "ENVIRONMENT"), "production"),
        (k("APP", "PUBLIC_BASE_URL"), "https://example.ts.net:10000"),
        (
            k("EVE", "REDIRECT_URI"),
            "https://example.ts.net:10000/auth/callback",
        ),
    ]
    .into_iter()
    .fold(required(), |pairs, (key, value)| with(pairs, &key, value));
    for agent in [None, Some("eve-companion/0.1"), Some("my-app")] {
        let pairs = match agent {
            Some(a) => with(prod.clone(), &k("EVE", "USER_AGENT"), a),
            None => prod.clone(),
        };
        let err = AppConfig::from_pairs(pairs).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("EVE", "USER_AGENT")),
            "{agent:?}: {err}"
        );
    }
    for agent in [
        "eve-companion/0.1 (ops@example.invalid)",
        "eve-companion/0.1 (+https://example.invalid/contact)",
    ] {
        let cfg =
            AppConfig::from_pairs(with(prod.clone(), &k("EVE", "USER_AGENT"), agent)).unwrap();
        assert_eq!(cfg.eve.user_agent, agent);
    }
    // Development keeps the generic default.
    assert!(AppConfig::from_pairs(required()).is_ok());
}

#[test]
fn development_allows_http() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert_eq!(cfg.app.public_base_url.scheme(), "http");
}

#[test]
fn unknown_environment_is_rejected() {
    let err =
        AppConfig::from_pairs(with(required(), &k("APP", "ENVIRONMENT"), "staging")).unwrap_err();
    assert!(matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("APP", "ENVIRONMENT")));
}

#[test]
fn encryption_key_must_be_32_bytes_base64() {
    let key = k("SECURITY", "ENCRYPTION_KEY");
    for bad in [
        STANDARD.encode([1u8; 31]),
        STANDARD.encode([1u8; 33]),
        "not base64 at all!".to_owned(),
    ] {
        let err = AppConfig::from_pairs(with(required(), &key, &bad)).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { key: ref got, .. } if *got == key),
            "{bad}"
        );
    }
}

#[test]
fn bind_addr_must_parse() {
    let key = k("APP", "BIND_ADDR");
    assert!(AppConfig::from_pairs(with(required(), &key, "nonsense")).is_err());
    let cfg = AppConfig::from_pairs(with(required(), &key, "0.0.0.0:9000")).unwrap();
    assert_eq!(cfg.app.bind_addr.port(), 9000);
}

#[test]
fn durations_and_counts_must_be_positive() {
    for key in [
        k("APP", "SHUTDOWN_TIMEOUT_SECS"),
        k("SECURITY", "OAUTH_STATE_TTL_SECS"),
        k("MARKET", "ALERT_COOLDOWN_SECS"),
        k("WORKERS", "GLOBAL_CONCURRENCY"),
        k("DATABASE", "MAX_CONNECTIONS"),
        k("DATABASE", "ACQUIRE_TIMEOUT_MS"),
        k("DATABASE", "STATEMENT_TIMEOUT_MS"),
        k("DATABASE", "LOCK_TIMEOUT_MS"),
        k("DATABASE", "IDLE_IN_TRANSACTION_TIMEOUT_MS"),
    ] {
        for bad in ["0", "-5", "abc"] {
            assert!(
                AppConfig::from_pairs(with(required(), &key, bad)).is_err(),
                "{key}={bad}"
            );
        }
    }
}

#[test]
fn supported_periods_parse_and_validate() {
    let key = k("MARKET", "SUPPORTED_PERIODS_DAYS");
    let cfg = AppConfig::from_pairs(with(required(), &key, "7, 30")).unwrap();
    assert_eq!(cfg.market.supported_periods_days, vec![7, 30]);
    for bad in ["", "7,,30", "0", "7,x", "9999"] {
        let result = AppConfig::from_pairs(with(required(), &key, bad));
        if bad.is_empty() {
            assert_eq!(
                result.unwrap().market.supported_periods_days,
                vec![7, 14, 30, 90]
            );
        } else {
            assert!(result.is_err(), "{bad}");
        }
    }
}

#[test]
fn discord_application_id_must_be_a_nonzero_u64() {
    let key = k("DISCORD", "APPLICATION_ID");
    for bad in ["0", "-1", "abc", "18446744073709551616"] {
        assert!(
            AppConfig::from_pairs(with(required(), &key, bad)).is_err(),
            "{bad}"
        );
    }
    assert!(AppConfig::from_pairs(with(required(), &key, "18446744073709551615")).is_ok());
}

#[test]
fn compatibility_date_must_be_a_calendar_shaped_date() {
    let key = k("EVE", "COMPATIBILITY_DATE");
    for bad in [
        "2026-13-01",
        "2026-12-32",
        "20261201",
        "2026-1-1",
        "yesterday",
    ] {
        assert!(
            AppConfig::from_pairs(with(required(), &key, bad)).is_err(),
            "{bad}"
        );
    }
    assert!(AppConfig::from_pairs(with(required(), &key, "2026-12-01")).is_ok());
}

#[test]
fn unknown_prefixed_key_is_rejected_but_foreign_keys_are_ignored() {
    let typo = k("APP", "BIND_ADRR");
    let err = AppConfig::from_pairs(with(required(), &typo, "x")).unwrap_err();
    assert!(matches!(err, ConfigError::Invalid { ref key, .. } if *key == typo));
    let mut pairs = required();
    pairs.push(("PATH".into(), "/usr/bin".into()));
    assert!(AppConfig::from_pairs(pairs).is_ok());
}

#[test]
fn debug_output_and_errors_never_contain_secrets() {
    let secrets = [
        ("BOT_TOKEN", "DISCORD", "SENTINEL_BOT_TOKEN_123"),
        ("CLIENT_SECRET", "EVE", "SENTINEL_EVE_SECRET_456"),
    ];
    let mut pairs = required();
    for (name, section, value) in secrets {
        pairs = with(pairs, &k(section, name), value);
    }
    pairs = with(
        pairs,
        &k("REDIS", "URL"),
        "redis://:SENTINEL_REDIS_PW_789@127.0.0.1:6379",
    );
    let key_text = valid_key();
    let cfg = AppConfig::from_pairs(pairs.clone()).unwrap();
    let debug = format!("{cfg:?}");
    for needle in [
        "SENTINEL_BOT_TOKEN_123",
        "SENTINEL_EVE_SECRET_456",
        "SENTINEL_REDIS_PW_789",
    ] {
        assert!(!debug.contains(needle), "{needle} leaked in Debug");
    }
    assert!(!debug.contains(&key_text), "encryption key leaked in Debug");

    // Invalid values must not be echoed in error messages either.
    for (key, bad) in [
        (k("SECURITY", "ENCRYPTION_KEY"), "SENTINEL_BAD_KEY_999"),
        (k("APP", "LOG_LEVEL"), "SENTINEL_BAD_LEVEL_999"),
        (k("REDIS", "URL"), "SENTINEL_BAD_URL_999"),
        (k("DISCORD", "APPLICATION_ID"), "SENTINEL_BAD_ID_999"),
    ] {
        let err = AppConfig::from_pairs(with(pairs.clone(), &key, bad)).unwrap_err();
        assert!(!err.to_string().contains("SENTINEL"), "{key}: {err}");
        assert!(!format!("{err:?}").contains("SENTINEL"), "{key}: {err:?}");
    }
}

fn env_example_pairs() -> Vec<(String, String)> {
    let text = std::fs::read_to_string(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.env.example"))
        .unwrap();
    text.lines()
        .map(str::trim)
        .filter(|l| !l.is_empty() && !l.starts_with('#'))
        .filter_map(|l| l.split_once('='))
        .map(|(k, v)| (k.trim().to_owned(), v.trim().to_owned()))
        .collect()
}

#[test]
fn env_example_placeholder_key_is_rejected_and_valid_key_makes_it_load() {
    let pairs = env_example_pairs();
    assert!(
        AppConfig::from_pairs(pairs.clone()).is_err(),
        "placeholder key must not load"
    );
    let fixed = with(pairs, &k("SECURITY", "ENCRYPTION_KEY"), &valid_key());
    AppConfig::from_pairs(fixed).unwrap();
}

#[test]
fn env_example_documents_every_known_key() {
    let text = std::fs::read_to_string(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.env.example"))
        .unwrap();
    for key in KNOWN_KEYS {
        assert!(text.contains(key), "{key} missing from .env.example");
    }
}

#[test]
fn configuration_doc_documents_every_known_key() {
    let text = std::fs::read_to_string(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../docs/operations/configuration.md"
    ))
    .unwrap();
    for key in KNOWN_KEYS {
        assert!(text.contains(key), "{key} missing from configuration.md");
    }
}

#[test]
fn malformed_redis_urls_are_rejected_without_echoing_them() {
    let key = k("REDIS", "URL");
    for bad in [
        "redis://SENTINEL_HOST:notaport",
        "redis://SENTINEL_HOST:99999",
        "redis://",
        "redis:///0",
        "redis://:SENTINEL_PW@",
        "redis://:SENTINEL_PW@:6379",
        "redis://SENTINEL host:6379",
        "rediss://SENTINEL_HOST:-1",
        "redis:SENTINEL_HOST",
        "http://SENTINEL_HOST:6379",
    ] {
        let err = AppConfig::from_pairs(with(required(), &key, bad)).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { key: ref got, .. } if *got == key),
            "{bad}: {err}"
        );
        assert!(!err.to_string().contains("SENTINEL"), "{bad}: {err}");
        assert!(!format!("{err:?}").contains("SENTINEL"), "{bad}: {err:?}");
    }
}

#[test]
fn well_formed_redis_urls_are_accepted() {
    let key = k("REDIS", "URL");
    for good in [
        "redis://127.0.0.1:6379",
        "redis://redis",
        "rediss://:s3cret@redis.example.org:6380/2",
        "redis://user:pw@[::1]:6379/0",
    ] {
        assert!(
            AppConfig::from_pairs(with(required(), &key, good)).is_ok(),
            "{good}"
        );
    }
}

#[test]
fn new_worker_keys_have_documented_defaults() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert_eq!(cfg.workers.retry_base, Duration::from_secs(5));
    assert_eq!(cfg.workers.retry_max, Duration::from_secs(600));
    assert_eq!(cfg.workers.reclaim_idle, Duration::from_secs(120));
    assert_eq!(cfg.workers.outbox_batch_size, 100);
    assert_eq!(cfg.workers.outbox_poll_interval, Duration::from_millis(500));
    assert_eq!(cfg.workers.backpressure_limit, 5_000);
}

#[test]
fn reclaim_idle_must_exceed_execution_timeout() {
    let pairs = with(required(), &k("WORKERS", "EXECUTION_TIMEOUT_SECS"), "200");
    let err = AppConfig::from_pairs(pairs).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("WORKERS", "RECLAIM_IDLE_SECS")),
        "{err}"
    );
    let ok = with(
        with(required(), &k("WORKERS", "EXECUTION_TIMEOUT_SECS"), "200"),
        &k("WORKERS", "RECLAIM_IDLE_SECS"),
        "300",
    );
    AppConfig::from_pairs(ok).unwrap();
}

#[test]
fn retry_base_must_not_exceed_retry_max() {
    let pairs = with(required(), &k("WORKERS", "RETRY_BASE_SECS"), "9999");
    let err = AppConfig::from_pairs(pairs).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("WORKERS", "RETRY_BASE_SECS")),
        "{err}"
    );
}

#[test]
fn lease_ttl_must_not_exceed_reclaim_idle() {
    let pairs = with(required(), &k("REDIS", "LEASE_TTL_SECS"), "300");
    let err = AppConfig::from_pairs(pairs).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if key == &k("REDIS", "LEASE_TTL_SECS")),
        "{err}"
    );
    let ok = with(required(), &k("REDIS", "LEASE_TTL_SECS"), "120");
    AppConfig::from_pairs(ok).unwrap();
}

#[test]
fn scopes_default_to_empty() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(cfg.eve.scopes.is_empty());
}

#[test]
fn scopes_are_split_on_whitespace() {
    let pairs = with(
        required(),
        &k("EVE", "SCOPES"),
        "  publicData   esi-wallet.read_character_wallet.v1 ",
    );
    let cfg = AppConfig::from_pairs(pairs).unwrap();
    assert_eq!(
        cfg.eve.scopes,
        vec!["publicData", "esi-wallet.read_character_wallet.v1"]
    );
}

#[test]
fn invalid_scope_is_rejected_naming_the_key_but_not_the_value() {
    let key = k("EVE", "SCOPES");
    let err = AppConfig::from_pairs(with(required(), &key, "publicData bad;scope")).unwrap_err();
    let shown = err.to_string();
    assert!(shown.contains(&key), "{shown}");
    assert!(!shown.contains("bad;scope"), "{shown}");
}

#[test]
fn more_than_20_scopes_is_rejected() {
    let key = k("EVE", "SCOPES");
    let many = (0..21)
        .map(|i| format!("scope{i}"))
        .collect::<Vec<_>>()
        .join(" ");
    let err = AppConfig::from_pairs(with(required(), &key, &many)).unwrap_err();
    assert!(err.to_string().contains(&key));
    let twenty = (0..20)
        .map(|i| format!("scope{i}"))
        .collect::<Vec<_>>()
        .join(" ");
    assert_eq!(
        AppConfig::from_pairs(with(required(), &key, &twenty))
            .unwrap()
            .eve
            .scopes
            .len(),
        20
    );
}

#[test]
fn market_collection_defaults_and_limits() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert_eq!(cfg.market.orders_refresh.as_secs(), 300);
    assert_eq!(cfg.market.token_reserve, 600);
    assert_eq!(cfg.market.sde_sync_interval.as_secs(), 86_400);
}

#[test]
fn orders_refresh_below_300_rejected() {
    let key = k("MARKET", "ORDERS_REFRESH_SECS");
    for bad in ["0", "299", "abc"] {
        assert!(
            AppConfig::from_pairs(with(required(), &key, bad)).is_err(),
            "{bad}"
        );
    }
    let cfg = AppConfig::from_pairs(with(required(), &key, "600")).unwrap();
    assert_eq!(cfg.market.orders_refresh.as_secs(), 600);
}

#[test]
fn token_reserve_and_sde_interval_must_be_positive() {
    for name in ["TOKEN_RESERVE", "SDE_SYNC_INTERVAL_SECS"] {
        let key = k("MARKET", name);
        assert!(AppConfig::from_pairs(with(required(), &key, "0")).is_err());
        assert!(AppConfig::from_pairs(with(required(), &key, "10")).is_ok());
    }
}

fn write_env(dir: &tempfile::TempDir, text: &str) -> std::path::PathBuf {
    let path = dir.path().join(".env");
    std::fs::write(&path, text).unwrap();
    path
}

fn env_lines(pairs: &[(String, String)]) -> String {
    pairs
        .iter()
        .map(|(k, v)| format!("{k}={v}\n"))
        .collect::<String>()
}

#[test]
fn env_file_values_load_and_process_environment_wins() {
    let dir = tempfile::tempdir().unwrap();
    let mut text = env_lines(&required());
    text.push_str(&format!("{}=debug\n", k("APP", "LOG_LEVEL")));
    let path = write_env(&dir, &text);
    let process = vec![(k("APP", "LOG_LEVEL"), "warn".to_owned())];
    let config = AppConfig::load_with(&path, process).unwrap();
    assert_eq!(config.app.log_level, "warn");
    assert_eq!(config.discord.bot_token.expose_secret(), "fake-bot-token");
}

#[test]
fn missing_env_file_is_not_an_error() {
    let dir = tempfile::tempdir().unwrap();
    let config = AppConfig::load_with(&dir.path().join(".env"), required()).unwrap();
    assert_eq!(config.app.environment, Environment::Development);
}

#[test]
fn malformed_env_file_names_the_line_and_loads_nothing() {
    let dir = tempfile::tempdir().unwrap();
    let mut text = env_lines(&required());
    text.push_str("this line is broken s3cr3t-value\n");
    let path = write_env(&dir, &text);
    let err = AppConfig::load_with(&path, Vec::new()).unwrap_err();
    let shown = err.to_string();
    let line = required().len() + 1;
    assert!(shown.contains(".env"), "{shown}");
    assert!(shown.contains(&format!("line {line}")), "{shown}");
    assert!(!shown.contains("s3cr3t"), "value leaked: {shown}");
    assert!(!shown.contains("missing"), "half-loaded: {shown}");
}

#[test]
fn web_is_off_by_default_with_a_twelve_hour_session() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.web.enabled);
    assert_eq!(cfg.web.session_ttl, Duration::from_secs(12 * 3600));
}

#[test]
fn web_can_be_enabled_with_a_shorter_session() {
    let pairs = with(required(), &k("WEB", "ENABLED"), "true");
    let pairs = with(pairs, &k("WEB", "SESSION_TTL_SECS"), "3600");
    let cfg = AppConfig::from_pairs(pairs).unwrap();
    assert!(cfg.web.enabled);
    assert_eq!(cfg.web.session_ttl, Duration::from_secs(3600));
}

#[test]
fn web_settings_that_are_not_understood_are_rejected_naming_the_key() {
    for (name, value) in [
        ("ENABLED", "yes"),
        ("ENABLED", "1"),
        ("SESSION_TTL_SECS", "0"),
        ("SESSION_TTL_SECS", "-5"),
        ("SESSION_TTL_SECS", "604801"),
        ("SESSION_TTL_SECS", "soon"),
    ] {
        let key = k("WEB", name);
        let err = AppConfig::from_pairs(with(required(), &key, value)).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { key: ref got, .. } if *got == key),
            "{name}={value}: {err}"
        );
    }
}

#[test]
fn web_needs_the_eve_callback_on_the_public_origin_so_the_login_cookie_comes_back() {
    let web = with(required(), &k("WEB", "ENABLED"), "true");
    let other_host = with(
        web.clone(),
        &k("EVE", "REDIRECT_URI"),
        "http://localhost:10001/auth/callback",
    );
    let err = AppConfig::from_pairs(other_host.clone()).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("WEB", "ENABLED")),
        "{err}"
    );
    // The same address without web stays valid: the Discord-only setup is unchanged.
    let without_web = without(other_host, &k("WEB", "ENABLED"));
    assert!(AppConfig::from_pairs(without_web).is_ok());
}

#[test]
fn web_keeps_the_api_prefix_free_of_the_eve_callback() {
    let pairs = with(required(), &k("WEB", "ENABLED"), "true");
    let pairs = with(
        pairs,
        &k("EVE", "REDIRECT_URI"),
        "http://localhost:10000/api/v1/callback",
    );
    let err = AppConfig::from_pairs(pairs).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("EVE", "REDIRECT_URI")),
        "{err}"
    );
}

#[test]
fn sign_in_starts_are_limited_per_address_and_no_forwarded_header_is_trusted_by_default() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert_eq!(cfg.web.sign_in_per_address_per_minute, 20);
    assert!(cfg.web.trusted_proxies.is_empty());
}

#[test]
fn trusted_proxies_and_the_address_limit_can_be_set() {
    let pairs = with(
        required(),
        &k("WEB", "TRUSTED_PROXIES"),
        "127.0.0.1, 10.0.0.0/8 ,fd00::/8",
    );
    let pairs = with(pairs, &k("WEB", "SIGN_IN_PER_ADDRESS_PER_MINUTE"), "5");
    let cfg = AppConfig::from_pairs(pairs).unwrap();
    assert_eq!(cfg.web.sign_in_per_address_per_minute, 5);
    for trusted in ["127.0.0.1", "10.20.30.40", "fd12::1"] {
        assert!(cfg.web.trusted_proxies.contains(trusted.parse().unwrap()));
    }
    assert!(!cfg
        .web
        .trusted_proxies
        .contains("203.0.113.9".parse().unwrap()));
}

#[test]
fn unreadable_proxy_lists_and_limits_are_rejected_naming_the_key() {
    for (name, value) in [
        ("TRUSTED_PROXIES", "10.0.0.0/33"),
        ("TRUSTED_PROXIES", "proxy.example"),
        ("TRUSTED_PROXIES", "10.0.0.1,,10.0.0.2"),
        // Trusting every address would let any client choose its own.
        ("TRUSTED_PROXIES", "0.0.0.0/0"),
        ("TRUSTED_PROXIES", "::/0"),
        ("SIGN_IN_PER_ADDRESS_PER_MINUTE", "0"),
        ("SIGN_IN_PER_ADDRESS_PER_MINUTE", "-1"),
        ("SIGN_IN_PER_ADDRESS_PER_MINUTE", "many"),
    ] {
        let key = k("WEB", name);
        let err = AppConfig::from_pairs(with(required(), &key, value)).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { key: ref got, .. } if *got == key),
            "{name}={value}: {err}"
        );
    }
}

#[test]
fn web_assets_default_to_the_web_directory_and_can_be_moved() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert_eq!(cfg.web.assets_dir, std::path::PathBuf::from("web"));
    let moved = with(required(), &k("WEB", "ASSETS_DIR"), "/srv/companion/web");
    let cfg = AppConfig::from_pairs(moved).unwrap();
    assert_eq!(
        cfg.web.assets_dir,
        std::path::PathBuf::from("/srv/companion/web")
    );
}

#[test]
fn web_keeps_the_app_prefix_free_of_the_eve_callback() {
    let web = with(required(), &k("WEB", "ENABLED"), "true");
    for path in ["/app", "/app/", "/app/callback"] {
        let pairs = with(
            web.clone(),
            &k("EVE", "REDIRECT_URI"),
            &format!("http://localhost:10000{path}"),
        );
        let err = AppConfig::from_pairs(pairs).unwrap_err().to_string();
        assert!(err.contains("EVE__REDIRECT_URI"), "{path}: {err}");
    }
    // /application only shares letters with the prefix and stays valid.
    let ok = with(
        web,
        &k("EVE", "REDIRECT_URI"),
        "http://localhost:10000/application/cb",
    );
    assert!(AppConfig::from_pairs(ok).is_ok());
}

fn web_on(pairs: Vec<(String, String)>) -> Vec<(String, String)> {
    with(pairs, &k("WEB", "ENABLED"), "true")
}

#[test]
fn grants_disabled_by_default() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.grants.enabled);
    assert!(cfg.security.previous_encryption_key.is_none());
}

#[test]
fn grants_enabled_without_web_is_a_config_error() {
    let err = AppConfig::from_pairs(with(required(), &k("GRANTS", "ENABLED"), "true")).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("GRANTS", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("WEB__ENABLED"), "{err}");
}

#[test]
fn grants_enabled_with_web_loads() {
    let pairs = with(web_on(required()), &k("GRANTS", "ENABLED"), "true");
    assert!(AppConfig::from_pairs(pairs).unwrap().grants.enabled);
}

#[test]
fn grants_enabled_accepts_only_true_or_false() {
    for bad in ["yes", "1", "TRUE", "on"] {
        let err = AppConfig::from_pairs(with(web_on(required()), &k("GRANTS", "ENABLED"), bad))
            .unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("GRANTS", "ENABLED")),
            "{bad}: {err}"
        );
    }
}

#[test]
fn previous_key_is_optional_and_loaded_when_valid() {
    let other = STANDARD.encode([8u8; 32]);
    let cfg = AppConfig::from_pairs(with(
        required(),
        &k("SECURITY", "ENCRYPTION_KEY_PREVIOUS"),
        &other,
    ))
    .unwrap();
    assert_eq!(
        cfg.security.previous_encryption_key.unwrap().expose(),
        &[8u8; 32]
    );
}

#[test]
fn previous_key_equal_to_current_is_a_config_error() {
    let err = AppConfig::from_pairs(with(
        required(),
        &k("SECURITY", "ENCRYPTION_KEY_PREVIOUS"),
        &valid_key(),
    ))
    .unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. }
            if *key == k("SECURITY", "ENCRYPTION_KEY_PREVIOUS")),
        "{err}"
    );
    assert!(!err.to_string().contains(&valid_key()));
}

#[test]
fn a_malformed_previous_key_is_rejected_without_echoing_it() {
    for bad in ["SENTINEL_NOT_BASE64!", &STANDARD.encode([1u8; 16])] {
        let err = AppConfig::from_pairs(with(
            required(),
            &k("SECURITY", "ENCRYPTION_KEY_PREVIOUS"),
            bad,
        ))
        .unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. }
                if *key == k("SECURITY", "ENCRYPTION_KEY_PREVIOUS")),
            "{err}"
        );
        assert!(!format!("{err} {err:?}").contains(bad));
    }
}

#[test]
fn inventory_is_off_by_default_and_reservations_default_on() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.inventory.enabled);
    assert!(cfg.inventory.reservations_enabled);
}

#[test]
fn inventory_enabled_without_web_is_a_config_error() {
    let err =
        AppConfig::from_pairs(with(required(), &k("INVENTORY", "ENABLED"), "true")).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INVENTORY", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("WEB__ENABLED"), "{err}");
}

#[test]
fn inventory_enabled_with_web_loads_without_grants() {
    let pairs = with(web_on(required()), &k("INVENTORY", "ENABLED"), "true");
    let cfg = AppConfig::from_pairs(pairs).unwrap();
    assert!(cfg.inventory.enabled && !cfg.grants.enabled);
}

#[test]
fn inventory_switches_accept_only_true_or_false() {
    for name in ["ENABLED", "RESERVATIONS_ENABLED"] {
        for bad in ["yes", "1", "TRUE"] {
            let err = AppConfig::from_pairs(with(web_on(required()), &k("INVENTORY", name), bad))
                .unwrap_err();
            assert!(
                matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INVENTORY", name)),
                "{name} {bad}: {err}"
            );
        }
    }
    let off = with(
        web_on(required()),
        &k("INVENTORY", "RESERVATIONS_ENABLED"),
        "false",
    );
    assert!(
        !AppConfig::from_pairs(off)
            .unwrap()
            .inventory
            .reservations_enabled
    );
}

#[test]
fn contracts_are_off_by_default_with_imports_and_reminders_on() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.contracts.enabled);
    assert!(cfg.contracts.imports_enabled && cfg.contracts.reminders_enabled);
}

#[test]
fn contracts_enabled_without_web_is_a_config_error() {
    let err =
        AppConfig::from_pairs(with(required(), &k("CONTRACTS", "ENABLED"), "true")).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("CONTRACTS", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("WEB__ENABLED"), "{err}");
}

#[test]
fn contracts_imports_and_reminders_switch_off_independently() {
    let base = with(web_on(required()), &k("CONTRACTS", "ENABLED"), "true");
    let no_imports = AppConfig::from_pairs(with(
        base.clone(),
        &k("CONTRACTS", "IMPORTS_ENABLED"),
        "false",
    ))
    .unwrap();
    assert!(!no_imports.contracts.imports_enabled && no_imports.contracts.reminders_enabled);
    let no_reminders =
        AppConfig::from_pairs(with(base, &k("CONTRACTS", "REMINDERS_ENABLED"), "false")).unwrap();
    assert!(no_reminders.contracts.imports_enabled && !no_reminders.contracts.reminders_enabled);
}

#[test]
fn contracts_switches_accept_only_true_or_false() {
    for name in ["ENABLED", "IMPORTS_ENABLED", "REMINDERS_ENABLED"] {
        for bad in ["yes", "1", "TRUE"] {
            let err = AppConfig::from_pairs(with(web_on(required()), &k("CONTRACTS", name), bad))
                .unwrap_err();
            assert!(
                matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("CONTRACTS", name)),
                "{name} {bad}: {err}"
            );
        }
    }
}

#[test]
fn finance_is_off_by_default_with_imports_on() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.finance.enabled);
    assert!(cfg.finance.imports_enabled);
}

#[test]
fn finance_enabled_without_web_is_a_config_error() {
    let err =
        AppConfig::from_pairs(with(required(), &k("FINANCE", "ENABLED"), "true")).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("FINANCE", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("WEB__ENABLED"), "{err}");
}

#[test]
fn finance_imports_switch_off_without_turning_the_module_off() {
    let base = with(web_on(required()), &k("FINANCE", "ENABLED"), "true");
    let cfg = AppConfig::from_pairs(with(base, &k("FINANCE", "IMPORTS_ENABLED"), "false")).unwrap();
    assert!(cfg.finance.enabled && !cfg.finance.imports_enabled);
}

#[test]
fn finance_switches_accept_only_true_or_false() {
    for name in ["ENABLED", "IMPORTS_ENABLED"] {
        for bad in ["yes", "1", "TRUE"] {
            let err = AppConfig::from_pairs(with(web_on(required()), &k("FINANCE", name), bad))
                .unwrap_err();
            assert!(
                matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("FINANCE", name)),
                "{name} {bad}: {err}"
            );
        }
    }
}

#[test]
fn logistics_defaults_are_off_with_dispatch_on_and_four_hour_exit() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.logistics.enabled);
    assert!(cfg.logistics.dispatch_enabled);
    assert_eq!(
        cfg.logistics.exit_stale_after,
        std::time::Duration::from_secs(240 * 60)
    );
}

#[test]
fn logistics_needs_web_and_inventory() {
    let on = with(required(), &k("LOGISTICS", "ENABLED"), "true");
    let err = AppConfig::from_pairs(on.clone()).unwrap_err();
    assert!(err.to_string().contains("WEB__ENABLED"), "{err}");
    let err = AppConfig::from_pairs(web_on(on.clone())).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("LOGISTICS", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("INVENTORY__ENABLED"), "{err}");
    let ok = with(web_on(on), &k("INVENTORY", "ENABLED"), "true");
    assert!(AppConfig::from_pairs(ok).unwrap().logistics.enabled);
}

#[test]
fn logistics_switches_and_minutes_are_validated() {
    for name in ["ENABLED", "DISPATCH_ENABLED"] {
        let err = AppConfig::from_pairs(with(web_on(required()), &k("LOGISTICS", name), "yes"))
            .unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("LOGISTICS", name)),
            "{err}"
        );
    }
    for bad in ["0", "abc", "-5"] {
        let pairs = with(
            web_on(required()),
            &k("LOGISTICS", "EXIT_STALE_AFTER_MINUTES"),
            bad,
        );
        assert!(AppConfig::from_pairs(pairs).is_err(), "{bad}");
    }
    let pairs = with(
        web_on(required()),
        &k("LOGISTICS", "EXIT_STALE_AFTER_MINUTES"),
        "30",
    );
    assert_eq!(
        AppConfig::from_pairs(pairs)
            .unwrap()
            .logistics
            .exit_stale_after,
        std::time::Duration::from_secs(1800)
    );
}

#[test]
fn industry_is_off_by_default_with_planning_open() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.industry.enabled);
    assert!(cfg.industry.plans_enabled);
}

#[test]
fn industry_needs_inventory_and_its_switches_are_validated() {
    let on = with(required(), &k("INDUSTRY", "ENABLED"), "true");
    let err = AppConfig::from_pairs(on.clone()).unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INDUSTRY", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("INVENTORY__ENABLED"), "{err}");
    let ok = with(web_on(on), &k("INVENTORY", "ENABLED"), "true");
    let cfg = AppConfig::from_pairs(with(ok, &k("INDUSTRY", "PLANS_ENABLED"), "false")).unwrap();
    assert!(cfg.industry.enabled && !cfg.industry.plans_enabled);
    for name in ["ENABLED", "PLANS_ENABLED"] {
        let err = AppConfig::from_pairs(with(required(), &k("INDUSTRY", name), "yes")).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INDUSTRY", name)),
            "{err}"
        );
    }
}

#[test]
fn database_settings_have_bounded_defaults() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    let d = &cfg.database;
    assert_eq!(d.max_connections, 10);
    assert_eq!(d.acquire_timeout, Duration::from_secs(5));
    assert_eq!(d.statement_timeout, Duration::from_secs(30));
    assert_eq!(d.lock_timeout, Duration::from_secs(5));
    assert_eq!(d.idle_in_transaction_timeout, Duration::from_secs(30));
}

#[test]
fn database_url_is_a_secret_and_malformed_ones_are_rejected_without_echoing_them() {
    let key = k("DATABASE", "URL");
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(
        !format!("{cfg:?}").contains(":pw@"),
        "Debug must redact the URL"
    );
    assert_eq!(
        cfg.database.url.expose_secret(),
        "postgres://companion:pw@127.0.0.1:5432/companion"
    );
    for bad in [
        "postgres://SENTINEL_USER:SENTINEL_PW@",
        "postgres://SENTINEL_USER:SENTINEL_PW@SENTINEL_HOST",
        "postgres://SENTINEL_USER:SENTINEL_PW@SENTINEL_HOST:5432/",
        "mysql://SENTINEL_USER:SENTINEL_PW@SENTINEL_HOST/db",
        "redis://SENTINEL_HOST/0",
        "SENTINEL_PW",
        "postgres:SENTINEL_HOST/db",
    ] {
        let err = AppConfig::from_pairs(with(required(), &key, bad)).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { key: ref got, .. } if *got == key),
            "{bad}: {err}"
        );
        assert!(!err.to_string().contains("SENTINEL"), "{bad}: {err}");
        assert!(!format!("{err:?}").contains("SENTINEL"), "{bad}: {err:?}");
    }
    for good in [
        "postgres://u:p@postgres:5432/companion",
        "postgresql://u@localhost/companion?sslmode=require",
        "postgres://u:p%40ss@[::1]:5432/companion",
    ] {
        assert!(
            AppConfig::from_pairs(with(required(), &key, good)).is_ok(),
            "{good}"
        );
    }
}

#[test]
fn the_retired_sqlite_keys_are_rejected_so_a_stale_env_file_cannot_start_the_wrong_store() {
    for old in ["PATH", "BUSY_TIMEOUT_MS"] {
        let err = AppConfig::from_pairs(with(required(), &k("DATABASE", old), "x")).unwrap_err();
        assert!(
            err.to_string().contains("unknown configuration key"),
            "{old}: {err}"
        );
    }
}

fn grants_on(pairs: Vec<(String, String)>) -> Vec<(String, String)> {
    with(web_on(pairs), &k("GRANTS", "ENABLED"), "true")
}

#[test]
fn colonies_are_off_by_default() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.colonies.enabled);
    assert!(cfg.colonies.reminders_enabled);
    assert!(cfg.colonies.schematics_file.is_none());
    assert_eq!(
        cfg.colonies.stale_after,
        std::time::Duration::from_secs(6 * 3_600)
    );
}

#[test]
fn colonies_enabled_without_grants_is_a_config_error() {
    let err = AppConfig::from_pairs(with(web_on(required()), &k("COLONIES", "ENABLED"), "true"))
        .unwrap_err();
    assert!(
        matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("COLONIES", "ENABLED")),
        "{err}"
    );
    assert!(err.to_string().contains("GRANTS__ENABLED"), "{err}");
}

#[test]
fn colonies_settings_are_read() {
    let base = with(grants_on(required()), &k("COLONIES", "ENABLED"), "true");
    let base = with(
        base,
        &k("COLONIES", "SCHEMATICS_FILE"),
        "/etc/eve/schematics.json",
    );
    let base = with(base, &k("COLONIES", "STALE_AFTER_HOURS"), "12");
    let cfg =
        AppConfig::from_pairs(with(base, &k("COLONIES", "REMINDERS_ENABLED"), "false")).unwrap();
    assert!(cfg.colonies.enabled && !cfg.colonies.reminders_enabled);
    assert_eq!(
        cfg.colonies.schematics_file.as_deref(),
        Some(std::path::Path::new("/etc/eve/schematics.json"))
    );
    assert_eq!(
        cfg.colonies.stale_after,
        std::time::Duration::from_secs(12 * 3_600)
    );
}

#[test]
fn colonies_values_must_be_valid() {
    for (name, bad) in [
        ("ENABLED", "yes"),
        ("REMINDERS_ENABLED", "1"),
        ("STALE_AFTER_HOURS", "0"),
        ("STALE_AFTER_HOURS", "soon"),
    ] {
        let err = AppConfig::from_pairs(with(grants_on(required()), &k("COLONIES", name), bad))
            .unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("COLONIES", name)),
            "{name} {bad}: {err}"
        );
    }
}

fn planning_prereqs(pairs: Vec<(String, String)>) -> Vec<(String, String)> {
    let p = with(grants_on(pairs), &k("INVENTORY", "ENABLED"), "true");
    let p = with(p, &k("INDUSTRY", "ENABLED"), "true");
    with(p, &k("COLONIES", "ENABLED"), "true")
}

#[test]
fn planning_is_off_by_default_with_suggestions_on() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.planning.enabled);
    assert!(cfg.planning.suggestions_enabled);
}

#[test]
fn planning_needs_industry_and_colonies() {
    let on = with(
        planning_prereqs(required()),
        &k("PLANNING", "ENABLED"),
        "true",
    );
    assert!(AppConfig::from_pairs(on.clone()).unwrap().planning.enabled);
    for (name, needle) in [
        ("INDUSTRY", "INDUSTRY__ENABLED"),
        ("COLONIES", "COLONIES__ENABLED"),
    ] {
        let off = with(on.clone(), &k(name, "ENABLED"), "false");
        let err = AppConfig::from_pairs(off).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("PLANNING", "ENABLED")),
            "{err}"
        );
        assert!(err.to_string().contains(needle), "{err}");
    }
}

#[test]
fn planning_suggestions_switch_is_independent_of_the_module() {
    let base = with(
        planning_prereqs(required()),
        &k("PLANNING", "ENABLED"),
        "true",
    );
    let cfg =
        AppConfig::from_pairs(with(base, &k("PLANNING", "SUGGESTIONS_ENABLED"), "false")).unwrap();
    assert!(cfg.planning.enabled && !cfg.planning.suggestions_enabled);
}

#[test]
fn planning_switches_accept_only_true_or_false() {
    for name in ["ENABLED", "SUGGESTIONS_ENABLED"] {
        let err = AppConfig::from_pairs(with(required(), &k("PLANNING", name), "yes")).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("PLANNING", name)),
            "{name}: {err}"
        );
    }
}

fn industry_on(pairs: Vec<(String, String)>) -> Vec<(String, String)> {
    let p = with(web_on(pairs), &k("INVENTORY", "ENABLED"), "true");
    with(p, &k("INDUSTRY", "ENABLED"), "true")
}

#[test]
fn l01_sources_are_off_by_default_and_the_formula_is_unchecked() {
    let cfg = AppConfig::from_pairs(required()).unwrap();
    assert!(!cfg.industry.sde_recipes_enabled);
    assert!(!cfg.industry.cost_data_enabled);
    assert!(!cfg.industry.esi_sync_enabled);
    assert!(!cfg.industry.skills_enabled);
    assert_eq!(cfg.industry.formula_checked_version, "");
}

#[test]
fn l01_switches_need_industry_and_the_esi_ones_need_grants() {
    for name in [
        "SDE_RECIPES_ENABLED",
        "COST_DATA_ENABLED",
        "ESI_SYNC_ENABLED",
        "SKILLS_ENABLED",
    ] {
        let err =
            AppConfig::from_pairs(with(required(), &k("INDUSTRY", name), "true")).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INDUSTRY", name)),
            "{name}: {err}"
        );
        assert!(
            err.to_string().contains("INDUSTRY__ENABLED"),
            "{name}: {err}"
        );
    }
    for name in ["ESI_SYNC_ENABLED", "SKILLS_ENABLED"] {
        let err =
            AppConfig::from_pairs(with(industry_on(required()), &k("INDUSTRY", name), "true"))
                .unwrap_err();
        assert!(err.to_string().contains("GRANTS__ENABLED"), "{name}: {err}");
        let cfg = AppConfig::from_pairs(with(
            grants_on(industry_on(required())),
            &k("INDUSTRY", name),
            "true",
        ))
        .unwrap();
        assert!(cfg.industry.esi_sync_enabled || cfg.industry.skills_enabled);
    }
    // The two public-data switches need no grants.
    let cfg = AppConfig::from_pairs(with(
        with(
            industry_on(required()),
            &k("INDUSTRY", "SDE_RECIPES_ENABLED"),
            "true",
        ),
        &k("INDUSTRY", "COST_DATA_ENABLED"),
        "true",
    ))
    .unwrap();
    assert!(cfg.industry.sde_recipes_enabled && cfg.industry.cost_data_enabled);
}

#[test]
fn l01_switches_and_the_checked_version_are_validated() {
    for name in [
        "SDE_RECIPES_ENABLED",
        "COST_DATA_ENABLED",
        "ESI_SYNC_ENABLED",
        "SKILLS_ENABLED",
    ] {
        let err = AppConfig::from_pairs(with(required(), &k("INDUSTRY", name), "yes")).unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INDUSTRY", name)),
            "{name}: {err}"
        );
    }
    let ok = AppConfig::from_pairs(with(
        required(),
        &k("INDUSTRY", "FORMULA_CHECKED_VERSION"),
        "l01-1",
    ))
    .unwrap();
    assert_eq!(ok.industry.formula_checked_version, "l01-1");
    for bad in ["has space", "semi;colon", &"x".repeat(33)] {
        let err = AppConfig::from_pairs(with(
            required(),
            &k("INDUSTRY", "FORMULA_CHECKED_VERSION"),
            bad,
        ))
        .unwrap_err();
        assert!(
            matches!(err, ConfigError::Invalid { ref key, .. } if *key == k("INDUSTRY", "FORMULA_CHECKED_VERSION")),
            "{bad}: {err}"
        );
    }
}
