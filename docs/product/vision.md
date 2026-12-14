# Product vision

Authoritative source for the product vision and who EVE Companion is for.

EVE Companion is a personal Discord application for EVE Online players. A player installs it on their own Discord account, links an EVE character, and receives private notifications about things they care about in the game. The first use case is market price alerts: "tell me when this item's price in this region goes above or below a price, or deviates from its recent average."

## Who it is for
EVE players who trade, manufacture or haul and want market changes pushed to them privately, without running a Discord server or a spreadsheet.

## Why it exists
Market tools usually need a website or a manual check. A Discord command and a private message fit how players already communicate, and shared market collection keeps the load on CCP's API small however many players use it.

## What it grows into
A platform: every future use case (manufacturing profitability, wallet, industry jobs, skill queue, and more) is added as a separate module without changing the core. See `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md`.

## Principles
Private by default, correct before fast (exact money, no false alerts from stale data), respectful of CCP and Discord limits, and honest about what is verified.
