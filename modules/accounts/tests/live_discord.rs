#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Live checks against the real Discord API. Opt-in:
//! `LIVE_DISCORD=1 LIVE_DISCORD_TOKEN=... LIVE_DISCORD_APP_ID=... cargo test -p accounts --test live_discord -- --ignored`.
//! Never run in CI and never with production credentials. The interactive checklist
//! (install contexts, DM delivery, 50278, 50007) is run by hand; see `docs/project-status.md`.

use platform_discord::bot_http;
use secrecy::SecretString;

#[tokio::test]
#[ignore = "live: needs LIVE_DISCORD=1, a test bot token and application id"]
async fn the_test_bot_token_is_accepted_by_discord() {
    if std::env::var("LIVE_DISCORD").as_deref() != Ok("1") {
        eprintln!("LIVE_DISCORD is not 1; skipping");
        return;
    }
    let token = std::env::var("LIVE_DISCORD_TOKEN").expect("LIVE_DISCORD_TOKEN is set");
    let app_id: u64 = std::env::var("LIVE_DISCORD_APP_ID")
        .expect("LIVE_DISCORD_APP_ID is set")
        .parse()
        .expect("application id is a number");
    let http = bot_http(&SecretString::from(token), app_id).expect("http client builds");
    let me = http
        .get_current_user()
        .await
        .expect("Discord accepts the token");
    assert!(me.bot);
}
