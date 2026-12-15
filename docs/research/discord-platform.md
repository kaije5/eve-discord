# Discord platform research

Status: Phase 0 partial. Verified 2026-12-14. Classes: **Doc** = verified through documentation, **Live** = verified through live testing, **Assumed**, **Unsupported**.

## Proactive DM to a user-installed app's user (spike)

Spike code: `spikes/discord-dm/` (throwaway). Raw log: `docs/research/discord-dm-spike-log.jsonl` (snowflake IDs redacted). Test app was installed to one user account only; the bot was in **0 guilds** (checked via `GET /users/@me/guilds` before and after).

| Scenario | Result | Class |
|---|---|---|
| Immediate DM from slash command, no mutual guild | Delivered | Live |
| DM 1 min later, bot token only | Delivered | Live |
| DM 20 min later (interaction token expired after 15 min) | Delivered | Live |
| After user uninstalled the app | `create DM` OK, send fails: 403, code `50278` "no mutual guilds" | Live |
| After reinstall (no new opt-in command) | Delivered | Live |
| While user blocked the bot | `create DM` OK, send fails: 403, code `50007` | Live |
| After unblock | Delivered | Live |
| "DMs from apps" privacy setting off | Delivered, but the user did not confirm the setting was actually off | **Not conclusively tested** |

Uninstall and block steps were run on the user's word that they were done; the error codes match, which supports it.

### Conclusions
- A user-installed app can DM its installing user with no mutual guild, after the interaction token expires, using only the bot token. **Live**; the docs do not state this.
- Uninstall (`50278`) and block (`50007`) fail with different codes, so the notification worker can classify them separately. **Live**.
- Opt-in state is ours to track. Delivery stops on uninstall or block and resumes without a new command. **Live**.
- Creating the DM channel succeeds even when sending will fail, so it proves nothing about deliverability.
- Install scope used: `applications.commands` only. `bot` scope with user install is undocumented. **Doc**.
- Observed `interaction.context` values: `Guild` (invoked in a server the bot is not in) and `BotDm`.

### Open
- Re-run the "DMs from apps off" scenario with the setting confirmed off.
- Whether Discord applies extra rules to user-installed apps messaging after long inactivity. Unknown.

## Documented limits (docs.discord.com, verified 2026-12-14)
- Interaction tokens last 15 minutes; initial response within 3 seconds. [receiving-and-responding](https://docs.discord.com/developers/interactions/receiving-and-responding)
- Followups: 5 max per interaction for a user-installed app not in the server. Same page.
- Create DM: "DMs should generally be initiated by a user action." Opening many DMs quickly may be rate limited. [resources/user](https://docs.discord.com/developers/resources/user)
- Error codes `50007`, `50278`, `10013`, `50001`, `40001`, `40003`: [opcodes-and-status-codes](https://docs.discord.com/developers/topics/opcodes-and-status-codes)
- Global limit 50 req/s; invalid requests (401/403/429) capped at 10,000 per 10 minutes. [rate-limits](https://docs.discord.com/developers/topics/rate-limits)
- `APPLICATION_DEAUTHORIZED` webhook event exists; needs a public HTTPS endpoint with Ed25519 signature validation and a 204 reply within 3 s. [webhook-events](https://docs.discord.com/developers/events/webhook-events)

## Design implications
- Primary transport: user-install DM. A guild-install fallback is still needed for users who block the bot or uninstall. **Decision (project owner, 2026-12-14, supersedes the earlier one): defer the guild-install fallback; the MVP is DM-first.** Design the delivery abstraction so a fallback can be added later.
- Treat `50278` as "app uninstalled" and `50007` as "blocked or DMs closed": stop retrying and surface it in `/eve-profile`.
- Failed sends count toward the 10,000-invalid-requests-per-10-minutes cap, so never retry permanent failures.

## Phase 3 live status
No live Discord check was run in Phase 3: no test application or token was available. The "DMs from apps" open item stays open. The checklist is in `docs/project-status.md` (`Phase 3 not verified`).
