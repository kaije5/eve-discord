# Product

<!-- impeccable:product-schema 1 -->

Design-facing product record for the web frontend. Product-wide truth stays in [vision](docs/product/vision.md) and the [roadmap](docs/product/expansion-roadmap.md); visual rules live in [DESIGN.md](DESIGN.md).

## Platform

web

## Users

A solo EVE Online pilot who trades, manufactures or hauls. They use the web app on a desktop, usually beside the running game client, to check and plan their private workspace; sometimes on a phone away from the game. One player has several characters (alts) in one workspace. Corporation members and officers are a later, second-stage audience (shared requests, not shared accounts).

## Product Purpose

EVE Companion keeps a pilot's private EVE logistics in one place: market price alerts today; inventory, contracts, hauling trips, planetary industry, manufacturing, planning and finance next (P01–P10). The first release must answer: what can I take out, what must I bring back, and what have I already promised? Success is a pilot completing a home → Jita → home trip from the web without a spreadsheet, with the web and Discord showing the same records.

## Positioning

Web-first private workspace signed in with EVE SSO, with Discord as an optional add-on for commands and private notifications. Market data is collected once per region and item and shared, so the tool stays light on CCP's API however many pilots use it. It explains and plans; the pilot performs every in-game action.

## Operating Context

- Used alongside the EVE client: glancing between game windows and the browser, often on a second monitor.
- EVE vocabulary is native to users: ISK, Jita, hangars, containers, courier contracts, item exchange, alts, PI, BPCs, regions, m³.
- Discord `/eve-login`, `/eve-dashboard` and DMs hand off to and from the web.
- Sessions last 12 hours; sign-in is EVE SSO only.

## Capabilities and Constraints

- Shipped (P01): EVE SSO sign-in, personal workspace, character list, Discord connection status, alert count, sign-out.
- Planned: the P02–P10 modules. Plans, not shipped features.
- Stack: React + TypeScript built by Vite, pnpm, served as static assets by the Rust/Axum app under `/app`. Build-only Node; no Node production service (ADR 0027, ADR 0028).
- ISK is exact (integer hundredths). Stale or missing data is shown as such, never as zero.
- Authorization lives in services; the UI never relies on hiding things for security.

## Brand Commitments

- Name: EVE Companion. The icon `assets/icon.svg` ("ED" monogram on blue) is a placeholder, not a binding commitment.
- CCP imagery from `images.evetech.net` (character portraits, item type icons) may be used under CCP's developer license. CCP logos and game art are never used as the product's own branding; the product must not look official or affiliated with CCP.
- Voice: plain, honest, actionable; no hype. Messages expose no internals.

## Evidence on Hand

No users, testimonials, metrics or screenshots exist yet. Do not fabricate them. Demonstration data must be labeled synthetic.

## Product Principles

1. Private by default: a workspace is never readable by another account.
2. Correct before fast: exact money, no false alerts from stale data, uncertainty shown honestly.
3. Explain, never execute: the app recommends and records; the pilot acts in game.
4. Respect CCP and Discord limits.
5. Honest about what is verified.

## Accessibility & Inclusion

WCAG 2.2 AA. Full keyboard use, visible focus, focus moved to new view headings, no horizontal scroll at 320 px, status and alerts announced to screen readers.
