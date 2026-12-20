import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { StockPanel } from "./Stock";
import type { Me, Stock, StockLine } from "./api";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [{ id: "1", name: "Main Pilot", primary: true }],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

const line = (over: Partial<StockLine> = {}): StockLine => ({
  source: "character",
  character_id: "1",
  location_id: "60003760",
  location_class: "station",
  location_label: "Jita IV - Moon 4",
  has_alias: false,
  type_id: 34,
  type_name: "Tritanium",
  eligible: 1500,
  assembled: 0,
  fitted: 0,
  hold: 0,
  non_transferable: 0,
  unresolved: 0,
  reserved: 0,
  available: 1500,
  deficit: 0,
  floor: 0,
  eligible_change: null,
  eligible_volume_micro_m3: null,
  ...over,
});

const stock = (over: Partial<Stock> = {}): Stock => ({
  lines: [line()],
  snapshots: [
    { character_id: "1", committed_at_unix_ms: "1765000000000", observed_at_unix_ms: "1765000000000", skipped_invalid: 0 },
  ],
  manual: [],
  floors: [],
  reservations_enabled: true,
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

/** The url and init of the nth request. */
const call = (f: ReturnType<typeof script>, n: number): [string, RequestInit] => {
  const [url, init] = f.mock.calls[n] ?? ["", {}];
  return [url, init ?? {}];
};

const panel = (onExpired = vi.fn()) => render(<StockPanel me={me} onExpired={onExpired} />);

describe("StockPanel", () => {
  it("renders nothing when the server has inventory off", async () => {
    script([{ status: 404 }]);
    const { container } = panel();
    await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
    expect(container).toBeEmptyDOMElement();
  });

  it("says stock is unavailable instead of showing zeros", async () => {
    script([{ status: 500 }]);
    panel();
    expect(await screen.findByRole("alert")).toHaveTextContent(/stock is unavailable/i);
  });

  it("calls onExpired when the session is gone", async () => {
    script([{ status: 401 }]);
    const onExpired = vi.fn();
    panel(onExpired);
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });

  it("explains an empty workspace", async () => {
    script([{ status: 200, body: stock({ lines: [], snapshots: [] }) }]);
    panel();
    expect(await screen.findByText(/no stock yet/i)).toBeInTheDocument();
    expect(screen.getByText(/assets have not been read yet/i)).toBeInTheDocument();
  });

  it("shows names, figures, change, shortfall and unresolved stock in words", async () => {
    script([
      {
        status: 200,
        body: stock({
          lines: [
            line({ eligible_change: -300, reserved: 2000, deficit: 500, available: 0 }),
            line({
              location_id: "1030000000001",
              location_class: "missing",
              location_label: null,
              type_id: 35,
              type_name: null,
              unresolved: 40,
              hold: 10,
              eligible: 0,
              available: 0,
            }),
          ],
          snapshots: [
            { character_id: "1", committed_at_unix_ms: "1765000000000", observed_at_unix_ms: "1765000000000", skipped_invalid: 3 },
          ],
        }),
      },
    ]);
    panel();
    const table = await screen.findByRole("table", { name: /stock by place and item/i });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("Tritanium");
    expect(rows[0]).toHaveTextContent("Jita IV - Moon 4");
    expect(rows[0]).toHaveTextContent("1,500");
    expect(rows[0]).toHaveTextContent("−300");
    expect(rows[0]).toHaveTextContent("Short by 500");
    expect(rows[1]).toHaveTextContent("Type 35");
    expect(rows[1]).toHaveTextContent("Unknown place 1030000000001");
    expect(rows[1]).toHaveTextContent("40 unresolved");
    expect(screen.getByText(/3 rows skipped/i)).toBeInTheDocument();
    expect(screen.getByText(/main pilot: assets read 2025-12-06/i)).toBeInTheDocument();
  });

  it("avoids duplicate unresolved badges, stray zeros, and labels solar systems", async () => {
    script([
      {
        status: 200,
        body: stock({
          lines: [
            line({
              location_id: "1030000000001",
              location_class: "missing",
              location_label: "Capy",
              has_alias: true,
              eligible: 0,
              available: 0,
              unresolved: 64,
            }),
            line({
              location_id: "31001743",
              location_class: "solar_system",
              location_label: null,
              type_id: 32880,
              type_name: "Venture",
              eligible: 0,
              available: 0,
              non_transferable: 1,
            }),
          ],
        }),
      },
    ]);
    panel();
    const table = await screen.findByRole("table", { name: /stock by place and item/i });
    const rows = within(table).getAllByRole("row").slice(1);
    const [capyRow, spaceRow] = rows;
    if (!capyRow || !spaceRow) throw new Error("expected two stock rows");
    const capyCells = within(capyRow).getAllByRole("cell");
    expect(capyCells[2]).toHaveTextContent(/^Capy$/);
    expect(capyCells[6]).toHaveTextContent(/^64 unresolved$/);
    const spaceCells = within(spaceRow).getAllByRole("cell");
    expect(spaceCells[2]).toHaveTextContent(/^System 31001743$/);
    expect(spaceCells[6]).toHaveTextContent(/^1$/);
  });

  it("says whose stock each row is, so equal item and place rows can be told apart", async () => {
    const two: Me = { ...me, characters: [...me.characters, { id: "2", name: "Alt Pilot", primary: false }] };
    script([
      {
        status: 200,
        body: stock({
          lines: [line({ character_id: "1" }), line({ character_id: "2", eligible: 5, available: 5 }), line({ source: "manual", character_id: null })],
        }),
      },
    ]);
    render(<StockPanel me={two} onExpired={vi.fn()} />);
    const table = await screen.findByRole("table", { name: /stock by place and item/i });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(within(table).getByRole("columnheader", { name: "Whose" })).toBeInTheDocument();
    expect(rows[0]).toHaveTextContent("Main Pilot");
    expect(rows[1]).toHaveTextContent("Alt Pilot");
    expect(rows[2]).toHaveTextContent("Manual");
  });

  it("keeps existing holds and shortfalls visible when new reservations are switched off", async () => {
    script([
      {
        status: 200,
        body: stock({ reservations_enabled: false, lines: [line({ reserved: 40, deficit: 10, available: 0 })] }),
      },
    ]);
    panel();
    const table = await screen.findByRole("table", { name: /stock by place and item/i });
    expect(within(table).getByRole("columnheader", { name: "Reserved" })).toBeInTheDocument();
    expect(within(table).getAllByRole("row")[1]).toHaveTextContent("Short by 10");
  });

  it("hides the reserved column when reservations are off", async () => {
    script([{ status: 200, body: stock({ reservations_enabled: false }) }]);
    panel();
    const table = await screen.findByRole("table", { name: /stock by place and item/i });
    expect(within(table).queryByRole("columnheader", { name: "Reserved" })).toBeNull();
  });

  it("refuses bad manual input without sending anything", async () => {
    const f = script([{ status: 200, body: stock() }]);
    panel();
    await screen.findByRole("table", { name: /stock by place/i });
    const user = userEvent.setup();
    await user.type(screen.getByLabelText("Place id"), "60003760");
    await user.type(screen.getByLabelText("Item type id"), "34");
    await user.type(screen.getByLabelText("Quantity"), "1.5");
    await user.click(screen.getByRole("button", { name: /add manual stock/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/whole number/i);
    expect(f).toHaveBeenCalledTimes(1);
  });

  it("adds manual stock with the anti-forgery token, then shows the refreshed list", async () => {
    const f = script([
      { status: 200, body: stock() },
      { status: 200, body: { id: "a".repeat(32) } },
      { status: 200, body: stock({ lines: [line({ source: "manual", character_id: null, eligible: 7, available: 7 })] }) },
    ]);
    panel();
    await screen.findByRole("table", { name: /stock by place/i });
    const user = userEvent.setup();
    await user.type(screen.getByLabelText("Place id"), "60003760");
    await user.type(screen.getByLabelText("Item type id"), "34");
    await user.type(screen.getByLabelText("Quantity"), "7");
    await user.click(screen.getByRole("button", { name: /add manual stock/i }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(3));
    const [url, init] = call(f, 1);
    expect(url).toBe("/api/v1/stock/manual");
    expect(init.method).toBe("POST");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
    expect(JSON.parse(String(init.body))).toEqual({ location_id: "60003760", type_id: 34, quantity: 7 });
    expect(await screen.findByText("Manual")).toBeInTheDocument();
  });

  it("shows the server's sentence when it rejects an entry", async () => {
    script([
      { status: 200, body: stock() },
      { status: 400, body: { error: "rejected", message: "choose an item from the list" } },
    ]);
    panel();
    await screen.findByRole("table", { name: /stock by place/i });
    const user = userEvent.setup();
    await user.type(screen.getByLabelText("Place id"), "60003760");
    await user.type(screen.getByLabelText("Item type id"), "999999");
    await user.type(screen.getByLabelText("Quantity"), "7");
    await user.click(screen.getByRole("button", { name: /add manual stock/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent("choose an item from the list");
  });

  it("reloads and explains a stale manual entry", async () => {
    const entry = {
      id: "b".repeat(32),
      location_id: "60003760",
      location_label: "Jita IV - Moon 4",
      type_id: 34,
      type_name: "Tritanium",
      quantity: 5,
      author: "Main Pilot",
      updated_at_unix_ms: "1765000000000",
      version: 1,
    };
    const f = script([
      { status: 200, body: stock({ manual: [entry] }) },
      { status: 409, body: { error: "conflict" } },
      { status: 200, body: stock({ manual: [{ ...entry, quantity: 9, version: 2 }] }) },
    ]);
    panel();
    const field = await screen.findByLabelText("Quantity of Tritanium");
    const user = userEvent.setup();
    await user.clear(field);
    await user.type(field, "6");
    await user.click(screen.getByRole("button", { name: /save quantity/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/changed or already exists/i);
    expect(JSON.parse(String(call(f, 1)[1].body))).toEqual({ quantity: 6, version: 1 });
    await waitFor(() => expect(screen.getByLabelText("Quantity of Tritanium")).toHaveValue("9"));
  });

  it("asks before removing a manual entry", async () => {
    const entry = {
      id: "b".repeat(32),
      location_id: "60003760",
      location_label: null,
      type_id: 34,
      type_name: "Tritanium",
      quantity: 5,
      author: "Main Pilot",
      updated_at_unix_ms: "1765000000000",
      version: 3,
    };
    const f = script([
      { status: 200, body: stock({ manual: [entry] }) },
      { status: 204 },
      { status: 200, body: stock() },
    ]);
    panel();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: /remove manual entry for tritanium/i }));
    expect(f).toHaveBeenCalledTimes(1);
    await user.click(screen.getByRole("button", { name: /yes, remove/i }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(3));
    expect(call(f, 1)[0]).toBe(`/api/v1/stock/manual/${"b".repeat(32)}?version=3`);
    expect(call(f, 1)[1].method).toBe("DELETE");
  });

  it("names a structure privately", async () => {
    const f = script([
      {
        status: 200,
        body: stock({
          lines: [line({ location_id: "1030000000001", location_class: "other", location_label: null })],
        }),
      },
      { status: 204 },
      { status: 200, body: stock() },
    ]);
    panel();
    const user = userEvent.setup();
    const field = await screen.findByLabelText("Name for place 1030000000001");
    await user.type(field, "Home keepstar");
    await user.click(screen.getByRole("button", { name: /save name/i }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(3));
    expect(call(f, 1)[0]).toBe("/api/v1/stock/aliases/1030000000001");
    expect(JSON.parse(String(call(f, 1)[1].body))).toEqual({ alias: "Home keepstar" });
  });

  it("sets a floor", async () => {
    const f = script([
      { status: 200, body: stock() },
      { status: 204 },
      { status: 200, body: stock({ floors: [{ type_id: 34, type_name: "Tritanium", quantity: 100 }] }) },
    ]);
    panel();
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText("Floor item type id"), "34");
    await user.type(screen.getByLabelText("Floor quantity"), "100");
    await user.click(screen.getByRole("button", { name: /set floor/i }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(3));
    expect(call(f, 1)[0]).toBe("/api/v1/stock/floors/34");
    expect((await screen.findByRole("button", { name: /remove floor for tritanium/i })).closest("li")).toHaveTextContent("Tritanium: 100");
  });

  it("returns to sign-in when a change finds the session gone", async () => {
    script([{ status: 200, body: stock() }, { status: 401 }]);
    const onExpired = vi.fn();
    panel(onExpired);
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText("Floor item type id"), "34");
    await user.type(screen.getByLabelText("Floor quantity"), "1");
    await user.click(screen.getByRole("button", { name: /set floor/i }));
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });
});
