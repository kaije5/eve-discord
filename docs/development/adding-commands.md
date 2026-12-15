# Adding commands

Authoritative source for how a module adds a slash command.

Status: Phase 3 rules recorded from `modules/accounts`; Phase 5 adds shared command data and admission.

## Rules for a command
- Define it in the module's `discord` folder with `#[poise::command(slash_command, rename = "eve-...")]`; the doc comment is the Discord description (1 to 100 characters). Return it from the module's `commands()` through `platform_discord::apply_contexts`, which sets guild and user install and the guild, bot-DM and private-channel contexts.
- Defer ephemerally first (`ctx.defer_ephemeral()`); account data never goes to a public channel. Use `ephemeral_reply` for plain text so mentions are suppressed.
- Take the caller from the interaction (`ctx.author()`), never from an argument.
- Keep wording in a pure `render` function so it is testable without Discord, and keep the decision in the application service.
- Buttons: encode `module:action:owner:nonce` and, when a press arrives, call the `authorize` function with the user who actually pressed it. A component id is never proof of authorization. A press by another user gets a private refusal and changes nothing. Confirmations expire after 60 s and remove their buttons.
- Errors shown to users come from `user_message()`: actionable, no ids, no internals. Log the error category, not upstream bodies.
- `/eve-help` lists the client's registered commands, so new commands appear without editing it.
- Command data is `platform_discord::BotData`. Fetch the module's service with `ctx.data().get::<Service>()`; the composition root registers it with `BotData::with` and appends the module's `commands()` in `apps/companion/src/discord.rs` ([ADR 0022](../adr/0022-shared-discord-data-and-cross-module-ports.md)).
- Run the shared limit first (`check = "admit"`) through `kernel::CommandAdmission`, so every module draws on one per-user budget.
- Arguments that name an object owned by the caller (such as an alert number) are checked in the service against the caller; autocomplete offers only the caller's own objects.
