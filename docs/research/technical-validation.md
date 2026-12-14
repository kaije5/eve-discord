# Technical validation summary

Status: Phase 0 in progress. Last updated 2026-12-14. Classes: **Doc**, **Live**, **Assumed**, **Not found**, **Blocked**. Detail lives in the linked research documents; this file only summarizes and tracks decisions.

## Findings

| # | Topic | Result | Class | Detail |
|---|---|---|---|---|
| 1 | User-install bot can DM its user with no mutual guild | Works | Live | [discord-platform](discord-platform.md) |
| 2 | DM after interaction token expiry (20 min) | Works | Live | same |
| 3 | After uninstall | 403 `50278` | Live | same |
| 4 | While blocked | 403 `50007` | Live | same |
| 5 | "DMs from apps" setting off | Not conclusively tested | Assumed | same |
| 6 | Orders and history are public | Yes | Live | [eve-esi](eve-esi.md) |
| 7 | Orders filter by `type_id`, page size 1,000 | Yes | Live | same |
| 8 | Regional orders include player-structure orders | Yes | Live | same |
| 9 | Market-order rate limit 12,000 tokens per 15 min, 2 per 200 | Yes | Live | same |
| 10 | History updates daily about 11:05 UTC | Yes | Live | same |
| 11 | SSO endpoints, issuer, audience, `sub` format | Documented | Doc | [eve-sso](eve-sso.md) |
| 12 | PKCE with secret, zero-scope login, localhost redirect, refresh rotation | Unknown | Not found | same |
| 13 | Dependency set and MSRV | Selected, not compiled together | Doc | [rust-dependencies](rust-dependencies.md) |

## Decisions (project owner, 2026-12-14)
1. **Notification fallback:** deferred past the MVP; DM first (reversed 2026-12-14). Public HTTPS for the SSO callback via Tailscale Funnel.
2. **Market scope is a per-alert selector.** Each alert chooses what counts as its market: include player-structure orders, NPC stations only, or one specific location. Default to be set in the design (proposal: entire region including structures, disclosed in output).
3. **SSO verification:** no separate spike. Unknown SSO behavior is verified while building Phase 3, with the EVE developer application. Record each finding in `eve-sso.md`.
4. **Reusable modules per use case.** Each use case (market alerts first; manufacturing, wallet, and others later) is a self-contained module behind a common interface, so a new use case is added without changing the core. The module boundary is defined in the architecture design.
5. **Credentials:** Discord test application and EVE developer application are available to the owner. A public HTTPS callback is not needed until deployment.

## Risks still open
- Capacity: 1,000 item-region markets use about half the market-order token budget at a 5-minute cadence, assuming one page per item. Items over 1,000 orders and a shared IP bucket can change that.
- `testcontainers` on podman is unverified.
- Discord Developer Terms and Policy were not read; unsolicited-DM rules there are unchecked.
- EVE developer license restricts the app to non-commercial use and requires player consent for tracking.
- Verification still needing live access is listed at the end of each research document.
