import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProfitPage } from "./Profit";
import { stampUtc } from "./format";
import type { Me, ProfitList, ProfitSettings } from "./api";
import { detail, HUB_A, HUB_B, LABEL, list, NOW, profitNames, profitSettings, ranked, row, signed, unrankedRows, watchRow } from "./fixtures/profit";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [
    { id: "1", name: "Main Pilot", primary: true },
    { id: "2", name: "Alt Pilot", primary: false },
  ],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

type Reply = { status: number; body?: unknown };
interface World {
  list: Reply | ((url: URL) => Reply);
  settings: Reply;
  row: Reply | ((product: string) => Reply);
  names: Reply;
  search?: (url: URL) => Reply;
  writes: Record<string, Reply[]>;
  calls: { method: string; url: string; body: unknown; csrf: string | null }[];
}

const ok = (body: unknown): Reply => ({ status: 200, body });

/** A scripted server: reads answer from the world, a write answers the next reply queued for its route. */
function world(over: Partial<World> = {}): World {
  const w: World = {
    list: ok(list()),
    settings: ok(profitSettings()),
    row: ok(detail()),
    names: ok(profitNames()),
    writes: {},
    calls: [],
    ...over,
  };
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      const headers = (init?.headers ?? {}) as Record<string, string>;
      w.calls.push({ method, url, body: init?.body ? JSON.parse(String(init.body)) : undefined, csrf: headers["X-CSRF-Token"] ?? null });
      let r: Reply | undefined;
      if (method === "GET") {
        const u = new URL(url, "http://x");
        if (u.pathname === "/api/v1/planning/profit") r = typeof w.list === "function" ? w.list(u) : w.list;
        else if (u.pathname === "/api/v1/planning/profit/settings") r = w.settings;
        else if (/^\/api\/v1\/planning\/profit\/\d+$/.test(u.pathname)) {
          const product = u.pathname.split("/").pop() ?? "";
          r = typeof w.row === "function" ? w.row(product) : w.row;
        } else if (u.pathname === "/api/v1/planning/names/search") r = w.search?.(u);
        else if (u.pathname === "/api/v1/planning/names") r = w.names;
      } else {
        const key = `${method} ${url.replace(/\/\d+(?=\/seen$|$)/, "/:n")}`;
        r = w.writes[key]?.shift();
      }
      if (!r) throw new Error(`unexpected ${method} ${url}`);
      return new Response(r.body === undefined ? null : JSON.stringify(r.body), { status: r.status });
    }),
  );
  return w;
}
afterEach(() => vi.unstubAllGlobals());

const show = (props: Partial<Parameters<typeof ProfitPage>[0]> = {}) =>
  render(<ProfitPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} {...props} />);

const writes = (w: World) => w.calls.filter((c) => c.method !== "GET");
const group = async (name: string) => within(await screen.findByRole("list", { name }));
const rankedTable = async () => within(await screen.findByRole("table", { name: "Ranked products" }));
const productRow = async (name: string | RegExp) => within(await (await rankedTable()).findByRole("row", { name }));

describe("the ranked list", () => {
  it("shows every ranked product by name with exact ISK, in the order the server gave, with the unit on each figure", async () => {
    world();
    show();
    expect(await screen.findByRole("heading", { level: 1, name: "Profit finder" })).toBeInTheDocument();
    const table = await rankedTable();
    const rows = table.getAllByRole("row").slice(1);
    expect(rows).toHaveLength(2);
    expect(within(rows[0]!).getByText(/Synthetic Hull/)).toBeInTheDocument();
    expect(within(rows[1]!).getByText(/Synthetic Frame/)).toBeInTheDocument();
    const first = within(rows[0]!);
    expect(first.getByText("10,000.00 ISK")).toBeInTheDocument(); // invested
    expect(first.getByText("15,000.00 ISK")).toBeInTheDocument(); // net sale, instant
    expect(first.getByText("5,000.00 ISK")).toBeInTheDocument(); // batch profit
    expect(first.getByText("15,000.00 ISK/h")).toBeInTheDocument();
    expect(first.getByText("50.00 %")).toBeInTheDocument();
    expect(first.getByText("250.00 ISK/m³")).toBeInTheDocument();
    expect(first.getByText(/10 runs, 100 units/)).toBeInTheDocument();
  });

  it("names the character whose blueprint is used, with its ME and TE, and no bare ids for known names", async () => {
    world();
    show();
    const first = await productRow(/Synthetic Hull/);
    expect(first.getByText(/Main Pilot's blueprint, ME 10, TE 20/)).toBeInTheDocument();
    expect(screen.queryByText(/Item 5000/)).toBeNull();
    expect(first.getByText("(ID 5000)")).toBeInTheDocument();
  });

  it("marks the column the list is ranked by with aria-sort, and follows the objective", async () => {
    world({ list: ok(list({ objective: "margin" })) });
    show();
    const table = await rankedTable();
    expect(table.getByRole("columnheader", { name: "Margin" })).toHaveAttribute("aria-sort", "descending");
    expect(table.getByRole("columnheader", { name: "Profit per hour" })).not.toHaveAttribute("aria-sort", "descending");
  });

  it("puts the label on every row, ranked or not, and one banner above the list", async () => {
    world();
    show();
    await rankedTable();
    expect(await screen.findAllByText(LABEL)).toHaveLength(ranked().length + unrankedRows().length);
    const banner = screen.getByText(/Formulas not yet checked in game/);
    expect(banner).toBeInTheDocument();
    expect(banner.closest("[role=status]")).not.toBeNull();
  });

  it("drops the banner and the labels when the server says the formulas are checked", async () => {
    const checked = list({ formula: "checked", label: "", ranked: ranked().map((r) => ({ ...r, formula: "checked" as const, label: "" })), unranked: [] });
    world({ list: ok(checked) });
    show();
    await rankedTable();
    expect(screen.queryByText(/Formulas not yet checked/)).toBeNull();
    expect(screen.queryByText(LABEL)).toBeNull();
  });

  it("shows the listed price beside the instant sale, with its own profit and profit per hour", async () => {
    world();
    show();
    const first = await productRow(/Synthetic Hull/);
    expect(first.getByText(/Into buy orders at Jita IV - Moon 4/)).toBeInTheDocument();
    // 7,000.00 ISK over 1,200 s is 21,000.00 ISK an hour, floored.
    expect(first.getByText(/Listed at the lowest ask: 17,000.00 ISK, profit 7,000.00 ISK, 21,000.00 ISK\/h/)).toBeInTheDocument();
    expect(first.getByText(/assumes the order sells at this price; time to sell unknown/i)).toBeInTheDocument();
  });

  it("floors a listed hourly figure towards minus infinity, so a loss is never understated", async () => {
    const r = row({ other_profit: signed("-1"), seconds: "7200" });
    world({ list: ok(list({ ranked: [r], unranked: [] })) });
    show();
    const first = await productRow(/Synthetic Hull/);
    // -1 hundredth × 3600 / 7200 is -0.5 hundredths; floor is -1 hundredth, shown as −0.01 ISK/h.
    expect(first.getByText(/−0\.01 ISK\/h/)).toBeInTheDocument();
  });

  it("flips the main figure to the listed price when the basis is listed", async () => {
    const r = row({ sale: row().other_sale, other_sale: row().sale, profit: signed("700000"), other_profit: signed("500000") });
    world({ list: ok(list({ basis: "listed", ranked: [r], unranked: [] })) });
    show();
    const first = await productRow(/Synthetic Hull/);
    expect(first.getByText(/Listed at the lowest ask at Jita IV - Moon 4/)).toBeInTheDocument();
    expect(first.getByText(/Into buy orders: 15,000.00 ISK, profit 5,000.00 ISK/)).toBeInTheDocument();
  });

  it("writes data quality in words and flags an outlier price", async () => {
    world({ list: ok(list({ ranked: [row({ outlier: true })], unranked: [] })) });
    show();
    const first = await productRow(/Synthetic Hull/);
    expect(first.getByText("Complete")).toBeInTheDocument();
    expect(first.getByText(/far from the region average/i)).toBeInTheDocument();
  });

  it("says each row is evaluated alone and nothing adds up", async () => {
    world();
    show();
    await rankedTable();
    expect(screen.getByText(/each row is worked out on its own/i)).toBeInTheDocument();
  });
});

describe("rows that are not ranked", () => {
  it("names the unknown parts under Can't tell yet, shows profit before fees labelled, and never ranks it", async () => {
    world();
    show();
    const g = await group("Can't tell yet");
    const item = within(g.getByRole("listitem", { name: /Unpriced Gadget/ }));
    expect(item.getByText(/Materials: unknown/)).toBeInTheDocument();
    expect(item.getAllByText(/no price collected yet/).length).toBeGreaterThan(0);
    expect(item.getByText(/no fee rate/)).toBeInTheDocument();
    expect(item.getByText(/Profit before fees 6,000.00 ISK/)).toBeInTheDocument();
    expect(item.queryByText(/ISK\/h/)).toBeNull();
    const table = await rankedTable();
    expect(table.queryByText(/Unpriced Gadget/)).toBeNull();
  });

  it("greys a stale row with its age in words and leaves it out of the ranking", async () => {
    world();
    show();
    const g = await group("Stale");
    const item = g.getByRole("listitem", { name: /Old Price Widget/ });
    expect(item).toHaveClass("is-stale");
    expect(within(item).getByText(/Stale: prices seen 1 h 30 min ago, past the freshness limit/)).toBeInTheDocument();
  });

  it("shows the units a thin market absorbs under Partial", async () => {
    world();
    show();
    const g = await group("Partial");
    const item = within(g.getByRole("listitem", { name: /Thin Market Part/ }));
    expect(item.getByText(/The market takes 6 of 10 units/)).toBeInTheDocument();
    expect(item.getByText(/Priced part only: 3,000.00 ISK/)).toBeInTheDocument();
  });

  it("says waiting for first prices rather than a loss", async () => {
    world();
    show();
    const g = await group("Waiting for first prices");
    const item = within(g.getByRole("listitem", { name: /New Hub Item/ }));
    expect(item.getByText(/prices have not been collected yet/i)).toBeInTheDocument();
    expect(item.queryByText(/Loses/)).toBeNull();
  });

  it("writes a loss with a minus sign under Loses ISK", async () => {
    world();
    show();
    const g = await group("Loses ISK");
    const item = within(g.getByRole("listitem", { name: /Money Pit/ }));
    expect(item.getByText("−2,500.00 ISK")).toBeInTheDocument();
    expect(item.getByText("−7,500.00 ISK/h")).toBeInTheDocument();
  });

  it("names the filter that moved a row out of the ranking", async () => {
    world();
    show();
    const g = await group("Filtered out");
    expect(within(g.getByRole("listitem", { name: /Low Margin Rig/ })).getByText(/below your minimum margin/)).toBeInTheDocument();
  });

  it("names the limit behind every row that was not evaluated", async () => {
    world();
    show();
    const g = await group("Not evaluated");
    expect(within(g.getByRole("listitem", { name: /Market Limit Item/ })).getByText(/over the market limit of 600 markets/)).toBeInTheDocument();
    expect(within(g.getByRole("listitem", { name: /Product Limit Item/ })).getByText(/over the limit of 100 products/)).toBeInTheDocument();
  });

  it("shows the market budget in use", async () => {
    world();
    show();
    expect(await screen.findByText(/120 of 600 markets in use/)).toBeInTheDocument();
  });
});

describe("the watchlist (owner decision D1 b)", () => {
  const withWatch = () => world({ list: ok(list({ ranked: [...ranked(), watchRow()], unranked: [] })) });

  it("labels a watched item as not owned, with its assumed ME and TE, and offers no Build this", async () => {
    withWatch();
    show();
    const watched = await productRow(/Watched Cruiser/);
    expect(watched.getByText("Not owned")).toBeInTheDocument();
    expect(watched.getByText(/Blueprint not owned, cost of getting one not included/)).toBeInTheDocument();
    expect(watched.getByText(/Assumed ME 2, TE 4/)).toBeInTheDocument();
    expect(watched.queryByText("Build this")).toBeNull();
    expect(watched.queryByRole("link", { name: /Build this/ })).toBeNull();
  });

  it("says whose skills priced a watched item, and never calls them the owner's", async () => {
    withWatch();
    show();
    const watched = await productRow(/Watched Cruiser/);
    expect(watched.getByText(/Fees and job time borrowed from Alt Pilot's skills/)).toBeInTheDocument();
    expect(watched.queryByText(/Alt Pilot's blueprint/)).toBeNull();
    // An owned row names its owner's blueprint and borrows nothing.
    const owned = await productRow(/Synthetic Hull/);
    expect(owned.getByText(/Main Pilot's blueprint/)).toBeInTheDocument();
    expect(owned.queryByText(/borrowed from/)).toBeNull();
  });

  it("says plainly that no skills could be borrowed when no character was named", async () => {
    world({ list: ok(list({ ranked: [...ranked()], unranked: [watchRow({ borrowed_from_character_id: null, group: "cannot_tell", reasons: ["no_fee_rate"] })] })) });
    show();
    const item = within((await group("Can't tell yet")).getByRole("listitem", { name: /Watched Cruiser/ }));
    expect(item.getByText(/No character with skills to borrow, so fees stay unknown/)).toBeInTheDocument();
  });

  it("offers Build this only on an owned row, opening the build planner with the product and units", async () => {
    withWatch();
    show();
    const owned = await productRow(/Synthetic Hull/);
    const link = owned.getByRole("link", { name: "Build this: Synthetic Hull" });
    expect(link).toHaveAttribute("href", "/app/planning/build?product=5000&units=100");
  });

  it("lists watched items with their assumptions and removes one", async () => {
    const w = withWatch();
    w.writes["DELETE /api/v1/planning/profit/watch/:n"] = [ok({ watchlist: [], hidden: [7001] })];
    show();
    const panel = within(await screen.findByRole("region", { name: "Watchlist" }));
    const item = within(await panel.findByRole("listitem", { name: /Watched Cruiser/ }));
    expect(item.getByText(/Assumed ME 2, TE 4/)).toBeInTheDocument();
    await userEvent.click(item.getByRole("button", { name: "Stop watching Watched Cruiser" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "DELETE", url: "/api/v1/planning/profit/watch/6000", csrf: me.csrf_token });
  });

  it("adds an item with an assumed ME and TE, choosing it from the name search", async () => {
    const w = withWatch();
    w.search = () => ok({ hits: [{ id: "6100", name: "Other Cruiser" }] });
    w.writes["POST /api/v1/planning/profit/watch"] = [ok({ watchlist: [], hidden: [] })];
    show();
    const panel = within(await screen.findByRole("region", { name: "Watchlist" }));
    await userEvent.type(panel.getByRole("combobox", { name: "Item to watch" }), "Other");
    await userEvent.click(await screen.findByRole("option", { name: /Other Cruiser/ }));
    await userEvent.clear(panel.getByLabelText("Assumed ME"));
    await userEvent.type(panel.getByLabelText("Assumed ME"), "5");
    await userEvent.clear(panel.getByLabelText("Assumed TE"));
    await userEvent.type(panel.getByLabelText("Assumed TE"), "10");
    await userEvent.click(panel.getByRole("button", { name: "Watch item" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "POST", url: "/api/v1/planning/profit/watch", body: { product_id: 6100, assumed_me: 5, assumed_te: 10 } });
  });

  it("refuses an ME or TE out of range in the browser, before anything is sent", async () => {
    const w = withWatch();
    show();
    const panel = within(await screen.findByRole("region", { name: "Watchlist" }));
    await userEvent.type(panel.getByRole("combobox", { name: "Item to watch" }), "6100");
    await userEvent.clear(panel.getByLabelText("Assumed ME"));
    await userEvent.type(panel.getByLabelText("Assumed ME"), "11");
    await userEvent.click(panel.getByRole("button", { name: "Watch item" }));
    expect(await panel.findByText(/ME is a whole number from 0 to 10/)).toBeInTheDocument();
    expect(writes(w)).toHaveLength(0);
  });

  it("shows the server's words when it refuses the item, and the limit when the list is full", async () => {
    const w = withWatch();
    w.writes["POST /api/v1/planning/profit/watch"] = [
      { status: 400, body: { error: "invalid_watch", message: "That item has no manufacturing recipe." } },
      { status: 409, body: { error: "profit_limit" } },
    ];
    show();
    const panel = within(await screen.findByRole("region", { name: "Watchlist" }));
    await userEvent.type(panel.getByRole("combobox", { name: "Item to watch" }), "6100");
    await userEvent.click(panel.getByRole("button", { name: "Watch item" }));
    expect(await panel.findByText("That item has no manufacturing recipe.")).toBeInTheDocument();
    await userEvent.click(panel.getByRole("button", { name: "Watch item" }));
    expect(await panel.findByText(/at most 50 items/)).toBeInTheDocument();
  });

  it("changes the assumed ME and TE of a watched item by sending it again", async () => {
    const w = withWatch();
    w.writes["POST /api/v1/planning/profit/watch"] = [ok({ watchlist: [], hidden: [] })];
    show();
    const panel = within(await screen.findByRole("region", { name: "Watchlist" }));
    const item = within(await panel.findByRole("listitem", { name: /Watched Cruiser/ }));
    await userEvent.click(item.getByRole("button", { name: "Change assumptions for Watched Cruiser" }));
    const assumedMe = item.getByLabelText("Assumed ME");
    await userEvent.clear(assumedMe);
    await userEvent.type(assumedMe, "8");
    await userEvent.click(item.getByRole("button", { name: "Save assumptions for Watched Cruiser" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]?.body).toEqual({ product_id: 6000, assumed_me: 8, assumed_te: 4 });
  });
});

describe("dismiss, restore and hide", () => {
  it("dismisses a ranked row and reads the list again", async () => {
    const w = world();
    w.writes["POST /api/v1/planning/profit/dismissed"] = [ok({})];
    show();
    const first = await productRow(/Synthetic Hull/);
    await userEvent.click(first.getByRole("button", { name: "Dismiss Synthetic Hull" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "POST", body: { product_id: 5000 }, csrf: me.csrf_token });
    await waitFor(() => expect(w.calls.filter((c) => c.method === "GET" && c.url === "/api/v1/planning/profit").length).toBeGreaterThan(1));
  });

  it("keeps dismissed rows under their own heading and restores one", async () => {
    const w = world({ list: ok(list({ dismissed: [row({ product_id: 5300 })] })) });
    w.writes["DELETE /api/v1/planning/profit/dismissed/:n"] = [ok({})];
    show();
    await userEvent.click(await screen.findByText(/Dismissed \(1\)/));
    await userEvent.click(await screen.findByRole("button", { name: "Restore Synthetic Frame" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "DELETE", url: "/api/v1/planning/profit/dismissed/5300" });
  });

  it("explains that a dismissed row comes back when its evidence changes", async () => {
    world({ list: ok(list({ dismissed: [row({ product_id: 5300 })] })) });
    show();
    await userEvent.click(await screen.findByText(/Dismissed \(1\)/));
    expect(screen.getByText(/comes back on its own when the blueprint changes or the profit rises/i)).toBeInTheDocument();
  });

  it("hides the blueprint of an owned row, and not of a watched one", async () => {
    const w = world({ list: ok(list({ ranked: [...ranked(), watchRow()], unranked: [] })) });
    w.writes["POST /api/v1/planning/profit/hidden"] = [ok({ watchlist: [], hidden: [5001] })];
    show();
    const watched = await productRow(/Watched Cruiser/);
    expect(watched.queryByRole("button", { name: /Hide blueprint/ })).toBeNull();
    const owned = await productRow(/Synthetic Hull/);
    await userEvent.click(owned.getByRole("button", { name: "Hide blueprint for Synthetic Hull" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "POST", url: "/api/v1/planning/profit/hidden", body: { blueprint_id: 5001 } });
  });

  it("lists hidden blueprints and shows one again", async () => {
    const w = world();
    w.writes["DELETE /api/v1/planning/profit/hidden/:n"] = [ok({ watchlist: [], hidden: [] })];
    show();
    const panel = within(await screen.findByRole("region", { name: "Hidden blueprints" }));
    const item = within(await panel.findByRole("listitem", { name: /Synthetic Hull Blueprint/ }));
    await userEvent.click(item.getByRole("button", { name: "Show again: Synthetic Hull Blueprint" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "DELETE", url: "/api/v1/planning/profit/hidden/7001" });
  });

  it("says in words when the dismiss limit is reached", async () => {
    const w = world();
    w.writes["POST /api/v1/planning/profit/dismissed"] = [{ status: 409, body: { error: "profit_limit" } }];
    show();
    await userEvent.click((await productRow(/Synthetic Hull/)).getByRole("button", { name: "Dismiss Synthetic Hull" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/Restore one first/);
  });

  it("calls onExpired when a write finds the session gone", async () => {
    const w = world();
    w.writes["POST /api/v1/planning/profit/dismissed"] = [{ status: 401 }];
    const onExpired = vi.fn();
    show({ onExpired });
    await userEvent.click((await productRow(/Synthetic Hull/)).getByRole("button", { name: "Dismiss Synthetic Hull" }));
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });
});

describe("the objective and basis of this view", () => {
  it("asks again with the objective the pilot picked and leaves the saved settings alone", async () => {
    const seen: string[] = [];
    const w = world({
      list: (u) => {
        seen.push(u.search);
        return ok(list({ objective: (u.searchParams.get("objective") as ProfitList["objective"]) ?? "profit_per_hour" }));
      },
    });
    show();
    await rankedTable();
    await userEvent.selectOptions(screen.getByLabelText("Rank by"), "margin");
    await waitFor(() => expect(seen).toContain("?objective=margin"));
    expect((await rankedTable()).getByRole("columnheader", { name: "Margin" })).toHaveAttribute("aria-sort", "descending");
    await userEvent.selectOptions(screen.getByLabelText("Sale price"), "listed");
    await waitFor(() => expect(seen).toContain("?objective=margin&basis=listed"));
    expect(writes(w)).toHaveLength(0);
  });
});

describe("the row detail", () => {
  const open = async () => {
    await userEvent.click((await productRow(/Synthetic Hull/)).getByRole("button", { name: "Details: Synthetic Hull" }));
    return within(await screen.findByRole("dialog", { name: /Synthetic Hull/ }));
  };

  it("shows each material with where it comes from, named, with exact ISK", async () => {
    world();
    show();
    const d = await open();
    const mats = within(await d.findByRole("table", { name: "Materials" }));
    const tri = within(mats.getByRole("row", { name: /Tritanium/ }));
    expect(tri.getByText("900")).toBeInTheDocument();
    expect(tri.getByText("400")).toBeInTheDocument(); // from free stock
    expect(tri.getByText("400.00 ISK")).toBeInTheDocument(); // stock value
    expect(tri.getByText("3,600.00 ISK")).toBeInTheDocument(); // bought
    const part = within(mats.getByRole("row", { name: /Thin Market Part/ }));
    expect(part.getByText(/Could be built/)).toBeInTheDocument();
  });

  it("shows install cost, job time, fees and the character the rates come from", async () => {
    world();
    show();
    const d = await open();
    expect(await d.findByText(/Install cost 2,000.00 ISK/)).toBeInTheDocument();
    expect(d.getByText(/Job time 20 min/)).toBeInTheDocument();
    expect(d.getByText(/Fees 1,000.00 ISK/)).toBeInTheDocument();
    expect(d.getByText(/Fee rates and job time come from Main Pilot/)).toBeInTheDocument();
    expect(d.getByText(LABEL)).toBeInTheDocument();
  });

  it("lists every hub with its instant and listed result", async () => {
    world();
    show();
    const d = await open();
    const hubs = within(await d.findByRole("table", { name: "Sale by hub" }));
    const hek = within(hubs.getByRole("row", { name: /Hek VIII - Moon 12/ }));
    expect(hek.getByText("4,000.00 ISK")).toBeInTheDocument();
    expect(hek.getByText("6,500.00 ISK")).toBeInTheDocument();
  });

  it("shows the last realized sale of the item from finance, and says nothing when there is none", async () => {
    world();
    show();
    const d = await open();
    expect(await d.findByText(/50 units, profit 1,200.00 ISK, margin 13.33 %/)).toBeInTheDocument();
    expect(d.getByText(new RegExp(stampUtc(String(NOW - 172_800_000))))).toBeInTheDocument();
  });

  it("omits the realized line when finance has no resolved sale", async () => {
    world({ row: ok(detail({ realized: null })) });
    show();
    const d = await open();
    await d.findByRole("table", { name: "Materials" });
    expect(d.queryByText(/Last realized sale/)).toBeNull();
  });

  it("shows what changed since the pilot last looked, both figures in full", async () => {
    world();
    show();
    const d = await open();
    const since = within(await d.findByRole("region", { name: "Since you last looked" }));
    expect(since.getByText(/You last looked 1 h ago/)).toBeInTheDocument();
    expect(since.getByText(/Profit: 4,000.00 ISK then, 5,000.00 ISK now/)).toBeInTheDocument();
    expect(since.getByText(/Profit per hour: 12,000.00 ISK\/h then, 15,000.00 ISK\/h now/)).toBeInTheDocument();
  });

  it("says there is no earlier view the first time", async () => {
    world({ row: ok(detail({ last_seen: null })) });
    show();
    const d = await open();
    expect(await d.findByText(/No earlier view/)).toBeInTheDocument();
  });

  it("sends seen once after it rendered, with the token, and a read alone writes nothing", async () => {
    const w = world();
    w.writes["POST /api/v1/planning/profit/:n/seen"] = [ok({ recorded: true })];
    show();
    await rankedTable();
    expect(writes(w)).toHaveLength(0);
    await open();
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({ method: "POST", url: "/api/v1/planning/profit/5000/seen", csrf: me.csrf_token });
    await new Promise((r) => setTimeout(r, 20));
    expect(writes(w)).toHaveLength(1);
  });

  it("does not offer Build this for a watched item, and says why", async () => {
    world({ list: ok(list({ ranked: [watchRow()], unranked: [] })), row: ok(detail({ ...watchRow() })) });
    show();
    await userEvent.click((await productRow(/Watched Cruiser/)).getByRole("button", { name: "Details: Watched Cruiser" }));
    const d = within(await screen.findByRole("dialog", { name: /Watched Cruiser/ }));
    await d.findByRole("table", { name: "Materials" });
    expect(d.queryByRole("link", { name: /Build this/ })).toBeNull();
    expect(d.getByText(/Blueprint not owned, cost of getting one not included/)).toBeInTheDocument();
  });

  it("offers Build this, dismiss and hide blueprint inside the detail of an owned row", async () => {
    world();
    show();
    const d = await open();
    await d.findByRole("table", { name: "Materials" });
    expect(d.getByRole("link", { name: "Build this: Synthetic Hull" })).toHaveAttribute("href", "/app/planning/build?product=5000&units=100");
    expect(d.getByRole("button", { name: "Dismiss Synthetic Hull" })).toBeInTheDocument();
    expect(d.getByRole("button", { name: "Hide blueprint for Synthetic Hull" })).toBeInTheDocument();
  });

  it("says the row is gone when the server no longer knows it, and closes on Escape", async () => {
    world({ row: { status: 404, body: { error: "not_found" } } });
    show();
    const d = await open();
    expect(await d.findByText(/no longer in the list/)).toBeInTheDocument();
    await userEvent.keyboard("{Escape}");
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("says the detail could not be read and offers another try", async () => {
    world({ row: { status: 503 } });
    show();
    const d = await open();
    expect(await d.findByRole("alert")).toHaveTextContent(/could not be read/);
    expect(d.getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });
});

describe("the settings drawer", () => {
  const open = async () => {
    await userEvent.click(await screen.findByRole("button", { name: "Settings" }));
    return within(await screen.findByRole("dialog", { name: "Profit finder settings" }));
  };

  it("gives every option its information bubble", async () => {
    world();
    show();
    const d = await open();
    for (const label of ["ranking", "sale price", "batch runs", "trade hubs", "valuation hub", "build location", "facility profile", "minimum margin", "cap on ISK invested"]) {
      expect(await d.findByRole("button", { name: `About ${label}` })).toBeInTheDocument();
    }
  });

  it("shows the current values with names, not ids", async () => {
    world();
    show();
    const d = await open();
    expect(await d.findByLabelText("Rank by")).toHaveValue("profit_per_hour");
    expect(d.getByLabelText("Batch runs")).toHaveValue("10");
    expect(d.getByLabelText("Facility profile")).toHaveValue("Home station");
    expect(d.getByText("Jita IV - Moon 4")).toBeInTheDocument(); // the hub
    expect(d.getByRole("combobox", { name: "Valuation hub" })).toHaveValue("Jita IV - Moon 4");
    expect(d.getByRole("combobox", { name: "Build location" })).toHaveValue("Hek VIII - Moon 12");
  });

  it("saves with the version the page saw and sends money as exact hundredths", async () => {
    const w = world();
    const saved: ProfitSettings = profitSettings({ version: 4, min_margin_bp: 525, exposure_cap: "123456789" });
    w.writes["PUT /api/v1/planning/profit/settings"] = [ok(saved)];
    show();
    const d = await open();
    await d.findByLabelText("Rank by");
    await userEvent.selectOptions(d.getByLabelText("Rank by"), "margin");
    await userEvent.clear(d.getByLabelText("Batch runs"));
    await userEvent.type(d.getByLabelText("Batch runs"), "25");
    await userEvent.type(d.getByLabelText("Minimum margin (%)"), "5.25");
    await userEvent.type(d.getByLabelText("Cap on ISK invested"), "1,234,567.89");
    await userEvent.click(d.getByRole("button", { name: "Save settings" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]).toMatchObject({
      method: "PUT",
      url: "/api/v1/planning/profit/settings",
      csrf: me.csrf_token,
      body: {
        objective: "margin",
        basis: "instant",
        batch_runs: 25,
        hubs: [HUB_A],
        valuation_hub: HUB_A,
        build: { source: "manual", location_id: HUB_B },
        facility_profile: "Home station",
        min_margin_bp: 525,
        exposure_cap: "123456789",
        fee_character_id: null,
        version: 3,
      },
    });
    expect(await screen.findByText(/Settings saved/)).toBeInTheDocument();
  });

  it("chooses the character whose skills price items you do not own, and saves none as null", async () => {
    const w = world();
    w.writes["PUT /api/v1/planning/profit/settings"] = [ok(profitSettings({ version: 4, fee_character_id: "2" })), ok(profitSettings({ version: 5 }))];
    show();
    const d = await open();
    const pick = await d.findByLabelText("Character whose skills price items you do not own");
    expect(pick).toHaveValue("");
    expect(d.getByRole("option", { name: /Default: your build character/ })).toBeInTheDocument();
    await userEvent.selectOptions(pick, "2");
    await userEvent.click(d.getByRole("button", { name: "Save settings" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]?.body).toMatchObject({ fee_character_id: "2", version: 3 });
  });

  it("shows the saved choice and sends null when it is cleared", async () => {
    const w = world({ settings: ok(profitSettings({ fee_character_id: "2" })) });
    w.writes["PUT /api/v1/planning/profit/settings"] = [ok(profitSettings({ version: 4 }))];
    show();
    const d = await open();
    const pick = await d.findByLabelText("Character whose skills price items you do not own");
    expect(pick).toHaveValue("2");
    await userEvent.selectOptions(pick, "");
    await userEvent.click(d.getByRole("button", { name: "Save settings" }));
    await waitFor(() => expect(writes(w)).toHaveLength(1));
    expect(writes(w)[0]?.body).toMatchObject({ fee_character_id: null });
  });

  it("refuses bad numbers in the browser before sending", async () => {
    const w = world();
    show();
    const d = await open();
    await d.findByLabelText("Rank by");
    await userEvent.clear(d.getByLabelText("Batch runs"));
    await userEvent.type(d.getByLabelText("Batch runs"), "1001");
    await userEvent.click(d.getByRole("button", { name: "Save settings" }));
    expect(await d.findByText(/Batch runs is a whole number from 1 to 1,000/)).toBeInTheDocument();
    await userEvent.clear(d.getByLabelText("Batch runs"));
    await userEvent.type(d.getByLabelText("Batch runs"), "10");
    await userEvent.type(d.getByLabelText("Cap on ISK invested"), "12.345");
    await userEvent.click(d.getByRole("button", { name: "Save settings" }));
    expect(await d.findByText(/at most two decimals/)).toBeInTheDocument();
    expect(writes(w)).toHaveLength(0);
  });

  it("removes a hub from the list and adds no more than three", async () => {
    const w = world({ settings: ok(profitSettings({ hubs: [HUB_A, HUB_B, "60000004"] })) });
    show();
    const d = await open();
    expect(await d.findByText("Jita IV - Moon 4")).toBeInTheDocument();
    expect(d.queryByRole("combobox", { name: "Add a hub" })).toBeNull();
    expect(d.getByText(/Three hubs is the most/)).toBeInTheDocument();
    await userEvent.click(d.getByRole("button", { name: "Remove hub Jita IV - Moon 4" }));
    expect(d.getByRole("combobox", { name: "Add a hub" })).toBeInTheDocument();
    expect(writes(w)).toHaveLength(0);
  });

  it("explains a conflict in words, reloads the settings and keeps the drawer open", async () => {
    const w = world();
    w.writes["PUT /api/v1/planning/profit/settings"] = [{ status: 409, body: { error: "conflict" } }];
    show();
    const d = await open();
    await d.findByLabelText("Rank by");
    await userEvent.click(d.getByRole("button", { name: "Save settings" }));
    expect(await d.findByRole("alert")).toHaveTextContent(/changed here or in another window/);
    expect(screen.getByRole("dialog", { name: "Profit finder settings" })).toBeInTheDocument();
  });

  it("explains an unreadable settings answer and offers another try", async () => {
    world({ settings: { status: 503 } });
    show();
    const d = await open();
    expect(await d.findByRole("alert")).toHaveTextContent(/could not be read/);
    expect(d.getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });
});

describe("states", () => {
  it("asks for a hub when none is chosen yet and evaluates nothing", async () => {
    world({ list: ok(list({ configured: false, ranked: [], unranked: [] })) });
    show();
    expect(await screen.findByText(/Choose a trade hub in the settings/)).toBeInTheDocument();
    expect(screen.queryByRole("table", { name: "Ranked products" })).toBeNull();
    expect(screen.getByRole("button", { name: "Open settings" })).toBeInTheDocument();
  });

  it("says when no blueprint has been read yet", async () => {
    world({ list: ok(list({ ranked: [], unranked: [], dismissed: [] })) });
    show();
    expect(await screen.findByText(/No blueprints have been read yet/)).toBeInTheDocument();
  });

  it("says nothing is ranked yet when only unranked rows exist", async () => {
    world({ list: ok(list({ ranked: [] })) });
    show();
    expect(await screen.findByText(/Nothing is ranked yet/)).toBeInTheDocument();
    expect(await group("Can't tell yet")).toBeTruthy();
  });

  it("is switched off when the module answers not found", async () => {
    world({ list: { status: 404 } });
    show();
    expect(await screen.findByText(/Profit finder is switched off for this workspace/)).toBeInTheDocument();
  });

  it("names the failure and offers another try when the list cannot be read", async () => {
    world({ list: { status: 503 } });
    show();
    expect(await screen.findByRole("alert")).toHaveTextContent(/Profit finder is unavailable right now/);
    expect(screen.getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });

  it("refuses an answer that contradicts itself instead of showing a guess", async () => {
    const bad = list();
    bad.ranked[0]!.invested = { state: "complete", total: null, priced: null, unpriced: "0", fresh: true, reasons: [] };
    world({ list: ok(bad) });
    show();
    expect(await screen.findByRole("alert")).toHaveTextContent(/unavailable right now/);
  });

  it("asks the session to end when the list answers 401", async () => {
    world({ list: { status: 401 } });
    const onExpired = vi.fn();
    show({ onExpired });
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });

  it("falls back to 'Item N' when a name is unknown, with no error message", async () => {
    world({ names: { status: 503 } });
    show();
    const table = await rankedTable();
    expect(await table.findAllByText(/Item 5000/)).not.toHaveLength(0);
    expect(screen.queryByText(/could not read.*names/i)).toBeNull();
  });

  it("keeps the rows on screen and says so when a refresh fails", async () => {
    let calls = 0;
    const w = world({ list: () => (++calls === 1 ? ok(list()) : { status: 503 }) });
    w.writes["POST /api/v1/planning/profit/dismissed"] = [ok({})];
    show();
    await userEvent.click((await productRow(/Synthetic Hull/)).getByRole("button", { name: "Dismiss Synthetic Hull" }));
    expect(await screen.findByText(/latest read failed/i)).toBeInTheDocument();
    expect(await rankedTable()).toBeTruthy();
  });
});

describe("one read of the names", () => {
  it("asks for every item and hub the page shows, at most 100 ids a request", async () => {
    const w = world();
    show();
    await rankedTable();
    await screen.findByRole("region", { name: "Hidden blueprints" });
    await waitFor(() => expect(w.calls.some((c) => c.url.startsWith("/api/v1/planning/names?"))).toBe(true));
    const asks = w.calls.filter((c) => c.url.startsWith("/api/v1/planning/names?"));
    for (const a of asks) {
      const q = new URL(a.url, "http://x").searchParams;
      const n = ["types", "stations", "regions"].reduce((sum, k) => sum + (q.get(k)?.split(",").length ?? 0), 0);
      expect(n).toBeLessThanOrEqual(100);
    }
    const types = asks.flatMap((a) => (new URL(a.url, "http://x").searchParams.get("types") ?? "").split(","));
    expect(types).toContain("5000");
    expect(types).toContain("7001");
  });
});
