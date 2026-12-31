import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ColoniesPage } from "./Colonies";
import { IndustryPage } from "./Industry";
import { PlanningPage } from "./Planning";
import type { Colonies, Industry, IndustryPlan, Me, Planning, PlanningGoal } from "./api";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [{ id: "1", name: "Main Pilot", primary: true }],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};
const NOW = 1_800_000_000_000;
const HOUR = 3_600_000;

type Step = { status: number; body?: unknown };
function script(steps: Step[]) {
  const f = vi.fn(async (_url: string, _init?: RequestInit) => {
    const next = steps.length > 1 ? steps.shift() : steps[0];
    if (!next) throw new Error("unexpected request");
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), { status: next.status });
  });
  vi.stubGlobal("fetch", f);
  return f;
}
afterEach(() => vi.unstubAllGlobals());

const plan = (over: Partial<IndustryPlan> = {}): IndustryPlan => ({
  id: "p1",
  name: "Hulks for the fleet",
  blueprint_id: "b1",
  product_type_id: 22544,
  runs: "2",
  status: "finished",
  ends_at_unix_ms: String(NOW - HOUR),
  install_fee: null,
  expected_output: "2",
  delivered_output: null,
  inputs: [{ type_id: 34, quantity: "1000", reservation_held: true }],
  version: 3,
  ...over,
});
const industry = (plans: IndustryPlan[]): Industry => ({ plans_enabled: true, blueprints: [], plans });

describe("IndustryPage", () => {
  it("shows each plan with its status in words and records a delivery", async () => {
    const f = script([
      { status: 200, body: industry([plan()]) },
      { status: 204 },
      { status: 200, body: industry([plan({ status: "delivered", delivered_output: "2" })]) },
    ]);
    render(<IndustryPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    const row = await screen.findByRole("listitem", { name: /Hulks for the fleet/ });
    expect(within(row).getByText("Finished, not delivered")).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: /Record delivery of Hulks for the fleet/ }));
    await waitFor(() => expect(f.mock.calls[1]?.[0]).toBe("/api/v1/industry/plans/p1/deliver"));
    expect(JSON.parse(String(f.mock.calls[1]?.[1]?.body))).toEqual({ quantity: 2 });
    expect(await screen.findByText("Delivered")).toBeInTheDocument();
  });

  it("offers no delivery button for a plan that is not finished", async () => {
    script([{ status: 200, body: industry([plan({ status: "running" })]) }]);
    render(<IndustryPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    await screen.findByText("Running");
    expect(screen.queryByRole("button", { name: /Record delivery/ })).toBeNull();
  });

  it("says so when there are no plans", async () => {
    script([{ status: 200, body: industry([]) }]);
    render(<IndustryPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    expect(await screen.findByText("No production plans yet.")).toBeInTheDocument();
  });
});

const colonies = (over: Partial<Colonies> = {}): Colonies => ({
  colonies: [
    {
      character_id: "1",
      planet_id: "40000001",
      planet_type: "barren",
      last_update_unix_ms: String(NOW - 2 * HOUR),
      observed_at_unix_ms: String(NOW - HOUR),
      pins: [{ pin_id: "9", type_id: 3060, expiry_unix_ms: String(NOW + 2 * HOUR) }],
      flags: [{ kind: "unrouted_extractor" }],
      expected: [{ pin_id: "9", type_id: 2268, kind: "extraction", amount: null, basis: "unknown", until_unix_ms: null }],
    },
  ],
  pickups: [],
  ...over,
});

describe("ColoniesPage", () => {
  it("shows expiry in words, flags in words and an unknown amount as a word, never zero", async () => {
    script([{ status: 200, body: colonies() }]);
    render(<ColoniesPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    const card = await screen.findByRole("listitem", { name: /barren/i });
    expect(within(card).getByText(/Due in 2 h/)).toBeInTheDocument();
    expect(within(card).getByText(/extractor is not routed/i)).toBeInTheDocument();
    expect(within(card).getByText("Unknown")).toBeInTheDocument();
    expect(within(card).queryByText("0")).toBeNull();
  });

  it("says so when no colony is known", async () => {
    script([{ status: 200, body: colonies({ colonies: [] }) }]);
    render(<ColoniesPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    expect(await screen.findByText("No colonies read yet.")).toBeInTheDocument();
  });
});

const goal = (over: Partial<PlanningGoal> = {}): PlanningGoal => ({
  id: "g1",
  name: "Two Hulks",
  product_type_id: 22544,
  units: "2",
  state: "active",
  version: 4,
  plan_id: null,
  inputs_consumed: false,
  delivered_output: null,
  surplus_exportable: "0",
  exported: "0",
  lines: [
    { line_no: 1, revision: 2, type_id: 2268, quantity: "500", policy: "wait", received: "0", needed_now: "500", expected_locally: "0", still_to_buy: "500", to_build: "0", blocked: true },
  ],
  suggestions: [],
  exceptions: [{ line_no: 1, kind: "missed_pickup" }],
  ...over,
});
const planning = (goals: PlanningGoal[]): Planning => ({ suggestions_enabled: true, goals });

describe("PlanningPage", () => {
  it("shows the exception in words and replans a line with the goal version", async () => {
    const f = script([
      { status: 200, body: planning([goal()]) },
      { status: 204 },
      { status: 200, body: planning([goal({ exceptions: [], version: 5 })]) },
    ]);
    render(<PlanningPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    const row = await screen.findByRole("listitem", { name: /Two Hulks/ });
    expect(within(row).getByText(/pickup was missed/i)).toBeInTheDocument();
    await userEvent.click(within(row).getByRole("button", { name: /Buy line 1 of Two Hulks/ }));
    await waitFor(() => expect(f.mock.calls[1]?.[0]).toBe("/api/v1/planning/goals/g1/lines/1/replan"));
    expect(JSON.parse(String(f.mock.calls[1]?.[1]?.body))).toEqual({ version: 4, policy: "buy" });
    await waitFor(() => expect(screen.queryByText(/pickup was missed/i)).toBeNull());
  });

  it("lets a line that waits choose Wait again to clear a missed pickup", async () => {
    const f = script([
      { status: 200, body: planning([goal()]) },
      { status: 200, body: {} },
      { status: 200, body: planning([goal({ exceptions: [], version: 5 })]) },
    ]);
    render(<PlanningPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    const row = await screen.findByRole("listitem", { name: /Two Hulks/ });
    await userEvent.click(within(row).getByRole("button", { name: /Wait for line 1 of Two Hulks/ }));
    await waitFor(() => expect(f.mock.calls[1]?.[0]).toBe("/api/v1/planning/goals/g1/lines/1/replan"));
    expect(JSON.parse(String(f.mock.calls[1]?.[1]?.body))).toEqual({ version: 4, policy: "wait" });
  });

  it("turns a conflict into a reload message", async () => {
    script([{ status: 200, body: planning([goal()]) }, { status: 409 }, { status: 200, body: planning([goal({ version: 6 })]) }]);
    render(<PlanningPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    const row = await screen.findByRole("listitem", { name: /Two Hulks/ });
    await userEvent.click(within(row).getByRole("button", { name: /Buy line 1 of Two Hulks/ }));
    expect(await screen.findByText(/changed since you loaded it/i)).toBeInTheDocument();
  });

  it("shows a line that a child goal builds in words, with no Wait or Buy to change it, and links to the build planner", async () => {
    script([
      {
        status: 200,
        body: planning([
          goal({
            exceptions: [],
            lines: [{ line_no: 1, revision: 1, type_id: 5100, quantity: "2", policy: "build", received: "0", needed_now: "0", expected_locally: "0", still_to_buy: "0", to_build: "2", blocked: false }],
          }),
        ]),
      },
    ]);
    render(<PlanningPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    const row = await screen.findByRole("listitem", { name: /Two Hulks/ });
    expect(within(row).getByText(/to build 2/)).toBeInTheDocument();
    expect(within(row).getByText(/Policy: build, made by its own goal/)).toBeInTheDocument();
    expect(within(row).queryByRole("button", { name: /line 1 of Two Hulks/ })).toBeNull();
    expect(screen.getByRole("link", { name: "Open the build planner" })).toHaveAttribute("href", "/app/planning/build");
  });

  it("says so when there are no goals", async () => {
    script([{ status: 200, body: planning([]) }]);
    render(<PlanningPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} />);
    expect(await screen.findByText("No goals yet.")).toBeInTheDocument();
  });
});
