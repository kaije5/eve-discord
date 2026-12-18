import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TripsPanel } from "./Trips";
import type { Me, Trip, TripLine, TripSummary } from "./api";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [{ id: "1", name: "Main Pilot", primary: true }],
  discord_connected: true,
  csrf_token: "c".repeat(64),
};

const ID = "a".repeat(32);
const HOLD = "b".repeat(32);

const summary = (over: Partial<TripSummary> = {}): TripSummary => ({
  id: ID,
  name: "Jita run",
  version: 4,
  phase: "allocated",
  custody_open: false,
  updated_at_unix_ms: "1765000000000",
  to_collect: 50,
  in_custody: 0,
  ...over,
});

const line = (over: Partial<TripLine> = {}): TripLine => ({
  id: "c".repeat(32),
  leg: "outbound",
  type_id: 34,
  type_name: "Tritanium",
  quantity: 50,
  hold_id: HOLD,
  loaded_volume_micro_m3: "500000",
  source: { kind: "manual", character_id: null, location_id: "60003760" },
  requirement_ref: "manual",
  value_limit_hundredths: null,
  allocated: true,
  collected: 0,
  delivered: 0,
  returned: 0,
  lost: 0,
  in_custody: 0,
  ...over,
});

const trip = (over: Partial<Trip> = {}): Trip => ({
  id: ID,
  name: "Jita run",
  version: 4,
  phase: "allocated",
  custody_open: false,
  origin: "Jita",
  destination: "Home",
  outbound: { gate_jumps: 8, wormhole_crossings: 0 },
  inbound: { gate_jumps: 8, wormhole_crossings: 0 },
  exit: null,
  holds: [
    {
      id: HOLD,
      name: "Cargo",
      capacity_micro_m3: "100000000",
      accepted: null,
      used_outbound_micro_m3: "500000",
      used_return_micro_m3: "300000",
    },
  ],
  lines: [
    line(),
    line({
      id: "d".repeat(32),
      leg: "return",
      quantity: 30,
      source: null,
      requirement_ref: "build A",
      allocated: false,
    }),
    line({
      id: "e".repeat(32),
      leg: "return",
      quantity: 20,
      source: null,
      requirement_ref: "build B",
      allocated: false,
    }),
  ],
  history: [],
  dispatch_enabled: true,
  ...over,
});

type Reply = { status: number; body?: unknown };
function script(replies: Reply[]) {
  const f = vi.fn(async (_url: string, _init?: RequestInit) => {
    const next = replies.shift();
    if (!next) throw new Error("unexpected request");
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), { status: next.status });
  });
  vi.stubGlobal("fetch", f);
  return f;
}
afterEach(() => vi.unstubAllGlobals());

const call = (f: ReturnType<typeof script>, n: number): [string, RequestInit] => {
  const [url, init] = f.mock.calls[n] ?? ["", {}];
  return [url, init ?? {}];
};

const panel = (onExpired = vi.fn()) => render(<TripsPanel me={me} onExpired={onExpired} />);

/** A list answer, then the detail of the first trip after the user opens it. */
async function open(t: Trip) {
  const f = script([
    { status: 200, body: { trips: [summary()] } },
    { status: 200, body: t },
  ]);
  panel();
  await userEvent.click(await screen.findByRole("button", { name: /Jita run/ }));
  await screen.findByRole("heading", { name: "Jita run" });
  return f;
}

describe("TripsPanel", () => {
  it("renders nothing when the server has logistics off", async () => {
    script([{ status: 404 }]);
    const { container } = panel();
    await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
    expect(container).toBeEmptyDOMElement();
  });

  it("says trips are unavailable instead of showing an empty list", async () => {
    script([{ status: 500 }]);
    panel();
    expect(await screen.findByRole("alert")).toHaveTextContent(/trips are unavailable/i);
  });

  it("calls onExpired when the session is gone", async () => {
    script([{ status: 401 }]);
    const onExpired = vi.fn();
    panel(onExpired);
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });

  it("explains an empty list and offers a new trip form", async () => {
    script([{ status: 200, body: { trips: [] } }]);
    panel();
    expect(await screen.findByText(/no trips yet/i)).toBeInTheDocument();
    expect(screen.getByRole("form", { name: "New trip" })).toBeInTheDocument();
  });

  it("creates a trip with the anti-forgery token and opens it", async () => {
    const f = script([
      { status: 200, body: { trips: [] } },
      { status: 200, body: trip({ phase: "draft", lines: [], holds: [] }) },
    ]);
    panel();
    const form = await screen.findByRole("form", { name: "New trip" });
    await userEvent.type(within(form).getByLabelText("Name"), "Jita run");
    await userEvent.type(within(form).getByLabelText("From"), "Jita");
    await userEvent.type(within(form).getByLabelText("To"), "Home");
    await userEvent.click(within(form).getByRole("button", { name: "Create trip" }));
    expect(await screen.findByRole("heading", { name: "Jita run" })).toBeInTheDocument();
    const [url, init] = call(f, 1);
    expect(url).toBe("/api/v1/trips");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
    expect(JSON.parse(String(init.body))).toEqual({ name: "Jita run", origin: "Jita", destination: "Home" });
  });

  it("shows the outbound manifest and a return shopping list grouped by item", async () => {
    await open(trip());
    const manifest = screen.getByRole("table", { name: "Outbound manifest" });
    expect(within(manifest).getByText("Tritanium")).toBeInTheDocument();
    const shopping = screen.getByRole("region", { name: "Return shopping list" });
    // 30 for build A and 20 for build B: one row, 50 in total, with where each part comes from.
    expect(within(shopping).getByText(/build A: 30/)).toBeInTheDocument();
    expect(within(shopping).getByText(/build B: 20/)).toBeInTheDocument();
    expect(within(shopping).getByRole("textbox", { name: "Copyable list" })).toHaveValue("Tritanium 50");
  });

  it("confirms a collection as a total with the total seen, then shows the new state", async () => {
    const f = await open(trip());
    const after = trip({
      phase: "in_transit",
      custody_open: true,
      lines: trip().lines.map((l) => (l.leg === "outbound" ? { ...l, collected: 50, in_custody: 50 } : l)),
    });
    f.mockImplementationOnce(async () => new Response(JSON.stringify(after), { status: 200 }));
    await userEvent.click(screen.getByRole("button", { name: "Collect all of Tritanium" }));
    await waitFor(() => expect(f.mock.calls.length).toBeGreaterThanOrEqual(3));
    const [url, init] = call(f, 2);
    expect(url).toBe(`/api/v1/trip-lines/${"c".repeat(32)}/collect`);
    expect(JSON.parse(String(init.body))).toEqual({ expected: 0, target: 50 });
    expect(await screen.findByText(/in transit/i)).toBeInTheDocument();
  });

  it("reloads and says so when the step already changed elsewhere", async () => {
    const f = await open(trip());
    f.mockImplementationOnce(async () => new Response(JSON.stringify({ error: "conflict" }), { status: 409 }));
    f.mockImplementationOnce(async () => new Response(JSON.stringify(trip({ version: 5 })), { status: 200 }));
    await userEvent.click(screen.getByRole("button", { name: "Collect all of Tritanium" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/changed since/i);
    expect(call(f, 3)[0]).toBe(`/api/v1/trips/${ID}`);
  });

  it("reports how many units fit when a line does not", async () => {
    const f = await open(trip({ phase: "draft", lines: [] }));
    f.mockImplementationOnce(
      async () => new Response(JSON.stringify({ error: "does_not_fit", fits: 12 }), { status: 422 }),
    );
    const form = screen.getByRole("form", { name: "Add outbound line" });
    await userEvent.type(within(form).getByLabelText("Item type id"), "34");
    await userEvent.type(within(form).getByLabelText("Quantity"), "50");
    await userEvent.type(within(form).getByLabelText("Place id"), "60003760");
    await userEvent.click(within(form).getByRole("button", { name: "Add outbound line" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/only 12 fit/i);
  });

  it("flags a stale exit report and keeps the date visible", async () => {
    await open(
      trip({
        exit: { label: "J123456", kind: "wormhole", reported_at_unix_ms: "1765000000000", state: "stale" },
      }),
    );
    expect(screen.getByText(/J123456/)).toBeInTheDocument();
    expect(screen.getByText("Stale")).toBeInTheDocument();
    expect(screen.getByText(/exit report is stale/i)).toBeInTheDocument();
  });

  it("says dispatch is paused and hides the controls that need it", async () => {
    await open(trip({ dispatch_enabled: false }));
    expect(screen.getByText(/dispatch is paused/i)).toBeInTheDocument();
    expect(screen.queryByRole("form", { name: "Add outbound line" })).toBeNull();
    // Goods already moved can still be confirmed.
    expect(screen.getByRole("button", { name: "Collect all of Tritanium" })).toBeEnabled();
  });

  it("lists custody history with the channel that recorded each step", async () => {
    await open(
      trip({
        history: [
          { at_unix_ms: "1765000000000", kind: "collected", type_id: 34, quantity: 50, total_after: 50, channel: "discord" },
        ],
      }),
    );
    const history = screen.getByRole("table", { name: "Custody history" });
    expect(within(history).getByText("Discord")).toBeInTheDocument();
    expect(within(history).getByText("Collected")).toBeInTheDocument();
  });

  it("does not offer a collect button once the line is fully collected", async () => {
    await open(
      trip({
        lines: [line({ collected: 50, in_custody: 50 })],
        phase: "in_transit",
        custody_open: true,
      }),
    );
    expect(screen.queryByRole("button", { name: "Collect all of Tritanium" })).toBeNull();
    expect(screen.getByRole("button", { name: "Deliver Tritanium" })).toBeInTheDocument();
  });
});

it("sends the selected character stock group without rounding the place ID", async () => {
  const f = await open(trip({ phase: "draft", lines: [] }));
  f.mockImplementationOnce(async () => new Response(JSON.stringify(trip()), { status: 200 }));
  const form = within(screen.getByRole("form", { name: "Add outbound line" }));
  await userEvent.selectOptions(form.getByLabelText("Stock source"), "character");
  await userEvent.selectOptions(form.getByLabelText("Character"), "1");
  await userEvent.type(form.getByLabelText("Item type id"), "34");
  await userEvent.type(form.getByLabelText("Quantity"), "20");
  await userEvent.type(form.getByLabelText("Place id"), "9007199254740993");
  await userEvent.click(form.getByRole("button", { name: "Add outbound line" }));
  expect(JSON.parse(String(call(f, 2)[1].body)).source).toEqual({
    kind: "character", character_id: "1", location_id: "9007199254740993",
  });
});

it("offers removal for an uncollected return line", async () => {
  const f = await open(trip());
  f.mockImplementationOnce(async () => new Response(JSON.stringify(trip()), { status: 200 }));
  const shopping = within(screen.getByRole("region", { name: "Return shopping list" }));
  await userEvent.click(shopping.getAllByRole("button", { name: "Remove Tritanium line" })[0]!);
  expect(call(f, 2)[0]).toContain("d".repeat(32));
});

it("offers delivery and custody resolution but no collection after cancellation", async () => {
  const partiallyBought = { ...trip().lines[1]!, collected: 5, in_custody: 5 };
  await open(trip({ phase: "cancelled", custody_open: true, lines: [partiallyBought] }));
  const shopping = within(screen.getByRole("region", { name: "Return shopping list" }));
  expect(shopping.queryByRole("button", { name: /record bought/i })).toBeNull();
  expect(shopping.getByRole("button", { name: "Deliver Tritanium" })).toBeEnabled();
  expect(shopping.getByRole("button", { name: "Mark Tritanium returned" })).toBeEnabled();
});
