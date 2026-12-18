---
version: 1
slug: "apps-web-src-app-tsx"
primary_target: "apps/web/src/App.tsx"
related_targets: ["apps/web/src/styles/", "apps/web/src/components/"]
---

# Surface brief: workspace web app (/app)

Scope: the signed-in EVE Companion web app served under `/app` (apps/web). Visitor mode: Operate.

Audience and job: a solo pilot beside the EVE client checks their private workspace and plans a home → Jita → home trip: what to take out, what to bring back, what is already promised. Primary actions: review stock, obligations and trip legs; sign in and out; connect Discord.

Constraints: WCAG 2.2 AA; dark scene beside the game client; standard web controls; no CCP branding; real data only, synthetic data labeled.

Chosen direction: Transit Line (chosen 2026-12-18 in the direction round; pick card).

## Direction contract

THESIS: Trips and supply chains are transit lines with stops; the pilot reads a plan the way a rider reads a line diagram. Refuses the category default of stat cards over generic tables.

OWN-WORLD: Graphite ground, flat tonal panels, 1px hairlines. Four line colors (signal blue, line green, line red, line yellow) identify routes and appear as lines and round line bullets. Neo-grotesque signage type with tabular figures. Stops: filled done, hollow pending, ringed interchange; dashed segments are planned.

STORY: The pilot sees at once where their goods are, which legs are done, and what is due; they trust it because stale or missing data is drawn as a broken line with a word, never hidden.

FIRST VIEWPORT: Left nav rail (desktop) or top bar (phone). Heading "Your workspace" with character line bullets. Signature line diagram across the content width: Home → Jita → Home, stops labeled, load and unload volumes in tabular figures beneath each stop. Below: obligations table ordered by due time. Primary action (Plan a trip) top right of the content.

FORM: Transit Line, position 1 on my ordered grounded list (the roll assigned position 6, Night Chart Table; user chose the pick). seed:a3957452dd7a31d2

FINISH: unreviewed and undocumented is unfinished; this build ends with the finish review, the verdict, DESIGN.md, and every shipping raster carrying its provenance
