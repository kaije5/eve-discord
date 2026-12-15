# ADR 0013: Discord notification delivery

## Status
Accepted, implemented in Phase 6

## Context
Live testing (`docs/research/discord-platform.md`) showed a user-installed app can DM its user with no mutual server, after the interaction token expires. Uninstall returns 403 code `50278`; block returns 403 code `50007`.

## Decision
Deliver by DM through a `NotificationSink` port using the bot token. Treat `50278` and `50007` as permanent: stop retrying, mark the user as needing attention, record suppressed notifications, and let the user re-enable with an explicit action. Retry only temporary and rate-limit failures, with bounded backoff. The guild-install fallback is deferred past the MVP.

## Alternatives
Guild-install channel delivery in the MVP (privacy and permission design; deferred by the owner); interaction-token follow-ups (expire after 15 minutes).

## Trade-offs
Users who block or uninstall receive nothing until they act; invalid sends count toward Discord's 10,000 per 10 minutes cap, so permanent failures are never retried.

## Consequences
The sink interface lets a fallback be added without touching the alert engine.

## Reconsider when
Discord restricts bot DMs to users who installed the app, or a fallback is demanded by users.
