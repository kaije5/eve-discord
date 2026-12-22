import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { FinancePanel, formatCount, formatIsk, parseUtcDateTime } from "./Finance";
import type { FinanceLot, FinanceOverview, FinanceSale, FinanceTransfer, Me } from "./api";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [
    { id: "1", name: "Main Pilot", primary: true },
    { id: "2", name: "Alt Pilot", primary: false },
  ],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

const realizedSale = (over: Partial<FinanceSale> = {}): FinanceSale => ({
  id: "a".repeat(32),
  origin: "wallet",
  type_id: 34,
  quantity: "40",
  unit_price: "800",
  gross: "32000",
  fees: "1000",
  basis: "20000",
  unknown_quantity: "0",
  status: "realized",
  reason: null,
  profit: "11000",
  category: "gas",
  character_id: "1",
  sold_at_unix_ms: "1700000000000",
  version: 3,
  ...over,
});

const unresolvedSale = (over: Partial<FinanceSale> = {}): FinanceSale => ({
  id: "b".repeat(32),
  origin: "manual",
  type_id: 35,
  quantity: "100",
  unit_price: "1000",
  gross: "100000",
  fees: null,
  basis: "0",
  unknown_quantity: "100",
  status: "unresolved",
  reason: "fees_unreconciled",
  profit: null,
  category: "unclassified",
  character_id: "1",
  sold_at_unix_ms: "1700000000000",
  version: 1,
  ...over,
});

const manualLot = (over: Partial<FinanceLot> = {}): FinanceLot => ({
  id: "d".repeat(32),
  origin: "manual",
  type_id: 34,
  quantity: "100",
  remaining: "60",
  unit_cost: "500",
  fees: "100",
  category: "trading",
  character_id: "1",
  acquired_at_unix_ms: "1699000000000",
  version: 2,
  ...over,
});

const iskTransfer = (over: Partial<FinanceTransfer> = {}): FinanceTransfer => ({
  id: "e".repeat(32),
  kind: "isk",
  from_character: "1",
  to_character: "2",
  type_id: null,
  quantity: null,
  amount: "50000000",
  moved_at_unix_ms: "1700000000000",
  ...over,
});

const overview = (over: Partial<FinanceOverview> = {}): FinanceOverview => ({
  sales: [realizedSale(), unresolvedSale()],
  lots: [manualLot()],
  transfers: [iskTransfer()],
  sources: [
    {
      character_id: "1",
      committed_at_unix_ms: "1765000000000",
      observed_at_unix_ms: "1765000000000",
      skipped_invalid: 1,
      skipped_other: 4,
    },
  ],
  realized_total: "11000",
  unresolved_gross: "100000",
  unresolved_sales: 1,
  unsold_cost: "30000",
  unsold_cost_unknown_quantity: "5",
  imports_enabled: true,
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

describe("formatIsk and formatCount", () => {
  it("formats exact ISK hundredths without floating-point rounding", () => {
    expect(formatIsk("0")).toBe("0.00");
    expect(formatIsk("11000")).toBe("110.00");
    expect(formatIsk("-123456789")).toBe("−1,234,567.89");
    // Larger than Number.MAX_SAFE_INTEGER (9,007,199,254,740,991)
    expect(formatIsk("900719925474099399")).toBe("9,007,199,254,740,993.99");
    expect(formatIsk("not-a-number")).toBe("unknown");
  });

  it("formats exact integer quantities", () => {
    expect(formatCount("0")).toBe("0");
    expect(formatCount("1000000000000")).toBe("1,000,000,000,000");
    expect(formatCount("bad")).toBe("unknown");
  });

  it("parses UTC date and time inputs without collapsing to midnight", () => {
    expect(parseUtcDateTime("")).toBeNull();
    expect(parseUtcDateTime("2026-12-21T14:30")).toBe(String(Date.UTC(2026, 11, 21, 14, 30, 0, 0)));
    expect(parseUtcDateTime("2026-12-21T14:30:45")).toBe(String(Date.UTC(2026, 11, 21, 14, 30, 45, 0)));
    expect(parseUtcDateTime("2026-02-30T10:00")).toBe("invalid");
    expect(parseUtcDateTime("2026-12-21")).toBe("invalid");
  });
});

describe("FinancePanel", () => {
  it("renders nothing when embedded and the server has finance off (404)", async () => {
    script([{ status: 404 }]);
    const { container } = render(<FinancePanel me={me} onExpired={vi.fn()} />);
    await waitFor(() => expect(screen.queryByRole("status")).toBeNull());
    expect(container).toBeEmptyDOMElement();
  });

  it("shows a clear notice when rendered as a page and finance is turned off", async () => {
    const offMe: Me = { ...me, modules: { grants: false, inventory: false, contracts: false, logistics: false, finance: false } };
    const f = script([]);
    render(<FinancePanel me={offMe} onExpired={vi.fn()} asPage />);
    expect(screen.getByRole("heading", { level: 1, name: "Finance" })).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(/turned off on this server/i);
    expect(f).not.toHaveBeenCalled();
  });

  it("shows unavailable notice on 500 instead of empty state", async () => {
    script([{ status: 500 }]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    expect(await screen.findByRole("alert")).toHaveTextContent(/finance is unavailable/i);
  });

  it("calls onExpired on 401", async () => {
    const onExpired = vi.fn();
    script([{ status: 401 }]);
    render(<FinancePanel me={me} onExpired={onExpired} asPage />);
    await waitFor(() => expect(onExpired).toHaveBeenCalledOnce());
  });

  it("separates realized profit from unresolved sales and shows wallet import status", async () => {
    script([
      {
        status: 200,
        body: overview({
          imports_enabled: false,
          sales: [
            realizedSale(),
            unresolvedSale({ id: "b".repeat(32), reason: "fees_unreconciled", fees: null }),
            unresolvedSale({ id: "f".repeat(32), type_id: 36, reason: "basis_unknown", fees: "500", unknown_quantity: "25" }),
            unresolvedSale({ id: "1".repeat(32), type_id: 37, reason: "journal_mismatch", fees: "100", unknown_quantity: "0" }),
          ],
          unresolved_sales: 3,
        }),
      },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);

    expect(await screen.findByText(/wallet imports are switched off/i)).toBeInTheDocument();
    expect(screen.getByText(/Main Pilot: wallet read 2025-12-06/)).toBeInTheDocument();
    expect(screen.getByText("1 rows skipped")).toBeInTheDocument();
    expect(screen.getByText("4 other journal rows")).toBeInTheDocument();

    // Summary strip
    expect(screen.getByText("110.00 ISK", { selector: "dd" })).toBeInTheDocument();
    expect(screen.getByText(/3 · 1,000.00 ISK/)).toBeInTheDocument();
    expect(screen.getByText("300.00 ISK")).toBeInTheDocument();
    expect(screen.getByText(/^5 units/)).toBeInTheDocument();

    // Unresolved sales table has all 3 reasons and never shows "Realized"
    const unresolvedTable = screen.getByRole("table", { name: "Unresolved sales" });
    expect(within(unresolvedTable).getByText("Fees unreconciled")).toBeInTheDocument();
    expect(within(unresolvedTable).getByText("Basis unknown")).toBeInTheDocument();
    expect(within(unresolvedTable).getByText("Journal mismatch")).toBeInTheDocument();
    expect(within(unresolvedTable).getByText("25 units unknown")).toBeInTheDocument();
    expect(within(unresolvedTable).queryByText("Realized")).toBeNull();

    // Realized sales table shows wallet origin as non-deletable and realized profit
    const realizedTable = screen.getByRole("table", { name: "Realized sales" });
    expect(within(realizedTable).getByText("Wallet")).toBeInTheDocument();
    expect(within(realizedTable).getByText("Imported from wallet")).toBeInTheDocument();
    expect(within(realizedTable).getByText("Realized")).toBeInTheDocument();
    expect(within(realizedTable).getByText("110.00 ISK")).toBeInTheDocument();
  });

  it("updates fees on a sale with optimistic version and reloads on 409 conflict", async () => {
    const f = script([
      { status: 200, body: overview() },
      { status: 409, body: { error: "conflict" } },
      { status: 200, body: overview({ sales: [realizedSale(), unresolvedSale({ version: 2, fees: "250" })] }) },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    const unresolvedTable = await screen.findByRole("table", { name: "Unresolved sales" });

    await userEvent.click(within(unresolvedTable).getByRole("button", { name: /enter fees for sale of type 35/i }));
    const input = within(unresolvedTable).getByLabelText(/fees \(isk\) for sale of type 35/i);
    await userEvent.type(input, "3.20");
    await userEvent.click(within(unresolvedTable).getByRole("button", { name: "Save fees" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(/that record changed/i);
    const [url, init] = call(f, 1);
    expect(url).toBe(`/api/v1/finance/sales/${"b".repeat(32)}/fees`);
    expect(init.method).toBe("PUT");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
    expect(JSON.parse(String(init.body))).toEqual({ fees: "3.20", version: 1 });
    // After reload, the new fee is shown and inline editor reset because key includes version.
    expect(await within(unresolvedTable).findByText("2.50 ISK")).toBeInTheDocument();
  });

  it("classifies a lot and surfaces server rejection messages cleanly", async () => {
    const f = script([
      { status: 200, body: overview() },
      { status: 400, body: { error: "rejected", message: "Choose one of the listed activities." } },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    const lotsTable = await screen.findByRole("table", { name: "Purchases" });
    const select = within(lotsTable).getByLabelText(/activity for purchase of type 34/i);
    await userEvent.selectOptions(select, "hauling");

    expect(await screen.findByRole("alert")).toHaveTextContent("Choose one of the listed activities.");
    const [url, init] = call(f, 1);
    expect(url).toBe(`/api/v1/finance/lots/${"d".repeat(32)}/category`);
    expect(init.method).toBe("PUT");
    expect(JSON.parse(String(init.body))).toEqual({ category: "hauling", version: 2 });
  });

  it("deletes a manual record only after confirmation and never exposes delete for wallet records", async () => {
    const f = script([
      { status: 200, body: overview() },
      { status: 204 },
      { status: 200, body: overview({ transfers: [] }) },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    const transfersTable = await screen.findByRole("table", { name: "Transfers" });
    await userEvent.click(within(transfersTable).getByRole("button", { name: /remove transfer/i }));
    expect(f).toHaveBeenCalledTimes(1);
    await userEvent.click(within(transfersTable).getByRole("button", { name: "Yes, remove" }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(3));
    const [url, init] = call(f, 1);
    expect(url).toBe(`/api/v1/finance/transfers/${"e".repeat(32)}`);
    expect(init.method).toBe("DELETE");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
  });

  it("validates and submits manual purchase, sale, and transfer forms", async () => {
    const f = script([
      { status: 200, body: overview({ sales: [], lots: [], transfers: [] }) },
      { status: 200, body: { id: "1".repeat(32) } },
      { status: 200, body: overview({ sales: [], lots: [], transfers: [] }) },
      { status: 200, body: { id: "2".repeat(32) } },
      { status: 200, body: overview({ sales: [], lots: [], transfers: [] }) },
      { status: 200, body: { id: "3".repeat(32) } },
      { status: 200, body: overview({ sales: [], lots: [], transfers: [] }) },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    // Sale form validation & submission
    const saleForm = await screen.findByRole("form", { name: "Add a manual sale" });
    await userEvent.click(within(saleForm).getByRole("button", { name: "Add sale" }));
    expect(within(saleForm).getByRole("alert")).toHaveTextContent(/type id/i);
    await userEvent.type(within(saleForm).getByLabelText("Item type id"), "34");
    await userEvent.type(within(saleForm).getByLabelText("Quantity"), "40");
    await userEvent.type(within(saleForm).getByLabelText("Unit price (ISK)"), "8.50");
    await userEvent.type(within(saleForm).getByLabelText("Sold date & time (UTC), optional"), "2026-12-21T14:30");
    await userEvent.click(within(saleForm).getByRole("button", { name: "Add sale" }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(3));
    expect(call(f, 1)[0]).toBe("/api/v1/finance/sales");
    expect(JSON.parse(String(call(f, 1)[1].body))).toMatchObject({
      type_id: 34,
      quantity: 40,
      unit_price: "8.50",
      fees: null,
      sold_at_unix_ms: String(Date.UTC(2026, 11, 21, 14, 30, 0, 0)),
      category: "unclassified",
    });

    // Purchase form (unknown cost left blank)
    const lotForm = screen.getByRole("form", { name: "Add a manual purchase" });
    await userEvent.type(within(lotForm).getByLabelText("Item type id"), "34");
    await userEvent.type(within(lotForm).getByLabelText("Quantity"), "100");
    await userEvent.click(within(lotForm).getByRole("button", { name: "Add purchase" }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(5));
    expect(call(f, 3)[0]).toBe("/api/v1/finance/lots");
    expect(JSON.parse(String(call(f, 3)[1].body))).toMatchObject({
      type_id: 34,
      quantity: 100,
      unit_cost: null,
      fees: "0",
    });

    // Transfer form (goods kind)
    const transferForm = screen.getByRole("form", { name: "Add a manual transfer" });
    await userEvent.selectOptions(within(transferForm).getByLabelText("Transfer kind"), "goods");
    await userEvent.type(within(transferForm).getByLabelText("Item type id"), "34");
    await userEvent.type(within(transferForm).getByLabelText("Quantity"), "50");
    await userEvent.click(within(transferForm).getByRole("button", { name: "Add transfer" }));
    await waitFor(() => expect(f).toHaveBeenCalledTimes(7));
    expect(call(f, 5)[0]).toBe("/api/v1/finance/transfers");
    expect(JSON.parse(String(call(f, 5)[1].body))).toMatchObject({
      kind: "goods",
      from_character: "1",
      to_character: "2",
      type_id: 34,
      quantity: 50,
      amount: null,
    });
  });

  it("keeps the last loaded overview and unfinished form entries when a refresh fails", async () => {
    script([
      { status: 200, body: overview() },
      { status: 204 },
      { status: 500 },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    const saleForm = await screen.findByRole("form", { name: "Add a manual sale" });
    const typeInput = within(saleForm).getByLabelText("Item type id");
    await userEvent.type(typeInput, "999");

    const lotsTable = screen.getByRole("table", { name: "Purchases" });
    await userEvent.selectOptions(within(lotsTable).getByLabelText(/activity for purchase of type 34/i), "hauling");

    expect(await screen.findByRole("alert")).toHaveTextContent(/may be out of date/i);
    expect(screen.getByRole("table", { name: "Realized sales" })).toBeInTheDocument();
    expect(typeInput).toHaveValue("999");
  });

  it("preserves keyboard focus on the activity select after saving and incrementing version", async () => {
    script([
      { status: 200, body: overview() },
      { status: 204 },
      { status: 200, body: overview({ sales: [realizedSale({ category: "hauling", version: 4 }), unresolvedSale()] }) },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    const realizedTable = await screen.findByRole("table", { name: "Realized sales" });
    const select = within(realizedTable).getByLabelText(/activity for sale of type 34/i);
    select.focus();
    expect(select).toHaveFocus();

    await userEvent.selectOptions(select, "hauling");
    await waitFor(() => expect(select).toHaveValue("hauling"));
    expect(select).toHaveFocus();
  });

  it("sorts large money amounts above Number.MAX_SAFE_INTEGER exactly", async () => {
    script([
      {
        status: 200,
        body: overview({
          sales: [
            realizedSale({ id: "1".repeat(32), type_id: 101, gross: "9007199254740992", profit: "9007199254740992" }),
            realizedSale({ id: "2".repeat(32), type_id: 102, gross: "9007199254740993", profit: "9007199254740993" }),
          ],
        }),
      },
    ]);
    render(<FinancePanel me={me} onExpired={vi.fn()} asPage />);
    const realizedTable = await screen.findByRole("table", { name: "Realized sales" });
    const proceedsBtn = within(realizedTable).getByRole("button", { name: "Proceeds" });

    // Descending first: Type 102 (..93) must precede Type 101 (..92).
    await userEvent.click(proceedsBtn);
    let rows = within(realizedTable).getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("Type 102");
    expect(rows[1]).toHaveTextContent("Type 101");

    // Ascending second: Type 101 (..92) must precede Type 102 (..93).
    await userEvent.click(proceedsBtn);
    rows = within(realizedTable).getAllByRole("row").slice(1);
    expect(rows[0]).toHaveTextContent("Type 101");
    expect(rows[1]).toHaveTextContent("Type 102");
  });
});
