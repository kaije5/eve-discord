# Discord integration

Authoritative source for how the application uses the Discord API (research lives in research/discord-platform.md).

Status: implemented (Phase 3). Live behavior against a real Discord application is not yet verified (see `docs/project-status.md`).

## Install and interaction contexts
Every command is installable to a guild or to a user (`Guild`, `User`) and usable in guilds, bot DMs and private channels (`Guild`, `BotDm`, `PrivateChannel`), so a user who installed the app only for themselves can use it anywhere. Replies that contain account data are ephemeral and suppress mentions (`ephemeral_reply`).

## Private messages
`DiscordDirectSink` creates the DM channel and sends one embed with the bot token. It makes one attempt and never retries. Failures are classified in `classify_send_failure`:
| Discord | Meaning | Class |
|---|---|---|
| code `50278` | app not installed for the user | permanent, `AppUninstalled` |
| code `50007` | user blocked the app or closed DMs | permanent, `Blocked` |
| HTTP 429 | rate limited | `RateLimited` (serenity already waits for its own buckets) |
| other 4xx | rejected | permanent |
| 5xx, network | outage | transient |
The permanent codes decide before the status, because a repeated send would count toward Discord's invalid-request cap (10,000 per 10 minutes). Failure text carries no Discord message text, URL or id.

## Account commands (module `accounts`)
| Command | Behavior |
|---|---|
| `/eve-login` | Replies privately with the EVE login link, valid for `SECURITY__OAUTH_STATE_TTL_SECS`. |
| `/eve-logout` | Asks for confirmation, then unlinks every character. Alerts, consent and delivery state are kept. |
| `/eve-profile` | Shows the Discord account, linked character and ID, login date, notification status with the reason when it needs attention, active alert count and account creation date. Shows no credential. |
| `/eve-test-notification` | Explains what will happen and asks for confirmation (this is the opt-in), then sends one private message and records the result. At most one send per user per 60 s; a refused send does not contact Discord. |
| `/eve-help` | Lists the commands (derived from the command list) and how to start. |

Buttons are checked against the user who pressed them. A press by someone else is refused privately. Every command runs one shared check first (`check = "admit"`), before it defers, shows a prompt or starts a button listener, and counts once per invocation against `SECURITY__COMMAND_RATE_LIMIT_PER_MINUTE` calls per user per minute. The login reply lists the ESI scopes it requests (it says "No other access is requested" only when `EVE__SCOPES` is empty).

## Gateway and registration
At start-up `DiscordService` registers the commands over REST first (globally, or in `DISCORD__DEV_GUILD_ID` when set; guild registration appears at once, global registration can take up to an hour), then connects the gateway. A refused token stops the app. Shutdown closes the shards. Command errors reach the user as an ephemeral, actionable message that exposes no internals.

## Fallback for unsupported delivery
Private messages can fail permanently (`50278`, `50007`). The app records "needs attention" with the reason, shows it in `/eve-profile`, never retries, and a later successful `/eve-test-notification` clears it. Guild-channel delivery is not part of the MVP.
