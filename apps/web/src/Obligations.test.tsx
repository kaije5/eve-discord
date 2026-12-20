import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ObligationsPanel } from "./Obligations";
import type { Me, Obligation, Obligations } from "./api";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [{ id: "1", name: "Main Pilot", primary: true }],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

const exchange = (over: Partial<Obligation> = {}): Obligation => ({
  id: "a".repeat(32),
  origin: "esi",
  kind: "item_exchange",
  role: "acceptor",
  phase: "in_progress",
  title: "tritanium swap",
  character_id: "1",
  contract_id: "42",
  start: { id: "60003760", label: "Jita IV - Moon 4" },
  end: null,
  isk_in: "0",
  isk_out: "123456789",
  collateral: "0",
  volume_micro_m3: null,
  deadline_at_unix_ms: "1766000000000",
  items_state: "known",
  items: [
    { type_id: 34, type_name: "Tritanium", quantity: 100, side: "receive", kind: "stack" },
    { type_id: 35, type_name: "Pyerite", quantity: 5, side: "give", kind: "stack" },
  ],
  appraisal: {
    lines: [
      { type_id: 34, type_name: "Tritanium", quantity: 100, side: "receive", basis: "bid", status: "partial", priced_quantity: 30, value: "12000", ladder_cut: false, observed_at_unix_ms: "1765000000000" },
      { type_id: 35, type_name: "Pyerite", quantity: 5, side: "give", basis: "ask", status: "not_collected", priced_quantity: 0, value: "0", ladder_cut: false, observed_at_unix_ms: null },
    ],
    receive_liquidation: "12000",
    give_replacement: "0",
    isk_in: "0",
    isk_out: "123456789",
    complete: false,
    net_estimate: null,
  },
  appraisal_note: null,
  stock: [{ type_id: 35, type_name: "Pyerite", needed: 5, available: 3 }],
  evidence_conflict: false,
  vanished: false,
  reconciliation: "not_required",
  version: 3,
  ...over,
});

const courier = (over: Partial<Obligation> = {}): Obligation =>
  exchange({
    id: "b".repeat(32),
    origin: "manual",
    kind: "courier",
    role: null,
    phase: "open",
    title: "hand-off",
    character_id: null,
    contract_id: null,
    isk_in: "100000050",
    isk_out: "0",
    collateral: "5000000000",
    volume_micro_m3: "5000500000",
    items_state: "sealed",
    items: [],
    appraisal: null,
    appraisal_note: "sealed",
    stock: [],
    version: 1,
    ...over,
  });

const overview = (over: Partial<Obligations> = {}): Obligations => ({
  obligations: [exchange(), courier()],
  sources: [{ character_id: "1", committed_at_unix_ms: "1765000000000", observed_at_unix_ms: "1765000000000", skipped_invalid: 2, skipped_other: 1 }],
  imports_enabled: true,
  reminders_enabled: true,
  committed_volume_micro_m3: "12500000000",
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

const panel = (onExpired = vi.fn()) => render(<ObligationsPanel me={me} onExpired={onExpired} />);

describe("ObligationsPanel", () => {
  it("renders nothing when the server has the module off", async () => {
    script([{ status: 404 }]);
    const { container } = panel();
    await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
    expect(container).toBeEmptyDOMElement();
  });

  it("says obligations are unavailable instead of showing an empty list", async () => {
    script([{ status: 500 }]);
    panel();
    expect(await screen.findByRole("alert")).toHaveTextContent(/contracts are unavailable/i);
  });

  it("treats a malformed answer as unavailable", async () => {
    script([{ status: 200, body: { obligations: [{ id: 1 }] } }]);
    panel();
    expect(await screen.findByRole("alert")).toHaveTextContent(/unavailable/i);
  });

  it("calls onExpired when the session is gone", async () => {
    script([{ status: 401 }]);
    const onExpired = vi.fn();
    panel(onExpired);
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });

  it("always says that nothing is transferred", async () => {
    script([{ status: 200, body: overview({ obligations: [] }) }]);
    panel();
    expect(await screen.findByText(/nothing is transferred for you/i)).toBeInTheDocument();
    expect(screen.getByText(/no obligations yet/i)).toBeInTheDocument();
  });

  it("shows exact ISK, the phase in words, the due date and the courier volume", async () => {
    script([{ status: 200, body: overview() }]);
    panel();
    const table = await screen.findByRole("table", { name: /obligations/i });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("tritanium swap");
    expect(rows[0]).toHaveTextContent("In progress");
    expect(rows[0]).toHaveTextContent("You pay 1,234,567.89 ISK");
    expect(rows[0]).toHaveTextContent("2025-12-17");
    expect(rows[1]).toHaveTextContent("You receive 1,000,000.50 ISK");
    expect(rows[1]).toHaveTextContent("Collateral 50,000,000.00 ISK");
    expect(rows[1]).toHaveTextContent("5,000.5 m³");
    expect(screen.getByText(/12,500 m³/)).toBeInTheDocument();
  });

  it("labels partial and uncollected prices and gives no estimate", async () => {
    script([{ status: 200, body: overview() }]);
    panel();
    const table = await screen.findByRole("table", { name: /obligations/i });
    const first = within(table).getAllByRole("row")[1];
    expect(first).toHaveTextContent(/priced 30 of 100/i);
    expect(first).toHaveTextContent(/market not collected yet/i);
    expect(first).toHaveTextContent(/no estimate/i);
    expect(first).toHaveTextContent(/3 of 5 Pyerite available/i);
  });

  it("shows a net estimate only when the server gives one, and calls it an estimate", async () => {
    const complete = exchange({
      appraisal: {
        lines: [],
        receive_liquidation: "40000",
        give_replacement: "9000",
        isk_in: "0",
        isk_out: "200000",
        complete: true,
        net_estimate: "-169000",
      },
    });
    script([{ status: 200, body: overview({ obligations: [complete] }) }]);
    panel();
    expect(await screen.findByRole("table", { name: /obligations/i })).toHaveTextContent(/estimate: −1,690\.00 ISK/i);
  });

  it("says why hidden and sealed contents are not valued", async () => {
    script([
      {
        status: 200,
        body: overview({
          obligations: [
            exchange({ items_state: "hidden", items: [], appraisal: null, appraisal_note: "hidden", stock: [] }),
            courier(),
          ],
        }),
      },
    ]);
    panel();
    expect(await screen.findByText(/eve does not show what this contract contains/i)).toBeInTheDocument();
    expect(screen.getByText(/sealed package/i)).toBeInTheDocument();
  });

  it("explains an expired contract, an evidence conflict and a contract ESI no longer lists", async () => {
    script([
      {
        status: 200,
        body: overview({
          obligations: [exchange({ phase: "expired", evidence_conflict: true, vanished: true, appraisal: null, appraisal_note: "not_open" })],
        }),
      },
    ]);
    panel();
    const table = await screen.findByRole("table", { name: /obligations/i });
    expect(table).toHaveTextContent("Expired");
    expect(table).toHaveTextContent(/acceptance records disagree/i);
    expect(table).toHaveTextContent(/no longer in eve’s list/i);
  });

  it("says when imports or reminders are off and keeps showing what was saved", async () => {
    script([{ status: 200, body: overview({ imports_enabled: false, reminders_enabled: false }) }]);
    panel();
    expect(await screen.findByText(/importing contracts is switched off/i)).toBeInTheDocument();
    expect(screen.getByText(/reminders are switched off/i)).toBeInTheDocument();
    expect(screen.getByRole("table", { name: /obligations/i })).toBeInTheDocument();
  });

  it("shows what the contract reader skipped, in words, with its age", async () => {
    script([{ status: 200, body: overview() }]);
    panel();
    expect(await screen.findByText(/main pilot: contracts read 2025-12-06/i)).toBeInTheDocument();
    expect(screen.getByText(/2 contracts skipped/i)).toBeInTheDocument();
    expect(screen.getByText(/1 not yours/i)).toBeInTheDocument();
  });

  it("walks a settled contract through the review wording", async () => {
    for (const [reconciliation, words] of [
      ["no_asset_data", /assets have not been read/i],
      ["awaiting_assets", /waiting for a newer asset read/i],
      ["acknowledged", /reviewed/i],
    ] as const) {
      script([{ status: 200, body: overview({ obligations: [exchange({ phase: "settled", reconciliation })] }) }]);
      const { unmount } = panel();
      const table = await screen.findByRole("table", { name: /obligations/i });
      expect(table).toHaveTextContent(words);
      expect(screen.queryByRole("button", { name: /mark reviewed/i })).toBeNull();
      unmount();
    }
  });

  it("acknowledges a settled contract at the version it showed, then reloads", async () => {
    const settled = exchange({ phase: "settled", reconciliation: "needs_review", version: 7 });
    const f = script([
      { status: 200, body: overview({ obligations: [settled] }) },
      { status: 204 },
      { status: 200, body: overview({ obligations: [{ ...settled, reconciliation: "acknowledged", version: 7 }] }) },
    ]);
    panel();
    await userEvent.click(await screen.findByRole("button", { name: /mark reviewed: tritanium swap/i }));
    const [url, init] = call(f, 1);
    expect(url).toBe(`/api/v1/obligations/${"a".repeat(32)}/acknowledge`);
    expect(init.method).toBe("POST");
    expect(new Headers(init.headers).get("X-CSRF-Token")).toBe(me.csrf_token);
    expect(JSON.parse(String(init.body))).toEqual({ version: 7 });
    await waitFor(() => expect(screen.queryByRole("button", { name: /mark reviewed/i })).toBeNull());
  });

  it("only manual entries can be changed", async () => {
    script([{ status: 200, body: overview() }]);
    panel();
    await screen.findByRole("table", { name: /obligations/i });
    expect(screen.getByRole("button", { name: /mark hand-off as done/i })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /mark tritanium swap as done/i })).toBeNull();
  });

  it("marks a manual entry done with its version, and removal asks first", async () => {
    const f = script([
      { status: 200, body: overview({ obligations: [courier()] }) },
      { status: 204 },
      { status: 200, body: overview({ obligations: [courier({ phase: "settled", version: 2 })] }) },
      { status: 204 },
      { status: 200, body: overview({ obligations: [] }) },
    ]);
    panel();
    await userEvent.click(await screen.findByRole("button", { name: /mark hand-off as done/i }));
    expect(call(f, 1)[1].method).toBe("PUT");
    expect(JSON.parse(String(call(f, 1)[1].body))).toEqual({ status: "done", version: 1 });
    await userEvent.click(await screen.findByRole("button", { name: /remove hand-off/i }));
    expect(f).toHaveBeenCalledTimes(3);
    await userEvent.click(screen.getByRole("button", { name: /yes, remove/i }));
    const [url, init] = call(f, 3);
    expect(url).toBe(`/api/v1/obligations/${"b".repeat(32)}?version=2`);
    expect(init.method).toBe("DELETE");
  });

  it("reloads and explains a conflict", async () => {
    script([
      { status: 200, body: overview({ obligations: [courier()] }) },
      { status: 409 },
      { status: 200, body: overview({ obligations: [courier({ version: 2 })] }) },
    ]);
    panel();
    await userEvent.click(await screen.findByRole("button", { name: /mark hand-off as done/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/changed/i);
  });

  it("checks a new courier in the browser before sending anything", async () => {
    const f = script([{ status: 200, body: overview({ obligations: [] }) }]);
    panel();
    const form = await screen.findByRole("form", { name: /add a manual obligation/i });
    await userEvent.click(within(form).getByRole("button", { name: /add obligation/i }));
    expect(within(form).getByRole("alert")).toHaveTextContent(/title/i);
    await userEvent.type(within(form).getByLabelText(/title/i), "hand-off");
    await userEvent.click(within(form).getByRole("button", { name: /add obligation/i }));
    expect(within(form).getByRole("alert")).toHaveTextContent(/volume/i);
    await userEvent.type(within(form).getByLabelText(/volume/i), "5000.5");
    await userEvent.type(within(form).getByLabelText(/isk you receive/i), "12.345");
    await userEvent.click(within(form).getByRole("button", { name: /add obligation/i }));
    expect(within(form).getByRole("alert")).toHaveTextContent(/isk/i);
    expect(f).toHaveBeenCalledTimes(1);
  });

  it("sends a valid courier with the token and shows the server's refusal in words", async () => {
    const f = script([
      { status: 200, body: overview({ obligations: [] }) },
      { status: 400, body: { error: "rejected", message: "The deadline must be in the future." } },
    ]);
    panel();
    const form = await screen.findByRole("form", { name: /add a manual obligation/i });
    await userEvent.type(within(form).getByLabelText(/title/i), "hand-off");
    await userEvent.type(within(form).getByLabelText(/volume/i), "5000.5");
    await userEvent.type(within(form).getByLabelText(/place id \(from\)/i), "60003760");
    await userEvent.type(within(form).getByLabelText(/isk you receive/i), "1000000.50");
    await userEvent.click(within(form).getByRole("button", { name: /add obligation/i }));
    const [url, init] = call(f, 1);
    expect(url).toBe("/api/v1/obligations/manual");
    expect(new Headers(init.headers).get("X-CSRF-Token")).toBe(me.csrf_token);
    expect(JSON.parse(String(init.body))).toEqual({
      kind: "courier",
      title: "hand-off",
      start_location_id: "60003760",
      end_location_id: null,
      isk_in: "1000000.50",
      isk_out: "0",
      collateral: "0",
      volume_m3: "5000.5",
      expires_at_unix_ms: null,
      items: [],
    });
    expect(await screen.findByText("The deadline must be in the future.")).toBeInTheDocument();
  });

  it("builds an item exchange with given and received items", async () => {
    const f = script([
      { status: 200, body: overview({ obligations: [] }) },
      { status: 200, body: courier() },
      { status: 200, body: overview({ obligations: [] }) },
    ]);
    panel();
    const form = await screen.findByRole("form", { name: /add a manual obligation/i });
    await userEvent.selectOptions(within(form).getByLabelText(/kind/i), "item_exchange");
    expect(within(form).queryByLabelText(/volume/i)).toBeNull();
    await userEvent.type(within(form).getByLabelText(/title/i), "swap");
    await userEvent.type(within(form).getByLabelText(/place id \(from\)/i), "60003760");
    await userEvent.type(within(form).getByLabelText(/item type id 1/i), "34");
    await userEvent.type(within(form).getByLabelText(/quantity 1/i), "100");
    await userEvent.selectOptions(within(form).getByLabelText(/direction 1/i), "receive");
    await userEvent.click(within(form).getByRole("button", { name: /add obligation/i }));
    const body = JSON.parse(String(call(f, 1)[1].body));
    expect(body.kind).toBe("item_exchange");
    expect(body.volume_m3).toBeNull();
    expect(body.items).toEqual([{ type_id: 34, quantity: 100, give: false }]);
  });

  it("filters contracts by start and end places while keeping Contract title sorting unchanged", async () => {
    const first = exchange({
      id: "a".repeat(32),
      title: "Zeta haul",
      start: { id: "60003760", label: "Jita IV - Moon 4" },
      end: { id: "60008494", label: "Amarr VIII" },
    });
    const second = courier({
      id: "b".repeat(32),
      title: "Alpha run",
      start: { id: "60011866", label: "Dodixie IX" },
      end: { id: "60004588", label: null },
    });
    script([{ status: 200, body: overview({ obligations: [first, second] }) }]);
    render(<ObligationsPanel me={me} onExpired={vi.fn()} asPage />);

    const table = await screen.findByRole("table", { name: /obligations/i });
    const contractHeader = within(table).getByRole("columnheader", { name: "Contract" });
    await userEvent.click(within(contractHeader).getByRole("button", { name: "Contract" }));
    let rows = within(table).getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("Alpha run");
    expect(rows[1]).toHaveTextContent("Zeta haul");

    const search = screen.getByPlaceholderText(/filter contracts, places, or states/i);
    await userEvent.type(search, "Amarr VIII");
    rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("Zeta haul");

    await userEvent.clear(search);
    await userEvent.type(search, "Dodixie");
    rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("Alpha run");

    await userEvent.clear(search);
    await userEvent.type(search, "60004588");
    rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(1);
    expect(rows[0]).toHaveTextContent("Alpha run");
  });
});
