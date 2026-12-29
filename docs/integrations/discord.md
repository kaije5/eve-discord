# Discord integration

Authoritative source for how the application uses the Discord API (research lives in research/discord-platform.md).

Status: Implemented through Phase 6. Live behavior against a real Discord application is not yet verified (see `docs/project-status.md`).

## Install and interaction contexts
Every command is installable to a guild or to a user (`Guild`, `User`) and usable in guilds, bot DMs and private channels (`Guild`, `BotDm`, `PrivateChannel`), so a user who installed the app only for themselves can use it anywhere. Replies that contain account data are ephemeral and suppress mentions (`ephemeral_reply`).

## Private messages
`DiscordDirectSink` creates the DM channel and sends one embed with the bot token. The worker controls application retries and Serenity handles Discord rate limits. Failures are classified in `classify_send_failure`:
| Discord | Meaning | Class |
|---|---|---|
| code `50278` | app not installed for the user | permanent, `AppUninstalled` |
| code `50007` | user blocked the app or closed DMs | permanent, `Blocked` |
| HTTP 429 | rate limited | `RateLimited` (serenity already waits for its own buckets) |
| HTTP 401 | application authentication failed | permanent for this notification |
| HTTP 403, 404 | permission denied or invalid destination | permanent, mark recipient as needing attention |
| other 4xx | rejected | permanent |
| 5xx, network | outage | transient |
The permanent codes decide before the status, because a repeated send would count toward Discord's invalid-request cap (10,000 per 10 minutes). Failure text carries no Discord message text, URL or id.

## Account commands (module `accounts`)
| Command | Behavior |
|---|---|
| `/eve-login` | Replies privately with the EVE login link, valid for `SECURITY__OAUTH_STATE_TTL_SECS`. |
| `/eve-logout` | Asks for confirmation, then unlinks every character. Alerts, consent and delivery state are kept. |
| `/eve-delete-account` | Asks for confirmation, then deletes the caller's character links, consent, delivery state, alerts, crossings and notification records ([data retention](../security/data-retention.md#account-deletion)). Can be repeated after a partial failure. |
| `/eve-profile` | Shows the Discord account, linked character and ID, login date, notification status with the reason when it needs attention, active alert count and account creation date. Shows no credential. A user who has alerts but has not signed in anywhere yet still sees their count; the command creates the user's workspace (as every other command does) so the count can be asked for by workspace. |
| `/eve-test-notification` | Explains what will happen and asks for confirmation (this is the opt-in), then sends one private message and records the result. At most one send per user per 60 s; a refused send does not contact Discord. |
| `/eve-dashboard` | Only when `EVE_COMPANION__WEB__ENABLED=true`; with web off the command is not registered. Replies privately with the plain address `<public origin>/app/` (no query, token or session) and says that the link signs nobody in. It looks up whether the caller has a linked character (one read of the linked characters of the Discord user), creates no workspace and runs the shared command limit. A caller with a linked character is told to sign in with that character or another character linked to the same workspace (a character that is not linked opens a separate, empty workspace). A caller without one is told that no EVE character is linked to the Discord account, to run `/eve-login`, and, when they already signed in on the page, to run `/eve-login` with the same character to connect Discord to that workspace. Both replies carry the same plain address. A failed lookup gives the usual error reply, without the link. |
| `/eve-help` | Lists every registered command (from the client's command list, all modules) and how to start. |

## Alert commands (module `market-alerts`)
| Command | Behavior |
|---|---|
| `/eve-market-price-alert` | `item` (required, autocomplete), `price` (required, ISK such as `180000`, `180,000` or `4.50`), `direction` (above, default; or below), `region` (autocomplete, default `MARKET__DEFAULT_REGION_ID`, The Forge), `price_type` (sell, default; or buy), `station` (autocomplete over NPC stations, or a structure id), `scope` (whole region, default; or NPC stations only; ignored when `station` is given), `repeat` (default true). |
| `/eve-market-average-alert` | As above with `percentage` (required, such as `15` or `2.5`) instead of `price`, and `period` (a day count from MARKET__SUPPORTED_PERIODS_DAYS, defaulting to 7 when available or the first configured window). |
| `/eve-list-alerts` | The caller's alerts, up to 8 per page within the 4,096-character description limit (`page` option): number, item, scope with region and station, type and threshold, latest price with its age or "stale", regional average and current deviation for average alerts, active/paused/completed with the evaluation phase, when it last fired and what happened to that notification, and the user's notification status. |
| `/eve-pause-alert`, `/eve-resume-alert`, `/eve-delete-alert` | `alert` (autocomplete over the caller's own alerts, or the number). |

Creating replies with the alert, discloses the regional baseline for station and NPC-station average alerts, and says when notifications are off because consent is missing or delivery is blocked. Buy alerts on one station say that buy orders elsewhere which reach it are not counted, so the real best buy price may be higher. Item, region and station autocomplete read the local catalog only, never ESI. Alert numbers are checked against the caller's own alerts in the service; another user's number answers exactly like a missing one. Semantics are in [alert engine](../architecture/alert-engine.md).

Buttons are checked against the user who pressed them. A press by someone else is refused privately. Every command runs one shared check first (`check = "admit"`), before it defers, shows a prompt or starts a button listener, and counts once per invocation against `SECURITY__COMMAND_RATE_LIMIT_PER_MINUTE` calls per user per minute. Alert commands share the same budget through `kernel::CommandAdmission`. The login reply lists the ESI scopes it requests (it says "No other access is requested" only when `EVE__SCOPES` is empty).

## Trip command (module `logistics`)
| Command | Behavior |
|---|---|
| `/eve-trips` | Registered only when `EVE_COMPANION__LOGISTICS__ENABLED=true`. Uses the shared command budget and defers privately before loading the caller's open trips: for each, its phase, what to take or buy (`Take 50 × Tritanium (manual)`), and what is in the pilot's custody to deliver. Buttons appear under the message, with at most 25. Each button carries the same short line reference as its matching instruction. When the message reaches its text or button limit, it keeps each instruction and its button together and points to the web for the rest. A cancelled trip with goods still in custody says so and points to the web for returning or losing them. A caller with no workspace or no open trip is told they have no trips in progress and to plan one on the web; the command creates no workspace. |

A button carries the line and the totals it was drawn from (`trip:c|d:{line}:{from}:{to}`). The id is not proof of anything: the line is looked up in the workspace of the user who pressed, so another user's id answers "that trip line was not found". A press whose totals no longer match answers that the trip changed and asks for `/eve-trips`; a press for a step already recorded (here or on the web) answers with the recorded state and counts nothing again. Answers are fixed sentences and expose no internals.

## Gateway and registration
Every module's commands run on one client. Their data is `platform_discord::BotData`, a registry of services by type; the composition root registers each module's service ([ADR 0022](../adr/0022-shared-discord-data-and-cross-module-ports.md)). At start-up `DiscordService` registers the commands over REST first (globally, or in `DISCORD__DEV_GUILD_ID` when set; guild registration appears at once, global registration can take up to an hour), then connects the gateway. A refused token stops the app. Shutdown closes the shards. Command errors reach the user as an ephemeral, actionable message that exposes no internals.

## Go backend: signed HTTP interactions
The Go backend ([ADR 0043](../adr/0043-http-interactions-ingress.md)) has no Gateway connection. Discord posts each command and button press to `POST /discord/interactions`, signed with the application's Ed25519 key. The handler verifies the signature and a timestamp within five minutes before it reads anything else, answers `PING`, takes the caller from the signed payload (`member.user` in a guild, `user` in a DM) and answers privately with no allowed mentions; it needs `EVE_COMPANION__DISCORD__PUBLIC_KEY`, and without it the endpoint is not served. At start the Go backend registers the account commands over REST (globally, or in `DISCORD__DEV_GUILD_ID`) and a refused bot token stops start-up. Confirmation buttons (`acct:{action}:{owner}:{nonce}`) carry no authority: the owner in the id must equal the user who pressed it, and the nonce is a single-use entry in the one-time store that names the action and the owner, so a foreign, replayed, expired or mismatched press changes nothing. Replies are answered inside Discord's 3 seconds. Outgoing messages go through one client that makes one attempt, sends a stable `nonce` with `enforce_nonce` when the message has one, never retries `50007` or `50278`, and reports an answer lost after the request was written as unconfirmed.

## Fallback for unsupported delivery
Private messages can fail permanently (`50278`, `50007`). The app records "needs attention" with the reason, shows it in `/eve-profile`, never retries, and a later successful `/eve-test-notification` clears it. Guild-channel delivery is not part of the MVP.

## Market DM controls

Each delivered alert offers **Market details** for the latest scoped price and freshness, and **Manage alerts** for the current status and applicable commands. Repeating alerts also offer **Pause alert**. A pause applies only to the newest triggered event and becomes invalid after a pause or deletion, even after resuming.

The gateway routes persistent component ids by namespace and defers the response privately. Every handler checks the shared command limit, the interacting Discord user, delivery record and alert ownership. State-changing actions check again inside the write transaction. Unknown, deleted or other users' alerts reveal no details. These controls survive a process restart and require no per-message listener.
