# Project status

Last updated: 2026-12-15. Update this file whenever a phase task finishes or a blocker appears. Do not mark unexecuted tests as passing.

## Phases
| Phase | State |
|---|---|
| 0 Research and validation | Done except the live items below |
| 1 Specifications and foundation | In progress, branch `phase-1-foundation`, plan `superpowers/plans/2026-12-14-phase-1-foundation.md` |
| 2 to 8 | Not started; roadmap at the end of the Phase 1 plan |

## Decisions
See [design section 6](superpowers/specs/2026-12-14-eve-companion-mvp-design.md) and its section 10, and the decisions list in [technical validation](research/technical-validation.md).

## Test results
Phase 1 task results are recorded in the execution ledger and summarized here at phase acceptance.

## Blockers
None.

## Known defects
None recorded.

## Remaining validation (live)
- Discord: the "DMs from apps" privacy setting effect, not conclusively tested ([discord-platform](research/discord-platform.md)).
- EVE SSO: PKCE with a client secret, zero-scope login, `localhost` redirect, refresh-token rotation and lifetime, access-token lifetime and issuer value, revoke format ([eve-sso](research/eve-sso.md)).
- ESI: `If-None-Match` 304 behavior and cost, `range` and `min_volume` semantics, shared IP bucket, SDE license and `published` field, items over one order page ([eve-esi](research/eve-esi.md)).
- Test infrastructure: `testcontainers` against podman on this host ([rust-dependencies](research/rust-dependencies.md)).

## External configuration required
- A Discord test application with a bot token (available to the owner).
- An EVE developer application with client ID, secret and a registered callback URL (available to the owner).
- A public HTTPS callback for EVE SSO through Tailscale Funnel. Port 443 on the host is already used by another service; Funnel allows only 443, 8443 and 10000, so the plan is port 10000. Not yet configured.
