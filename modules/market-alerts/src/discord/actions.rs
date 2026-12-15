//! Persistent DM controls. The component carries an event id, never an owner.
use super::render;
use crate::{AlertError, AlertService};
use futures_util::future::BoxFuture;
use kernel::{DiscordUserId, MessageAction};

pub(crate) fn actions(event: i64, repeat: bool) -> Vec<MessageAction> {
    let mut buttons = vec![("manage", "Manage alerts"), ("info", "Market details")];
    if repeat {
        buttons.insert(0, ("pause", "Pause alert"));
    }
    buttons
        .into_iter()
        .map(|(verb, label)| MessageAction {
            id: format!("market:{verb}:{event}"),
            label: label.into(),
        })
        .collect()
}

impl AlertService {
    pub async fn notification_action(
        &self,
        user: DiscordUserId,
        custom_id: &str,
    ) -> Result<String, AlertError> {
        self.admit_command(user)?;
        let (verb, raw) = custom_id
            .strip_prefix("market:")
            .and_then(|s| s.split_once(':'))
            .ok_or(AlertError::NotFound)?;
        let event = raw.parse::<i64>().map_err(|_| AlertError::NotFound)?;
        let id = self.sent_alert(user, event).await?;
        match verb {
            "pause" => {
                self.pause_from_notification(user, id, event).await?;
                Ok(format!(
                    "Paused alert #{}. Use /eve-resume-alert to restart it.",
                    id.0
                ))
            }
            "manage" | "info" => {
                let item = self.summary(user, id).await?;
                if verb == "info" {
                    return Ok(render::entry(&item, self.now()));
                }
                let state = item.alert.status;
                let command = match state {
                    crate::Status::Active => "/eve-pause-alert",
                    crate::Status::Paused => "/eve-resume-alert",
                    crate::Status::Completed => "/eve-delete-alert",
                    crate::Status::Deleted => return Err(AlertError::NotFound),
                };
                Ok(format!("Alert #{} · {} ({})\nUse {command} with alert #{} or /eve-list-alerts to review all alerts.",id.0,item.item_name,state.as_str(),id.0))
            }
            _ => Err(AlertError::NotFound),
        }
    }
}

impl platform_discord::ActionHandler for AlertService {
    fn handle<'a>(&'a self, user: DiscordUserId, id: &'a str) -> BoxFuture<'a, String> {
        Box::pin(async move {
            self.notification_action(user, id)
                .await
                .unwrap_or_else(|e| e.user_message())
        })
    }
}
