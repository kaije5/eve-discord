# EVE Companion · Wormhole corporation roadmap

**2026-12-16 · Direction and order agreed; design and rollout proposed.** Planning only. This replaces the expansion sequence in `0ec615b`, not the original [MVP](master-prompt.md). W01–W10 are product milestones, not renumbered engineering phases. Phase 9 remains monitoring. See [current status](../project-status.md) for what actually works.

## What a member should see on login

**Can I get to Jita, who needs something moved, and what can I do right now?** The home page should answer those questions with an observation time, a responsible person and an action. Members can use Discord for quick actions or the web app for full details. No double entry. Keep the existing personal bot independent of corp membership and web login.

Wanderer stays the map. Companion connects a change on the map to a task, a trade or a shipment. EVE remains where pilots actually accept contracts, move items and pay ISK.

## The build order

| Milestone | What members get | Demonstration before advancing |
|---|---|---|
| W01 · Personal dashboard | Discord sign-in, linked characters, market alerts and preferences. | Edit a preference on the web, see it in Discord, sign out and still use the bot. |
| W02 · Corporation access | Verified membership, roles, home location, optional guild binding and independent organizations. | Removing access blocks an old link, pending notification and Discord action without deleting personal alerts. |
| W03 · Operations board | Post, claim, hand off and close a task on either surface. | Two pilots claim the same job; one wins, both see the same owner. No officer spreadsheet. |
| W04 · Wanderer and exits | Watch for a highsec exit near Jita, see reported conditions, request a scout check and follow the route back to Wanderer. | One qualifying change generates one private opportunity; loss of a link invalidates it and flags the related task. |
| W05 · Local marketplace | Post buy/sell requests and match corp demand before importing or exporting. | Two members match part of an order; only the unmatched balance stays available. No buyback capital used. |
| W06 · Appraisal and gas buyback | Price raw and compressed gas separately, reserve funds, verify private item exchange and record owned stock. | Two offers cannot spend the same ISK. One accepted contract creates one purchase and one stock lot. |
| W07 · Fleet loot | Track participants, corrections, custody, loot, split rules and payment confirmations. | The FC can explain every share, including a late joiner, and reconcile rounding to the exact distributable amount. |
| W08 · Two-way logistics | Combine eligible exports with approved return shopping, assign a pilot and track both legs. | A lost route pauses dispatch without losing cargo records. Delivery, sale and profit reconcile separately. |
| W09 · Stockpiles and structures | Track actual stock, in-flight replenishment, fuel and timers; propose shortfalls. | A shortage proposes one request, not one per sync. A confirmed delivery closes it; missing data never reads as zero. |
| W10 · PI, contributions and finance | Opt-in production matching, reviewed scout credit and realized results. | Local production fills a request, a validated discovery earns credit once and the ledger explains the completed run. |

## First corporation pilot: stop after W04 and use it

Start with one consenting corp, one map, a scout, a hauler and an officer. Pick a Jita distance threshold with the pilots. Give them one real task: **“Tell me when we have a usable highsec exit and someone has checked it.”**

1. The hauler opts in. A scout maps a connection in Wanderer as usual, not twice.
2. Companion distinguishes wormhole crossings from known-space gate jumps. It shows what was reported, what is unknown and when the data was fetched. A fresh sync is not a scout check.
3. A pilot claims **Verify exit** privately. Discord and web show the same task and link back to the map. The scout records the observation; the hauler decides whether to travel.
4. If the route changes, the task needs a recheck. If access or data goes stale, suppress the recommendation. Never promise a safe route.

Before investing in the economy, review missed and duplicate alerts against the scouts’ observations, time to claim, completed verifications, stale recommendations and any access leaks. Require a demonstrated withdrawal and no unauthorized disclosure. Ask whether the pilot avoided a repeat question or an unnecessary login. Tune alerts before expanding.

## How the same workflow grows

At W05 local demand can remove a proposed export. At W06 only **purchased** lots enter the export pool. At W08 a hauler takes those lots out and brings approved orders back. At W09 a fuel shortage can suggest a return order. At W10 voluntary PI supply can fill that shortage locally instead. A route update may change the plan; it never changes ownership or proves delivery. Fleet payouts are a separate ledger, not deferred gas payments.

## Decisions and limits

- Keep one Rust application and shared services for Discord and web. Preserve [ADR 0027](../adr/0027-companion-web-and-discord.md). No replacement mapper, automatic in-game actions, public route announcements or new production service.
- Private item exchange, **not consignment**: miner paid on acceptance, buyer bears subsequent risk. A hauler needs no fund access. No rates, deadlines, custody model, rewards or budget defaults have been approved.
- Defer recruitment, doctrine readiness, a general killboard and broad guild automation until this workflow proves useful. Private delivery first; any shared panel needs explicit permission and redaction tests.
- Next: settle browser entry/session policy and review [W01a](../superpowers/plans/2026-12-16-w01-web-foundation.md). W01–W03 need no mapper access. Before live W04 testing, the project owner must request administrator approval for the hosted `wanderer.ltd` map. Never send a key in chat.

## Delivery documents

[Stage backlog and release gates](../superpowers/plans/2026-12-16-wormhole-operations.md) · [Wanderer integration and evidence](../integrations/wanderer.md) · [Identity and buyback design](../superpowers/specs/2026-12-16-platform-expansion-design.md) · [First web implementation plan](../superpowers/plans/2026-12-16-w01-web-foundation.md)
