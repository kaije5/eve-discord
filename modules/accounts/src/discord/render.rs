//! What the commands say. Pure functions from data to plain text, so the wording is testable
//! without Discord. Nothing here prints a credential, an OAuth value or an internal id.

use std::time::Duration;

use url::Url;

use crate::discord::custom_id::Action;
use crate::{DeliveryFailureCode, DeliveryState, Profile, TestOutcome};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ButtonSpec {
    pub action: Action,
    pub label: &'static str,
    pub danger: bool,
}

/// A reply: an embed title, its lines and optional buttons.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ReplyText {
    pub title: String,
    pub lines: Vec<String>,
    pub buttons: Vec<ButtonSpec>,
}

fn reply(title: &str, lines: Vec<String>) -> ReplyText {
    ReplyText {
        title: title.into(),
        lines,
        buttons: Vec::new(),
    }
}

fn discord_date(at: kernel::UnixMillis) -> String {
    format!("<t:{}:D>", at.as_i64().div_euclid(1000))
}

pub fn login_reply(url: &Url, ttl: Duration, scopes: &[String]) -> ReplyText {
    let minutes = (ttl.as_secs() / 60).max(1);
    let access = if scopes.is_empty() {
        "You only share your character name and ID. No other access is requested.".to_owned()
    } else {
        format!(
            "Besides your character name and ID, this login asks EVE for: {}. The app discards the access it receives and does not store it.",
            scopes.join(", ")
        )
    };
    reply(
        "Link your EVE character",
        vec![
            format!("Open this link and log in with the character you want to link:\n{url}"),
            format!("Only you can see this link, and it works for {minutes} minutes. If it expires, run /eve-login again."),
            access,
        ],
    )
}

/// The dashboard link, with next steps that depend on whether this Discord user has a linked
/// character (`character` is its name).
pub fn dashboard_reply(link: &crate::discord::DashboardLink, character: Option<&str>) -> ReplyText {
    let mut lines = vec![format!(
        "Open your workspace in the browser:\n{}",
        link.as_str()
    )];
    match character {
        Some(name) => lines.push(format!(
            "Sign in there with {name} or another character linked to the same workspace. This link does not sign anyone in, so sharing it shares nothing."
        )),
        None => {
            lines.push(
                "No EVE character is linked to this Discord account yet. Run /eve-login to link one, then sign in on that page with the same character.".into(),
            );
            lines.push(
                "Already signed in on the page? Run /eve-login with the same character to connect Discord to that workspace. This link does not sign anyone in, so sharing it shares nothing.".into(),
            );
        }
    }
    reply("Your dashboard", lines)
}

pub fn logout_confirmation() -> ReplyText {
    ReplyText {
        title: "Unlink your EVE character?".into(),
        lines: vec![
            "This removes the link between your Discord account and your EVE character.".into(),
            "Your market alerts and notification settings are kept.".into(),
        ],
        buttons: vec![
            ButtonSpec {
                action: Action::ConfirmLogout,
                label: "Unlink",
                danger: true,
            },
            ButtonSpec {
                action: Action::CancelLogout,
                label: "Cancel",
                danger: false,
            },
        ],
    }
}

pub fn logout_result(unlinked: u32) -> ReplyText {
    if unlinked == 0 {
        return reply(
            "Nothing to unlink",
            vec!["You have no linked EVE character. Run /eve-login to link one.".into()],
        );
    }
    reply(
        "EVE character unlinked",
        vec![format!(
            "Unlinked {unlinked} character(s). Your alerts were not touched. Run /eve-login to link a character again."
        )],
    )
}

pub fn deletion_confirmation() -> ReplyText {
    ReplyText {
        title: "Delete all your EVE Companion data?".into(),
        lines: vec![
            "This deletes your linked EVE character, your notification settings, all your market alerts and their notification history.".into(),
            "This cannot be undone. Market prices are shared by everyone and are not personal data, so they stay.".into(),
            "Operator backups keep a copy until they expire.".into(),
        ],
        buttons: vec![
            ButtonSpec {
                action: Action::ConfirmDeletion,
                label: "Delete everything",
                danger: true,
            },
            ButtonSpec {
                action: Action::CancelDeletion,
                label: "Cancel",
                danger: false,
            },
        ],
    }
}

pub fn deletion_result() -> ReplyText {
    reply(
        "Your data was deleted",
        vec!["Your character link, settings and alerts are gone. Run /eve-login if you want to start again.".into()],
    )
}

pub fn profile_reply(profile: &Profile) -> ReplyText {
    let mut lines = vec![format!("Discord account: <@{}>", profile.user.get())];
    match &profile.character {
        Some(character) => {
            lines.push(format!("Linked character: {}", character.name));
            lines.push(format!("Character ID: {}", character.character_id.get()));
            lines.push(format!(
                "Login: connected on {}",
                discord_date(character.linked_at)
            ));
        }
        None => lines.push("Login: no EVE character linked. Run /eve-login to link one.".into()),
    }
    lines.push(match profile.delivery {
        DeliveryState::Unknown => {
            "Notifications: not tested yet. Run /eve-test-notification to turn them on.".into()
        }
        DeliveryState::Ok => "Notifications: working. Alerts arrive as private messages.".into(),
        DeliveryState::NeedsAttention(code) => format!(
            "Notifications: need attention. {} Run /eve-test-notification after fixing it.",
            match code {
                DeliveryFailureCode::AppUninstalled => "The app was uninstalled.",
                DeliveryFailureCode::Blocked =>
                    "Messages are blocked or direct messages are closed.",
                DeliveryFailureCode::Other => "A message could not be delivered.",
            }
        ),
    });
    lines.push(format!("Active alerts: {}", profile.active_alerts));
    if let Some(since) = profile.member_since {
        lines.push(format!("Account created: {}", discord_date(since)));
    }
    reply("Your EVE Companion profile", lines)
}

pub fn test_confirmation() -> ReplyText {
    ReplyText {
        title: "Turn on private notifications?".into(),
        lines: vec![
            "EVE Companion will send you one private message now to check that delivery works.".into(),
            "By continuing you agree to receive your alert notifications as private messages. You can stop them by blocking the app.".into(),
        ],
        buttons: vec![
            ButtonSpec { action: Action::ConfirmTest, label: "Send test message", danger: false },
            ButtonSpec { action: Action::CancelTest, label: "Cancel", danger: false },
        ],
    }
}

pub fn test_result(outcome: TestOutcome) -> ReplyText {
    match outcome {
        TestOutcome::Delivered => reply(
            "Test message sent",
            vec!["Your test message was sent and is on its way to your direct messages. Notifications are on.".into()],
        ),
        TestOutcome::NeedsAttention(DeliveryFailureCode::AppUninstalled) => reply(
            "Could not send the test message",
            vec![
                "The app is not installed on your account any more. Install it again from the app's profile, then run /eve-test-notification.".into(),
            ],
        ),
        TestOutcome::NeedsAttention(DeliveryFailureCode::Blocked) => reply(
            "Could not send the test message",
            vec![
                "Discord refused the message. Unblock the app, and allow direct messages from apps in your privacy settings, then run /eve-test-notification again.".into(),
            ],
        ),
        TestOutcome::NeedsAttention(DeliveryFailureCode::Other) => reply(
            "Could not send the test message",
            vec!["Discord refused the message. Check that you can receive direct messages from apps, then run /eve-test-notification again.".into()],
        ),
        TestOutcome::TransientFailure => reply(
            "Could not send the test message",
            vec!["Discord had a temporary problem. Please try again in a minute.".into()],
        ),
    }
}

pub fn help_reply(commands: &[(String, String)]) -> ReplyText {
    let mut lines = vec![
        "Getting started: run /eve-login to link your character, then /eve-test-notification to turn on private notifications.".into(),
    ];
    lines.extend(
        commands
            .iter()
            .map(|(name, description)| format!("/{name}: {description}")),
    );
    reply("EVE Companion help", lines)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::discord::custom_id::Action;
    use crate::{DeliveryFailureCode, DeliveryState, LinkedCharacter, Profile, TestOutcome};
    use kernel::{DiscordUserId, EveCharacterId, UnixMillis};
    use std::time::Duration;

    fn profile(delivery: DeliveryState) -> Profile {
        Profile {
            user: DiscordUserId::new(42),
            character: Some(LinkedCharacter {
                character_id: EveCharacterId::new(2_112_625_428),
                name: "Test Pilot".into(),
                is_primary: true,
                linked_at: UnixMillis(1_700_000_000_000),
            }),
            delivery,
            consent_at: Some(UnixMillis(1_700_000_100_000)),
            active_alerts: 3,
            member_since: Some(UnixMillis(1_699_000_000_000)),
        }
    }

    fn text(r: &ReplyText) -> String {
        format!("{}\n{}", r.title, r.lines.join("\n"))
    }

    #[test]
    fn dashboard_reply_is_a_plain_link_that_authenticates_nobody() {
        let link = crate::discord::DashboardLink::from_public_url(
            &"https://eve.example/".parse().unwrap(),
        );
        let text = dashboard_reply(&link, Some("Test Pilot"));
        let all = format!("{}\n{}", text.title, text.lines.join("\n"));
        assert!(all.contains("https://eve.example/app/"), "{all}");
        // Nothing after the path: no query, fragment or token that could carry a credential.
        assert!(!all.contains("/app/?") && !all.contains("/app/#"), "{all}");
        assert_eq!(all.matches("https://").count(), 1, "{all}");
        assert!(all.to_lowercase().contains("does not sign"), "{all}");
        assert!(text.buttons.is_empty());
    }

    fn link() -> crate::discord::DashboardLink {
        crate::discord::DashboardLink::from_public_url(&"https://eve.example/".parse().unwrap())
    }

    #[test]
    fn dashboard_reply_for_a_linked_caller_names_the_character_and_has_no_next_step_to_link() {
        let text = text(&dashboard_reply(&link(), Some("Test Pilot")));
        assert!(text.contains("https://eve.example/app/"), "{text}");
        assert!(text.contains("Test Pilot"), "{text}");
        assert!(!text.contains("/eve-login"), "{text}");
    }

    #[test]
    fn dashboard_reply_for_a_linked_caller_does_not_say_any_character_of_theirs_will_do() {
        // A character that is not linked to the workspace opens a new, empty one.
        let text = text(&dashboard_reply(&link(), Some("Test Pilot"))).to_lowercase();
        assert!(!text.contains("another character of yours"), "{text}");
        assert!(text.contains("linked to the same workspace"), "{text}");
    }

    #[test]
    fn dashboard_reply_for_an_unlinked_caller_says_to_link_with_eve_login_and_still_gives_the_link()
    {
        let text = text(&dashboard_reply(&link(), None));
        assert!(text.contains("https://eve.example/app/"), "{text}");
        assert!(text.contains("/eve-login"), "{text}");
        assert!(text.to_lowercase().contains("no eve character"), "{text}");
    }

    #[test]
    fn dashboard_link_uses_only_the_origin_of_the_public_address() {
        for (public, expected) in [
            ("https://eve.example", "https://eve.example/app/"),
            (
                "https://eve.example/some/prefix/",
                "https://eve.example/app/",
            ),
            ("http://localhost:10000/", "http://localhost:10000/app/"),
        ] {
            let link = crate::discord::DashboardLink::from_public_url(&public.parse().unwrap());
            assert_eq!(link.as_str(), expected);
        }
    }

    #[test]
    fn profile_render_never_includes_credential_words() {
        for delivery in [
            DeliveryState::Unknown,
            DeliveryState::Ok,
            DeliveryState::NeedsAttention(DeliveryFailureCode::Blocked),
        ] {
            let shown = text(&profile_reply(&profile(delivery))).to_lowercase();
            for word in ["token", "secret", "verifier", "state", "password", "key"] {
                assert!(!shown.contains(word), "{word} in {shown}");
            }
        }
    }

    #[test]
    fn profile_shows_identity_character_alerts_and_dates() {
        let shown = text(&profile_reply(&profile(DeliveryState::Ok)));
        for expected in [
            "<@42>",
            "Test Pilot",
            "2112625428",
            "Active alerts: 3",
            "<t:1699000000:D>",
        ] {
            assert!(shown.contains(expected), "{expected} missing in {shown}");
        }
    }

    #[test]
    fn profile_of_an_unlinked_user_says_how_to_link() {
        let mut p = profile(DeliveryState::Unknown);
        p.character = None;
        p.consent_at = None;
        p.member_since = None;
        let shown = text(&profile_reply(&p));
        assert!(shown.contains("/eve-login"));
        assert!(shown.contains("/eve-test-notification"));
    }

    #[test]
    fn profile_shows_needs_attention_with_the_reason_and_how_to_clear_it() {
        for (code, phrase) in [
            (DeliveryFailureCode::AppUninstalled, "uninstalled"),
            (DeliveryFailureCode::Blocked, "blocked"),
            (DeliveryFailureCode::Other, "could not"),
        ] {
            let shown = text(&profile_reply(&profile(DeliveryState::NeedsAttention(
                code,
            ))));
            assert!(shown.to_lowercase().contains(phrase), "{phrase} in {shown}");
            assert!(shown.contains("/eve-test-notification"), "{shown}");
        }
    }

    #[test]
    fn login_render_says_link_is_private_and_expires_in_minutes() {
        let url = url::Url::parse("https://login.example.test/authorize?x=1").unwrap();
        let r = login_reply(&url, Duration::from_secs(600), &[]);
        let shown = text(&r);
        assert!(shown.contains("https://login.example.test/authorize?x=1"));
        assert!(shown.contains("10 minutes"));
        assert!(shown.to_lowercase().contains("only you"));
        assert!(r.buttons.is_empty());
        assert!(shown.contains("No other access is requested"), "{shown}");
    }

    #[test]
    fn login_render_names_every_requested_scope_and_makes_no_blanket_claim() {
        let url = url::Url::parse("https://login.example.test/authorize?x=1").unwrap();
        let scopes = vec![
            "esi-wallet.read_character_wallet.v1".to_owned(),
            "publicData".to_owned(),
        ];
        let shown = text(&login_reply(&url, Duration::from_secs(600), &scopes));
        assert!(
            shown.contains("esi-wallet.read_character_wallet.v1"),
            "{shown}"
        );
        assert!(shown.contains("publicData"), "{shown}");
        assert!(!shown.contains("No other access"), "{shown}");
    }

    #[test]
    fn logout_confirmation_has_confirm_and_cancel_buttons_and_keeps_alerts() {
        let r = logout_confirmation();
        let actions: Vec<_> = r.buttons.iter().map(|b| b.action).collect();
        assert_eq!(actions, vec![Action::ConfirmLogout, Action::CancelLogout]);
        assert!(text(&r).to_lowercase().contains("alerts"));
        assert!(r.buttons[0].danger);
    }

    #[test]
    fn deletion_confirmation_says_what_goes_and_what_stays() {
        let r = deletion_confirmation();
        let actions: Vec<_> = r.buttons.iter().map(|b| b.action).collect();
        assert_eq!(
            actions,
            vec![Action::ConfirmDeletion, Action::CancelDeletion]
        );
        assert!(r.buttons[0].danger);
        let shown = text(&r).to_lowercase();
        for word in [
            "character",
            "alerts",
            "notification",
            "cannot be undone",
            "backups",
        ] {
            assert!(shown.contains(word), "{word}: {shown}");
        }
    }

    #[test]
    fn deletion_result_confirms_without_internals() {
        let shown = text(&deletion_result()).to_lowercase();
        assert!(shown.contains("deleted"));
        assert!(!shown.contains("row"));
    }

    #[test]
    fn logout_result_handles_zero_and_many() {
        assert!(text(&logout_result(0)).contains("no linked"));
        assert!(text(&logout_result(2)).contains("2"));
    }

    #[test]
    fn test_confirmation_explains_what_happens() {
        let r = test_confirmation();
        let shown = text(&r).to_lowercase();
        assert!(shown.contains("private message"));
        assert!(shown.contains("notifications"));
        let actions: Vec<_> = r.buttons.iter().map(|b| b.action).collect();
        assert_eq!(actions, vec![Action::ConfirmTest, Action::CancelTest]);
    }

    #[test]
    fn test_notification_render_explains_blocked_and_uninstalled_fixes() {
        let uninstalled = text(&test_result(TestOutcome::NeedsAttention(
            DeliveryFailureCode::AppUninstalled,
        )));
        assert!(uninstalled.to_lowercase().contains("install"));
        let blocked = text(&test_result(TestOutcome::NeedsAttention(
            DeliveryFailureCode::Blocked,
        )));
        assert!(blocked.to_lowercase().contains("unblock"));
        assert!(blocked.to_lowercase().contains("direct messages"));
        assert!(text(&test_result(TestOutcome::Delivered)).contains("on its way"));
        assert!(text(&test_result(TestOutcome::TransientFailure))
            .to_lowercase()
            .contains("try again"));
    }

    #[test]
    fn help_lists_every_command_in_commands() {
        let entries: Vec<(String, String)> = crate::discord::commands()
            .iter()
            .map(|c| {
                (
                    c.name.to_string(),
                    c.description.as_deref().unwrap_or_default().to_owned(),
                )
            })
            .collect();
        assert_eq!(entries.len(), 6);
        let shown = text(&help_reply(&entries));
        for (name, description) in &entries {
            assert!(shown.contains(&format!("/{name}")), "{name}");
            assert!(shown.contains(description.as_str()), "{description}");
        }
    }

    #[test]
    fn every_reply_fits_a_discord_embed() {
        let entries = vec![("eve-help".to_owned(), "x".repeat(100)); 6];
        for r in [
            help_reply(&entries),
            profile_reply(&profile(DeliveryState::Ok)),
            logout_confirmation(),
            test_confirmation(),
            deletion_confirmation(),
            deletion_result(),
        ] {
            assert!(r.title.chars().count() <= 256);
            assert!(r.lines.join("\n").chars().count() <= 4000);
        }
    }
}
