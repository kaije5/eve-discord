//! THROWAWAY SPIKE — Discord proactive DM validation for EVE Companion.
//!
//! Question: can a *user-installed* app DM a user with no mutual guild,
//! after the interaction token has expired, after uninstall, and when blocked?
//!
//! Modes:
//!   cargo run               -> gateway bot with /spike-optin and /spike-later
//!   cargo run -- send <tag> -> one-shot REST DM to the opted-in user (no gateway),
//!                              <tag> labels the scenario in spike-log.jsonl
//!   cargo run -- guilds     -> list guilds the bot user is in (mutual-guild evidence)
//!
//! Not production code: no tests, unwraps allowed, deleted after findings are written.

use std::{fs::OpenOptions, io::Write, sync::Arc, time::Duration};

use poise::serenity_prelude as serenity;
use serde_json::json;

const STATE_FILE: &str = "spike-state.json";
const LOG_FILE: &str = "spike-log.jsonl";

struct Data {
    http: Arc<serenity::Http>,
}
type Error = Box<dyn std::error::Error + Send + Sync>;
type Context<'a> = poise::Context<'a, Data, Error>;

fn log(entry: serde_json::Value) {
    let mut entry = entry;
    entry["at"] = json!(chrono::Utc::now().to_rfc3339());
    println!("{entry}");
    let mut f = OpenOptions::new().create(true).append(true).open(LOG_FILE).unwrap();
    writeln!(f, "{entry}").unwrap();
}

/// Attempt a DM via REST only (bot token, no interaction token). Logs the exact outcome.
async fn try_dm(http: &serenity::Http, user_id: serenity::UserId, scenario: &str) {
    let text = format!(
        "EVE Companion spike: scenario `{scenario}` at {}",
        chrono::Utc::now().format("%Y-%m-%d %H:%M:%S UTC")
    );
    let channel = match user_id.create_dm_channel(http).await {
        Ok(c) => c,
        Err(e) => {
            log(json!({"scenario": scenario, "step": "create_dm_channel", "ok": false, "error": describe(&e)}));
            return;
        }
    };
    log(json!({"scenario": scenario, "step": "create_dm_channel", "ok": true, "channel_id": channel.id.to_string()}));
    match channel.id.say(http, text).await {
        Ok(m) => log(json!({"scenario": scenario, "step": "send_message", "ok": true, "message_id": m.id.to_string()})),
        Err(e) => log(json!({"scenario": scenario, "step": "send_message", "ok": false, "error": describe(&e)})),
    }
}

fn describe(e: &serenity::Error) -> serde_json::Value {
    if let serenity::Error::Http(serenity::HttpError::UnsuccessfulRequest(r)) = e {
        json!({"status": r.status_code.as_u16(), "code": r.error.code, "message": r.error.message})
    } else {
        json!({"other": e.to_string()})
    }
}

fn interaction_meta(ctx: &Context<'_>) -> serde_json::Value {
    match ctx {
        poise::Context::Application(a) => json!({
            "context": format!("{:?}", a.interaction.context),
            "authorizing_integration_owners": format!("{:?}", a.interaction.authorizing_integration_owners),
            "guild_id": a.interaction.guild_id.map(|g| g.to_string()),
        }),
        _ => json!(null),
    }
}

/// Opt in to spike DMs and receive one immediately.
#[poise::command(
    slash_command,
    rename = "spike-optin",
    install_context = "Guild|User",
    interaction_context = "Guild|BotDm|PrivateChannel",
    ephemeral
)]
async fn spike_optin(ctx: Context<'_>) -> Result<(), Error> {
    let user_id = ctx.author().id;
    std::fs::write(STATE_FILE, json!({"user_id": user_id.to_string()}).to_string())?;
    log(json!({"scenario": "optin", "step": "interaction", "meta": interaction_meta(&ctx)}));
    ctx.say("Opted in. Sending a test DM now via the bot token…").await?;
    try_dm(&ctx.data().http, user_id, "immediate").await;
    Ok(())
}

/// Receive a DM after N minutes (after the 15-minute interaction token has expired).
#[poise::command(
    slash_command,
    rename = "spike-later",
    install_context = "Guild|User",
    interaction_context = "Guild|BotDm|PrivateChannel",
    ephemeral
)]
async fn spike_later(
    ctx: Context<'_>,
    #[description = "Minutes to wait (use 20 to outlive the interaction token)"]
    #[min = 1]
    #[max = 60]
    minutes: u64,
) -> Result<(), Error> {
    let user_id = ctx.author().id;
    let http = ctx.data().http.clone();
    log(json!({"scenario": "later", "step": "scheduled", "minutes": minutes, "meta": interaction_meta(&ctx)}));
    ctx.say(format!("Will DM you in {minutes} minute(s). Keep `cargo run` alive.")).await?;
    tokio::spawn(async move {
        tokio::time::sleep(Duration::from_secs(minutes * 60)).await;
        try_dm(&http, user_id, &format!("delayed-{minutes}m")).await;
    });
    Ok(())
}

fn read_user_id() -> serenity::UserId {
    let s = std::fs::read_to_string(STATE_FILE).expect("run /spike-optin first");
    let v: serde_json::Value = serde_json::from_str(&s).unwrap();
    serenity::UserId::new(v["user_id"].as_str().unwrap().parse().unwrap())
}

#[tokio::main]
async fn main() {
    dotenvy::dotenv().ok();
    let token = std::env::var("DISCORD_TOKEN").expect("missing DISCORD_TOKEN in .env");
    let args: Vec<String> = std::env::args().skip(1).collect();

    match args.first().map(String::as_str) {
        Some("send") => {
            let tag = args.get(1).cloned().unwrap_or_else(|| "manual".into());
            let http = serenity::Http::new(&token);
            try_dm(&http, read_user_id(), &tag).await;
        }
        Some("guilds") => {
            let http = serenity::Http::new(&token);
            let guilds = http.get_guilds(None, None).await.unwrap();
            log(json!({"scenario": "guilds", "count": guilds.len(),
                "guilds": guilds.iter().map(|g| g.id.to_string()).collect::<Vec<_>>()}));
        }
        _ => run_bot(token).await,
    }
}

async fn run_bot(token: String) {
    let intents = serenity::GatewayIntents::non_privileged();
    let framework = poise::Framework::builder()
        .options(poise::FrameworkOptions {
            commands: vec![spike_optin(), spike_later()],
            ..Default::default()
        })
        .setup(|ctx, ready, framework| {
            Box::pin(async move {
                poise::builtins::register_globally(ctx, &framework.options().commands).await?;
                log(json!({"scenario": "startup", "bot_user": ready.user.name,
                    "application_id": ready.application.id.to_string(),
                    "guild_count_at_ready": ready.guilds.len()}));
                Ok(Data { http: ctx.http.clone() })
            })
        })
        .build();

    let mut client = serenity::ClientBuilder::new(token, intents)
        .framework(framework)
        .await
        .unwrap();
    client.start().await.unwrap();
}
