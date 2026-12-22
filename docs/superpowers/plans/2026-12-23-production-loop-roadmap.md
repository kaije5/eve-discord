# Production loop roadmap update · implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add the approved Production loop stage (L01–L06) to the roadmap and the documents that point at it, so the next piece of work after P08 is L01.

**Architecture:** Documentation only. The [design](../specs/2026-12-23-production-loop-design.md) is the source; the roadmap, module specs, product record, doc index and status page link to it and record the decisions. No code, migration or configuration change.

**Tech Stack:** Markdown, `scripts/check-docs.sh`.

**Spec:** [2026-12-23-production-loop-design.md](../specs/2026-12-23-production-loop-design.md)

## Global Constraints

- Start only after P08 (PR #43, `feat/p08-planner`) is merged into `main`. The owner asked to finish open work first.
- Work on branch `docs/production-loop` (it holds the design commit `6c7bd6d`), rebased on `main`.
- Order: P08 merge, then L01 → L02 → L03 → L04 → L05 → L06, all before the corporation stage C01–C06.
- P08 stays as built; L03 extends it. P10 is absorbed into L04, with combined trips and surplus exports in L06 unless L04's design takes them.
- No requirement is removed (AGENTS.md "Do not silently weaken acceptance criteria or remove requirements"): every P07, P08 and P10 item keeps the home given in the design's table.
- These are plans, not shipped features. Write it that way.
- Each concern has one document: the roadmap table summarizes and links; the design holds the detail. Don't copy the design's sections into other files.
- Every Markdown file under `docs/` starts with a level-1 title (`scripts/check-docs.sh`).
- Plain, honest voice, no hype ([PRODUCT.md](../../../PRODUCT.md) brand commitments).

## Review Focus

1. **Broken relative links.** The new links cross `docs/product`, `docs/superpowers/specs` and the repo root. The final task runs a link check over every changed file.
2. **ADR and migration numbers.** If P08 took ADR 0037 and migration 0030 on merge, the status entry must cite the numbers on `main`, not the branch's. Task 3 reads them from `main`.
3. **The roadmap contradicting itself.** The old line "After P08 prove the complete production loop" and "Second stage" must agree with the new stage order. Task 1 greps for both.
4. **Status page claims.** Record only what is true: the design is approved, nothing in L01–L06 is built. Task 3's grep makes sure the new status entry says "not started".
5. **The design doc's status** must change from "awaiting approval" to approved, or readers will treat it as a proposal. Task 2 checks it.

---

### Task 0: Rebase on main after P08

**Files:** none changed.

- [ ] **Step 1: Confirm P08 is merged**

Run: `gh pr view 43 --json state -q .state`
Expected: `MERGED`. If not, stop. This plan waits for it.

- [ ] **Step 2: Rebase**

Run: `git fetch origin && git switch docs/production-loop && git rebase origin/main`
Expected: clean rebase. `git log --oneline -1` shows the design commit on top of `main`.

---

### Task 1: Add the stage to the expansion roadmap

**Files:**
- Modify: `docs/product/expansion-roadmap.md`

- [ ] **Step 1: Amend the header line.** After the sentence "These are plans, not shipped features." add: "**Amended 2026-12-23:** the [Production loop](#production-loop-from-a-goal-to-a-realized-result) stage (L01–L06) follows the first release and precedes the second stage ([design](../superpowers/specs/2026-12-23-production-loop-design.md))."

- [ ] **Step 2: Update the P08 and P10 rows** of the first-release table. Keep each row's proof and append:
  - P08: "Built ([PR #43](https://github.com/kaije5/eve-discord/pull/43)); extended by L03."
  - P10: "Absorbed into L04 (explain, accept as draft, dismiss) and L06 (combined trips, surplus exports)."

- [ ] **Step 3: Replace** "After P08 prove the complete production loop." with "After P08 prove the complete production loop through the Production loop stage below."

- [ ] **Step 4: Insert the new section** between the first-release section and "## Second stage". Use this exact content:

```markdown
## Production loop: from a goal to a realized result

**Approved 2026-12-23.** One loop: a goal or a profitable idea becomes a build plan; stock, jobs, PI and trips supply it; finance shows the result. The home page answers "what needs me, in what order?". Data that ESI or CCP's static data can supply is filled in; manual entry is an override. Owned blueprints plus a watchlist, never a whole-market scan. Details, decisions and the home of every P07, P08 and P10 requirement: [design](../superpowers/specs/2026-12-23-production-loop-design.md). Each item gets its own design, ADR and plan.

| Order | Deliverable | Proof for the pilot |
|---|---|---|
| L01 | Fill in from EVE | Pick a blueprint you own: the plan arrives prefilled (ME, TE, runs, materials, install cost) and matches the in-game install dialog. The owner checks one or more production lines in game; until then figures are labeled "not yet checked in game". |
| L02 | Today page, industry, PI and planning pages, grouped settings | An extractor about to expire appears under "Needs you now" with a link and leaves by itself once a sync shows it restarted. Every setting sits in a category with an information bubble. |
| L03 | Build planner (extends P08) | "Build 2 Hulks" expands the full tree, auto-picks stock, shows build versus buy for each part, and one accepted purchase appears on the next Jita trip with no retyping. |
| L04 | Profit finder (absorbs P10) | The list shows which owned blueprints and watchlist items build at a profit, with the figures behind each; "Build this" opens a prefilled goal. |
| L05 | Stockpile targets | A shortfall against a target proposes one replenishment, not one per sync; nothing is placed in game. Brainstormed when reached. |
| L06 | Combined trips and surplus exports | Rank a combined trip or an export of delivered surplus with its inputs shown; folded into L04 if its design finds it small. |

Start L01 after P08 is merged. All of L01–L06 come before C01.
```

- [ ] **Step 5: Update "## Second stage".** Its first sentence becomes "After the Production loop stage, first invite another player to an independent private workspace and prove isolation in both directions." Leave the rest unchanged.

- [ ] **Step 6: Update "## Handoff".** Append: "For the Production loop, start with the [design](../superpowers/specs/2026-12-23-production-loop-design.md); L01 needs its own design and plan first."

- [ ] **Step 7: Verify**

Run: `grep -n "Production loop\|L01\|L06\|PR #43\|Absorbed into L04" docs/product/expansion-roadmap.md && bash scripts/check-docs.sh`
Expected: every term present; check-docs exits 0.

- [ ] **Step 8: Commit**

```bash
git add -- docs/product/expansion-roadmap.md
git commit -m "docs(roadmap): add the Production loop stage (L01–L06)" -- docs/product/expansion-roadmap.md
```

---

### Task 2: Point the module specs, product record, index and design at the stage

**Files:**
- Modify: `docs/superpowers/specs/2026-12-17-personal-modules.md`
- Modify: `PRODUCT.md`
- Modify: `docs/README.md`
- Modify: `docs/superpowers/specs/2026-12-23-production-loop-design.md`

- [ ] **Step 1: personal-modules.md.** Directly under the `## P08 · Production planner` heading add: "*Built in PR #43. [L03](2026-12-23-production-loop-design.md#l03--build-planner-extends-p08) extends it with the build tree, build versus buy and hub prices.*" Directly under `## P10 · Recommendations` add: "*Absorbed into [L04](2026-12-23-production-loop-design.md#l04--profit-finder-absorbs-p10) and [L06](2026-12-23-production-loop-design.md#l06--combined-trips-and-surplus-exports-later). The requirements below stay; the design lists where each one goes.*" Change nothing else.

- [ ] **Step 2: PRODUCT.md.** Replace "- Planned: the P02–P10 modules. Plans, not shipped features." with "- Planned: the remaining P-stage work and the Production loop (L01–L06): a Today home page, prefilled data from EVE, a build planner with build versus buy and hub prices, and a profit finder for owned blueprints. Plans, not shipped features." Under "Product Purpose", after "manufacturing, planning and finance next (P01–P10)", add "; then the Production loop that connects them (L01–L06)".

- [ ] **Step 3: docs/README.md.** In the line that starts `[Personal-first roadmap]`, insert after the `[P01–P10 delivery plan](...)` link: ` · [Production loop design](superpowers/specs/2026-12-23-production-loop-design.md) · [Production loop roadmap plan](superpowers/plans/2026-12-23-production-loop-roadmap.md)`.

- [ ] **Step 4: Design status.** In the design, replace the status line with "**Status:** approved by the owner 2026-12-23. Added to the [expansion roadmap](../../product/expansion-roadmap.md#production-loop-from-a-goal-to-a-realized-result). Each L item gets its own design, ADR and plan, as P01–P09 did. These are plans, not shipped features."

- [ ] **Step 5: Verify**

Run: `grep -n "awaiting" docs/superpowers/specs/2026-12-23-production-loop-design.md; grep -c "production-loop" docs/README.md docs/superpowers/specs/2026-12-17-personal-modules.md PRODUCT.md; bash scripts/check-docs.sh`
Expected: first grep prints nothing. Counts: README 2, personal-modules 3, PRODUCT 0 (it names the stage, not the file). check-docs exits 0.

- [ ] **Step 6: Commit**

```bash
git add -- docs/superpowers/specs/2026-12-17-personal-modules.md PRODUCT.md docs/README.md docs/superpowers/specs/2026-12-23-production-loop-design.md
git commit -m "docs: link the Production loop from module specs, product record and index" -- docs/superpowers/specs/2026-12-17-personal-modules.md PRODUCT.md docs/README.md docs/superpowers/specs/2026-12-23-production-loop-design.md
```

---

### Task 3: Record the stage in project status

**Files:**
- Modify: `docs/project-status.md`

- [ ] **Step 1: Read the merged numbers.** Run `ls docs/adr | grep -i planner; ls migrations | grep -i planning` on the rebased branch. Use these names in Step 2, not 0037/0030 from memory.

- [ ] **Step 2: Add a section** directly before the first existing `## P` section:

```markdown
## Production loop · approved, not started (2026-12-23)

[Design](superpowers/specs/2026-12-23-production-loop-design.md) · [Roadmap](product/expansion-roadmap.md#production-loop-from-a-goal-to-a-realized-result) · [Roadmap update plan](superpowers/plans/2026-12-23-production-loop-roadmap.md)

The owner approved a new stage, L01–L06, after P08 and before the corporation stage: prefilled data from EVE (L01), a Today page with industry, PI and planning pages and grouped settings (L02), a build planner extending P08 (L03), a profit finder absorbing P10 (L04), stockpile targets (L05), and combined trips and surplus exports (L06). Nothing in it is built. Next: L01's own design and plan. L01 closes with the owner comparing one or more production lines of an owned blueprint against the in-game install dialog.
```

- [ ] **Step 3: Update the first paragraph.** Set "Last updated 2026-12-23." and add after the date: "P08 planner is on main (<ADR and migration from Step 1>); next is the [Production loop](#production-loop--approved-not-started-2026-12-23) stage."

- [ ] **Step 4: Verify**

Run: `grep -n "Production loop · approved, not started" docs/project-status.md && bash scripts/check-docs.sh`
Expected: one match; check-docs exits 0.

- [ ] **Step 5: Commit**

```bash
git add -- docs/project-status.md
git commit -m "docs(status): record the approved Production loop stage" -- docs/project-status.md
```

---

### Task 4: Check links and open the PR

**Files:** none changed, unless the link check finds a fault.

- [ ] **Step 1: Link check** over the changed files, except this plan (its quoted snippets hold links relative to other files). Every relative link target must exist; anchors are checked by eye in the rendered PR.

Run:
```bash
for f in $(git diff --name-only origin/main -- '*.md' | grep -v 'plans/2026-12-23-production-loop-roadmap.md'); do
  d=$(dirname "$f")
  grep -oE '\]\([^)#]+' "$f" | sed 's/](//' | grep -v '^https\?:' | while read -r l; do
    [ -e "$d/$l" ] || echo "BROKEN $f -> $l"
  done
done
```
Expected: no `BROKEN` lines.

- [ ] **Step 2: Full docs check**

Run: `bash scripts/check-docs.sh`
Expected: exit 0.

- [ ] **Step 3: Push and open the PR** with title "docs: Production loop stage (L01–L06)". In the body, summarize the stage, link the design, and state "Documentation only; no code, migration or configuration change. Checks: `scripts/check-docs.sh`, relative link check." End with the attribution line. Link the PR in the thread.

- [ ] **Step 4: Confirm the rendered anchors.** In the PR's rendered view, click the four new anchors: roadmap section, the L03, L04 and L06 headings from personal-modules, and the status section. Fix any slug that GitHub renders differently, then push.
