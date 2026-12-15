//! Private-message delivery and the classification of Discord send failures.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{DeliveryFailure, DirectMessage, DiscordUserId, NotificationSink};
use poise::serenity_prelude as serenity;

/// Discord error: the app is not installed for the user (no mutual guild).
const APP_UNINSTALLED: u32 = 50278;
/// Discord error: the user blocked the app or turned off DMs.
const BLOCKED: u32 = 50007;

/// Maps a Discord HTTP failure to a delivery failure. The permanent codes decide first because a
/// retry would count toward Discord's invalid-request cap. Text in the result is fixed: it never
/// carries Discord's message, the URL or any id.
#[must_use]
pub fn classify_send_failure(
    http_status: Option<u16>,
    discord_code: Option<u32>,
    retry_after: Option<Duration>,
) -> DeliveryFailure {
    match (discord_code, http_status) {
        (Some(APP_UNINSTALLED), _) => DeliveryFailure::AppUninstalled,
        (Some(BLOCKED), _) => DeliveryFailure::Blocked,
        (_, Some(429)) => DeliveryFailure::RateLimited { retry_after },
        (_, Some(401)) => DeliveryFailure::Permanent("authentication".into()),
        (_, Some(403)) => DeliveryFailure::Permanent("permission_denied".into()),
        (_, Some(404)) => DeliveryFailure::Permanent("invalid_destination".into()),
        (_, Some(400..=499)) => DeliveryFailure::Permanent("unknown".into()),
        (_, Some(status)) => DeliveryFailure::Transient(format!("discord error ({status})")),
        (_, None) => DeliveryFailure::Transient("discord request failed".into()),
    }
}

/// Classifies a serenity error.
#[must_use]
pub fn failure_from_error(error: &serenity::Error) -> DeliveryFailure {
    if let serenity::Error::Http(serenity::HttpError::UnsuccessfulRequest(response)) = error {
        let code = u32::try_from(response.error.code).ok();
        return classify_send_failure(Some(response.status_code.as_u16()), code, None);
    }
    classify_send_failure(None, None, None)
}

/// Sends private messages through the bot token. One attempt per call; it never retries.
pub struct DiscordDirectSink {
    http: Arc<serenity::Http>,
}

impl DiscordDirectSink {
    #[must_use]
    pub fn new(http: Arc<serenity::Http>) -> Self {
        Self { http }
    }
}

fn request(message: &DirectMessage) -> serenity::CreateMessage {
    let embed = serenity::CreateEmbed::new()
        .title(&message.title)
        .description(&message.body);
    let mut request = serenity::CreateMessage::new()
        .embed(embed)
        .allowed_mentions(serenity::CreateAllowedMentions::new());
    if let Some(nonce) = &message.nonce {
        request = request
            .nonce(serenity::Nonce::String(nonce.clone()))
            .enforce_nonce(true);
    }
    for action in &message.actions {
        request = request.button(serenity::CreateButton::new(&action.id).label(&action.label));
    }
    request
}

impl NotificationSink for DiscordDirectSink {
    fn send_direct(
        &self,
        user: DiscordUserId,
        message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        let request = request(message);
        Box::pin(async move {
            let user = serenity::UserId::new(user.get());
            // Creating the DM channel succeeds even when sending will not, so it proves nothing.
            let channel = user
                .create_dm_channel(&*self.http)
                .await
                .map_err(|e| failure_from_error(&e))?;
            channel
                .id
                .send_message(&*self.http, request)
                .await
                .map_err(|e| failure_from_error(&e))?;
            Ok(())
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use poise::serenity_prelude as serenity;
    use std::time::Duration;

    #[test]
    fn notification_classifies_permanent_http_responses() {
        for (status, reason) in [
            (401, "authentication"),
            (403, "permission_denied"),
            (404, "invalid_destination"),
            (400, "unknown"),
        ] {
            assert_eq!(
                classify_send_failure(Some(status), None, None),
                DeliveryFailure::Permanent(reason.into())
            );
        }
    }
    #[test]
    fn notification_request_has_nonce_and_buttons() {
        let m = DirectMessage {
            title: "x".into(),
            body: "y".into(),
            nonce: Some("eve:1".into()),
            actions: vec![kernel::MessageAction {
                id: "market:pause:1".into(),
                label: "Pause".into(),
            }],
        };
        let json = serde_json::to_value(request(&m)).unwrap();
        assert_eq!(json["nonce"], "eve:1");
        assert_eq!(json["enforce_nonce"], true);
        assert_eq!(
            json["components"][0]["components"][0]["custom_id"],
            "market:pause:1"
        );
    }
    #[test]
    fn code_50278_is_app_uninstalled() {
        assert_eq!(
            classify_send_failure(Some(403), Some(50278), None),
            DeliveryFailure::AppUninstalled
        );
    }

    #[test]
    fn code_50007_is_blocked() {
        assert_eq!(
            classify_send_failure(Some(403), Some(50007), None),
            DeliveryFailure::Blocked
        );
    }

    #[test]
    fn permanent_codes_win_over_status() {
        assert_eq!(
            classify_send_failure(Some(500), Some(50278), None),
            DeliveryFailure::AppUninstalled
        );
        assert_eq!(
            classify_send_failure(Some(429), Some(50007), None),
            DeliveryFailure::Blocked
        );
    }

    #[test]
    fn status_429_keeps_retry_after() {
        let wait = Some(Duration::from_secs(7));
        assert_eq!(
            classify_send_failure(Some(429), None, wait),
            DeliveryFailure::RateLimited { retry_after: wait }
        );
    }

    #[test]
    fn unknown_client_errors_are_permanent() {
        for status in [400, 401, 403, 404] {
            assert!(
                matches!(
                    classify_send_failure(Some(status), Some(10013), None),
                    DeliveryFailure::Permanent(_)
                ),
                "status {status}"
            );
        }
        assert!(matches!(
            classify_send_failure(Some(403), None, None),
            DeliveryFailure::Permanent(_)
        ));
    }

    #[test]
    fn server_errors_and_missing_status_are_transient() {
        for status in [Some(500), Some(502), Some(503), None] {
            assert!(
                matches!(
                    classify_send_failure(status, None, None),
                    DeliveryFailure::Transient(_)
                ),
                "status {status:?}"
            );
        }
    }

    fn http_error(status: u16, code: i64) -> serenity::Error {
        let body =
            serde_json::json!({"code": code, "message": "Cannot send messages to this user"});
        let response = http::Response::builder()
            .status(status)
            .body(body.to_string())
            .unwrap();
        let response = reqwest_for_serenity::Response::from(response);
        let error = futures_executor_block(serenity::http::ErrorResponse::from_response(
            response,
            http::Method::POST,
        ));
        serenity::Error::Http(serenity::HttpError::UnsuccessfulRequest(error))
    }

    fn futures_executor_block<F: std::future::Future>(future: F) -> F::Output {
        tokio::runtime::Builder::new_current_thread()
            .build()
            .unwrap()
            .block_on(future)
    }

    #[test]
    fn serenity_http_errors_are_classified_by_status_and_code() {
        assert_eq!(
            failure_from_error(&http_error(403, 50278)),
            DeliveryFailure::AppUninstalled
        );
        assert_eq!(
            failure_from_error(&http_error(403, 50007)),
            DeliveryFailure::Blocked
        );
        assert!(matches!(
            failure_from_error(&http_error(502, 0)),
            DeliveryFailure::Transient(_)
        ));
    }

    #[test]
    fn failure_text_never_carries_discord_message_or_url() {
        let failure = failure_from_error(&http_error(403, 10013));
        let shown = format!("{failure:?}");
        assert!(!shown.contains("Cannot send messages") && !shown.contains("discord.com"));
    }

    #[test]
    fn non_http_errors_are_transient() {
        let error = serenity::Error::Other("socket closed");
        assert!(matches!(
            failure_from_error(&error),
            DeliveryFailure::Transient(_)
        ));
    }
}
