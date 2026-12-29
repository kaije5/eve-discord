# ADR 0043: Discord commands reach the Go backend as signed HTTP interactions

## Status
Accepted 2026-12-29 for G03.4 of the [Go migration plan](../superpowers/plans/2026-12-28-go-migration.md). Builds on [ADR 0040](0040-go-backend-migration.md), [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) and [ADR 0023](0023-durable-market-notification-attempts.md). The Rust backend keeps using the Gateway until cutover; this ADR changes nothing in it.

## Context
Poise and Serenity gave the Rust backend a Gateway connection for slash commands and button presses. The Go build has no approved Discord library, and the product only ever answers an interaction (a command or a button) and sends private messages through REST. It never reads guild events, presence or message content. Discord offers two ways to receive an interaction: the Gateway (a long-lived websocket with heartbeats, resume and sharding) or an HTTPS endpoint that receives each interaction as a signed POST.

## Decision
The Go backend receives interactions on an HTTPS endpoint of the existing web server (`POST /discord/interactions`) and answers them synchronously. The endpoint:
- verifies the Ed25519 signature over timestamp and body with the application's public key (`EVE_COMPANION__DISCORD__PUBLIC_KEY`), rejects a timestamp more than 300 seconds from the injected clock, and reads at most 64 KiB, all before any parsing;
- answers `PING` itself and hands commands and button presses to one `Router` with the Discord user ID taken from the signed payload (`member.user.id` for guilds, `user.id` for DMs), never from a field a user can choose;
- sends every reply as an ephemeral message with no allowed mentions; a confirmation button is edited in place (response type 7) so it cannot be pressed twice;
- never echoes an internal error: a panic in the router becomes an empty 500.

Outgoing REST (`platform/discord`) is one client with one attempt per call. It sends a stable `nonce` with `enforce_nonce`, classifies Discord's answers, never retries `50007` or `50278`, honors `Retry-After` and the global limit, and reports an answer that was lost after the request was written as an unknown outcome so the delivery ledger of ADR 0023 keeps it.

Account confirmations are stateless in the button and stateful in the one-time store: the custom ID carries only the action, the owner and a nonce, and the nonce is a single-use key in the store that names the family and the owner. A press from another user, a replay, an expired prompt or a mismatched action changes nothing.

## Alternatives
- **Gateway with a Go Discord library.** Mature, but adds a dependency with its own cache, rate limiter and reconnect state, a second process-wide connection to supervise, and shutdown and resume behavior that the job engine would have to coexist with. The product uses none of the events it brings.
- **Write a minimal Gateway client.** Heartbeats, resume, sequence tracking and shard rules are easy to get subtly wrong and are tested only against a live Discord. Rejected as more risk than a signature check.
- **Defer the reply and edit it later.** Needs a token-scoped webhook follow-up path and a durable record of who is waiting. Not needed for the current commands, whose work fits the time limit.

## Trade-offs
- Discord requires an answer within 3 seconds. Every command here is a few indexed queries, but `/eve-test-notification` sends a direct message (creates a DM channel, then posts) inside that time. If Discord is slow, the user sees Discord's own "did not respond" error; the attempt is still recorded, because delivery goes through the ledger, and a retry of the command is safe. A deferred reply is the fix if this shows up in practice.
- The public web port must be reachable by Discord. The operator registers the endpoint URL in the developer portal and switches over at cutover; until then the Rust backend's Gateway answers. Both must never receive the same application's interactions: the portal accepts one URL, and while it is set the Gateway receives no interaction events.
- The endpoint is public, so the signature check is the only gate. It runs first and fails closed.

## Consequences
The Go backend needs no Discord library and no long-lived connection; a restart loses no state. The operator adds `EVE_COMPANION__DISCORD__PUBLIC_KEY` and the interactions URL as an explicit cutover step (`docs/operations/configuration.md`, `docs/integrations/discord.md`). Without the key the Go backend does not serve the endpoint, so a missing key shows as unanswered commands, not as an unauthenticated endpoint. Tests use a generated key pair and a fake Discord server; a live check is opt-in and uses a test application only.

## Reconsider when
Revisit if a feature needs events only the Gateway delivers (guild membership, message content), if a command needs more than 3 seconds, or if the interactions URL cannot be exposed in a deployment.
