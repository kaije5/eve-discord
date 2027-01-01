import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { BuildPlannerPage, parseBuildPrefill } from "./BuildPlanner";
import type { Me, OpenTrip } from "./api";
import { HUB_A, HUB_B, NOW, node, offer, openTrips, summary, tree, TREE_ID, unknown } from "./fixtures/planner";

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
  list: Reply;
  tree: Reply;
  trips: Reply;
  names?: Reply;
  search?: (url: URL) => Reply;
  writes: Record<string, Reply[]>;
  calls: { method: string; url: string; body: unknown }[];
}

/** A scripted server: reads answer from the world, a write answers the next reply queued for its route. */
function world(over: Partial<World> = {}): World {
  const w: World = {
    list: { status: 200, body: { trees: [summary()] } },
    tree: { status: 200, body: tree() },
    trips: { status: 200, body: { trips: openTrips() } },
    writes: {},
    calls: [],
    ...over,
  };
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      w.calls.push({ method, url, body: init?.body ? JSON.parse(String(init.body)) : undefined });
      let r: Reply | undefined;
      if (method === "GET") {
        if (url === "/api/v1/planning/trees") r = w.list;
        else if (url === "/api/v1/planning/open-trips") r = w.trips;
        else if (url.startsWith("/api/v1/planning/names/search?")) r = w.search?.(new URL(url, "http://x"));
        else if (url.startsWith("/api/v1/planning/names?")) r = w.names;
        else if (url.startsWith("/api/v1/planning/trees/")) r = w.tree;
      } else {
        const key = `${method} ${url.replace(TREE_ID, ":t").replace(/\/nodes\/\d+/, "/nodes/:n").replace(/\?.*/, "")}`;
        r = w.writes[key]?.shift();
      }
      if (!r) throw new Error(`unexpected ${method} ${url}`);
      return new Response(r.body === undefined ? null : JSON.stringify(r.body), { status: r.status });
    }),
  );
  return w;
}
afterEach(() => vi.unstubAllGlobals());

const show = (props: Partial<Parameters<typeof BuildPlannerPage>[0]> = {}) =>
  render(<BuildPlannerPage me={me} onExpired={vi.fn()} headingRef={() => {}} now={() => NOW} {...props} />);

const nodeRow = (name: string) => screen.findByRole("listitem", { name });
const writeCalls = (w: World) => w.calls.filter((c) => c.method !== "GET");

describe("the tree page, loaded", () => {
  it("lists the trees and opens the newest one, with every part named and its mode in words", async () => {
    world({ list: { status: 200, body: { trees: [summary(), summary({ id: "e".repeat(32), state: "cancelled", root_type_id: 5100 })] } } });
    show();
    expect(await screen.findByRole("heading", { level: 1, name: "Build planner" })).toBeInTheDocument();
    const trees = await screen.findByRole("list", { name: "Your trees" });
    expect(within(trees).getAllByRole("listitem")).toHaveLength(2);
    expect(within(trees).getByText("Cancelled")).toBeInTheDocument();
    const hull = await nodeRow("Item 5000");
    expect(within(hull).getByText("Built")).toBeInTheDocument();
    expect(within(await nodeRow("Item 34")).getByText("Bought")).toBeInTheDocument();
  });

  it("shows build and buy figures side by side for the same part", async () => {
    world();
    show();
    const hull = await nodeRow("Item 5000");
    const build = within(hull).getByRole("region", { name: "Build cost of Item 5000" });
    const buy = within(hull).getByRole("region", { name: "Buy cost of Item 5000" });
    expect(within(build).getByText("1,200.50 ISK")).toBeInTheDocument();
    expect(within(build).getByText("Job time 20 min")).toBeInTheDocument();
    expect(within(build).getByText("Formula not yet checked in game")).toBeInTheDocument();
    expect(within(buy).getByText("1,300.00 ISK")).toBeInTheDocument();
    expect(within(buy).getByRole("columnheader", { name: "Hub" })).toBeInTheDocument();
  });

  it("marks cheaper only where the API says so, and says why a part is not ranked", async () => {
    world();
    show();
    const hull = await nodeRow("Item 5000");
    expect(within(hull).getByText("Cheaper to build")).toBeInTheDocument();
    const mineral = await nodeRow("Item 34");
    expect(within(mineral).queryByText(/Cheaper to/)).toBeNull();
    expect(within(mineral).getByText(/Not ranked/)).toBeInTheDocument();
    expect(screen.getAllByText(/Cheaper to/)).toHaveLength(1);
  });

  it("never marks cheaper from the figures itself when the API sends no mark", async () => {
    const t = tree();
    t.nodes[0]!.verdict = { mark: null, hub_id: null, blocks: [{ side: "buy", hub_id: HUB_B, why: "stale" }] };
    world({ tree: { status: 200, body: t } });
    show();
    const hull = await nodeRow("Item 5000");
    expect(within(hull).queryByText(/Cheaper to/)).toBeNull();
    expect(within(hull).getByText(/Not ranked/)).toBeInTheDocument();
    expect(within(hull).getByText(/Buy at hub 60008494 is stale/)).toBeInTheDocument();
  });

  it("shows unknown as unknown, with the reason, and never as zero or blank", async () => {
    world();
    show();
    const rare = await nodeRow("Item 5200");
    const build = within(rare).getByRole("region", { name: "Build cost of Item 5200" });
    expect(within(build).getByText("Unknown")).toBeInTheDocument();
    expect(within(build).getByText(/no recipe known/)).toBeInTheDocument();
    const buy = within(rare).getByRole("region", { name: "Buy cost of Item 5200" });
    expect(within(buy).getByText("No price data")).toBeInTheDocument();
    expect(within(buy).getByText(/no price collected yet/)).toBeInTheDocument();
    expect(rare.textContent).not.toMatch(/\b0\.00\b/);
  });

  it("shows a partial figure as a lower bound with the unpriced units", async () => {
    world();
    show();
    const mineral = await nodeRow("Item 34");
    expect(within(mineral).getByText(/At least 4\.00 ISK/)).toBeInTheDocument();
    expect(within(mineral).getByText(/3 units have no price/)).toBeInTheDocument();
  });

  it("greys a stale price and says why, with its age", async () => {
    world();
    show();
    const mineral = await nodeRow("Item 34");
    const stale = within(mineral).getByRole("row", { name: /60008494/ });
    expect(stale).toHaveClass("is-stale");
    expect(within(stale).getByText(/Stale: seen 1 h 30 min ago/)).toBeInTheDocument();
    expect(within(mineral).getByRole("row", { name: /60003760/ })).not.toHaveClass("is-stale");
  });

  it("shows where stock would come from, and that stock elsewhere is only advice", async () => {
    world();
    show();
    const mineral = await nodeRow("Item 34");
    expect(within(mineral).getByText("Counts as needed now")).toBeInTheDocument();
    expect(within(mineral).getByText(/Advice only: move it yourself/)).toBeInTheDocument();
    expect(within(mineral).getByText(/Still to buy 4/)).toBeInTheDocument();
  });

  it("says hauling is not counted when it is not", async () => {
    world();
    show();
    const mineral = await nodeRow("Item 34");
    expect(within(mineral).getAllByText("Hauling not counted").length).toBeGreaterThan(0);
  });
});

describe("states", () => {
  it("says so when there are no trees and still offers the form", async () => {
    world({ list: { status: 200, body: { trees: [] } } });
    show();
    expect(await screen.findByText("No build trees yet.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Preview" })).toBeInTheDocument();
  });

  it("says the module is off", async () => {
    world({ list: { status: 404 } });
    show();
    expect(await screen.findByText("Build planner is switched off for this workspace.")).toBeInTheDocument();
  });

  it("offers a retry when the list cannot be read", async () => {
    world({ list: { status: 503 } });
    show();
    expect(await screen.findByRole("alert")).toHaveTextContent("Build planner is unavailable right now. Nothing was changed.");
    expect(screen.getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });

  it("keeps the list when one tree cannot be read, and says which problem it is", async () => {
    world({ tree: { status: 503 } });
    show();
    expect(await screen.findByRole("list", { name: "Your trees" })).toBeInTheDocument();
    expect(await screen.findByText("This tree could not be read right now. Nothing was changed.")).toBeInTheDocument();
  });

  it("says a tree is gone when the server does not know it", async () => {
    world({ tree: { status: 404 } });
    show();
    expect(await screen.findByText("This tree no longer exists.")).toBeInTheDocument();
  });

  it("leaves the page when the session ended", async () => {
    world({ list: { status: 401 } });
    const onExpired = vi.fn();
    show({ onExpired });
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });

  it("shows a cancelled tree without any write control", async () => {
    world({ list: { status: 200, body: { trees: [summary({ state: "cancelled" })] } } });
    show();
    await nodeRow("Item 5000");
    expect(screen.getByText("This tree is cancelled. It is kept for reference and changes nothing.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Build this part|Buy this part|Add to trip|Use this stock|Cancel tree/ })).toBeNull();
  });
});

describe("changing a tree", () => {
  it("flips a part to build with the version the page saw and shows the answer", async () => {
    // The part must be buildable to offer the flip.
    const before = tree();
    before.nodes[1] = node({ ...before.nodes[1]!, buildable: true, reason: null });
    const after = tree({ version: 5 });
    after.nodes[1] = node({ ...before.nodes[1]!, mode: "build" });
    const w = world({ tree: { status: 200, body: before }, writes: { "PUT /api/v1/planning/trees/:t/nodes/:n/mode": [{ status: 200, body: after }] } });
    show();
    const mineral = await nodeRow("Item 34");
    await userEvent.click(within(mineral).getByRole("button", { name: "Build this part (Item 34)" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ method: "PUT", url: `/api/v1/planning/trees/${TREE_ID}/nodes/34/mode`, body: { version: 4, mode: "build" } });
    await waitFor(() => expect(within(screen.getByRole("listitem", { name: "Item 34" })).getByText("Built")).toBeInTheDocument());
  });

  it("offers no flip for a part that cannot be built, and says why", async () => {
    world();
    show();
    const rare = await nodeRow("Item 5200");
    expect(within(rare).queryByRole("button", { name: /Build this part/ })).toBeNull();
    expect(within(rare).getByText(/Cannot be built: no recipe known/)).toBeInTheDocument();
  });

  it("refuses to flip back to buy while the part's plan runs, in the server's words", async () => {
    const t = tree();
    t.nodes[1] = node({ ...t.nodes[1]!, mode: "build", buildable: true, reason: null, goal_id: "b".repeat(32) });
    const w = world({ tree: { status: 200, body: t }, writes: { "PUT /api/v1/planning/trees/:t/nodes/:n/mode": [{ status: 409, body: { error: "plan_started" } }] } });
    show();
    const mineral = await nodeRow("Item 34");
    await userEvent.click(within(mineral).getByRole("button", { name: "Buy this part instead (Item 34)" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("A plan for this part is already running in Industry. Finish or cancel it there first.");
    expect(writeCalls(w)).toHaveLength(1);
  });

  it("sets and clears a stock pick", async () => {
    const picked = tree({ version: 5 });
    picked.nodes[1]!.stock.picks[1]!.override = true;
    const w = world({
      writes: {
        "PUT /api/v1/planning/trees/:t/nodes/:n/pick": [{ status: 200, body: picked }],
        "DELETE /api/v1/planning/trees/:t/nodes/:n/pick": [{ status: 200, body: tree({ version: 6 }) }],
      },
    });
    show();
    const mineral = await nodeRow("Item 34");
    await userEvent.click(within(mineral).getByRole("button", { name: /Use this stock for Item 34 at location 60008494/ }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ method: "PUT", body: { version: 4, source: "manual", location_id: HUB_B } });
    await userEvent.click(await within(await nodeRow("Item 34")).findByRole("button", { name: "Use the automatic pick (Item 34)" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(2));
    expect(writeCalls(w)[1]).toMatchObject({ method: "DELETE", url: `/api/v1/planning/trees/${TREE_ID}/nodes/34/pick?version=5` });
  });

  it("cancels a tree in two steps", async () => {
    const w = world({ writes: { "POST /api/v1/planning/trees/:t/cancel": [{ status: 200, body: tree({ version: 5 }) }] } });
    show();
    await nodeRow("Item 5000");
    await userEvent.click(screen.getByRole("button", { name: "Cancel tree" }));
    expect(writeCalls(w)).toHaveLength(0);
    expect(screen.getByText(/Cancelling stops every goal of this tree and releases its market watch/)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Yes, cancel this tree" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ body: { version: 4 } });
  });

  it("reloads and says so on a version conflict", async () => {
    const t = tree();
    t.nodes[1] = node({ ...t.nodes[1]!, buildable: true, reason: null });
    const w = world({ tree: { status: 200, body: t }, writes: { "PUT /api/v1/planning/trees/:t/nodes/:n/mode": [{ status: 409, body: { error: "conflict" } }] } });
    show();
    await userEvent.click(within(await nodeRow("Item 34")).getByRole("button", { name: "Build this part (Item 34)" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("This tree changed here or in Discord. It is reloaded; check it and try again.");
    await waitFor(() => expect(w.calls.filter((c) => c.method === "GET" && c.url.includes(TREE_ID)).length).toBeGreaterThan(1));
  });
});

describe("the accept dialog", () => {
  const open = async () => {
    const mineral = await nodeRow("Item 34");
    await userEvent.click(within(mineral).getByRole("button", { name: /Add to trip: Item 34 at hub 60003760/ }));
    return screen.findByRole("dialog", { name: "Add Item 34 to a trip" });
  };

  it("shows what will be created before anything is written", async () => {
    const w = world();
    show();
    const dialog = await open();
    expect(within(dialog).getByText(/Buy 4 × Item 34/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Commits the shopping suggestion for 4 × Item 34/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Adds one return line of 4 × Item 34 to the trip Jita run/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Nothing is bought for you/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Repeating this adds no second line/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Price seen at hub 60003760: 6\.00 ISK/)).toBeInTheDocument();
    expect(writeCalls(w)).toHaveLength(0);
  });

  it("sends the trip and its version, closes, and says what was added", async () => {
    const w = world({ writes: { "POST /api/v1/planning/trees/:t/nodes/:n/accept": [{ status: 200, body: tree({ version: 5 }) }] } });
    show();
    const dialog = await open();
    await userEvent.click(within(dialog).getByRole("button", { name: "Add to trip" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ url: `/api/v1/planning/trees/${TREE_ID}/nodes/34/accept`, body: { trip: "t".repeat(32), trip_version: 7 } });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(await screen.findByText(/Added 4 × Item 34 to the trip Jita run/)).toBeInTheDocument();
  });

  it("sends the hold the pilot chose", async () => {
    const trips: OpenTrip[] = openTrips();
    trips[0]!.holds.push({ id: "h2", name: "Ore bay", capacity_micro_m3: "1000000", specialised: true, accepted: [34] });
    const w = world({ trips: { status: 200, body: { trips } }, writes: { "POST /api/v1/planning/trees/:t/nodes/:n/accept": [{ status: 200, body: tree() }] } });
    show();
    const dialog = await open();
    await userEvent.selectOptions(within(dialog).getByLabelText("Hold"), "h2");
    await userEvent.click(within(dialog).getByRole("button", { name: "Add to trip" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]?.body).toMatchObject({ hold: "h2" });
  });

  it("warns when the price is stale and says only the quantity goes on the trip", async () => {
    world();
    show();
    const mineral = await nodeRow("Item 34");
    await userEvent.click(within(mineral).getByRole("button", { name: /Add to trip: Item 34 at hub 60008494/ }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/Price is older than the freshness limit \(seen 1 h 30 min ago\)/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Only the quantity goes on the trip, not the price/)).toBeInTheDocument();
  });

  it.each([
    ["dispatch_paused", "Dispatch is switched off, so no line can be added to a trip."],
    ["suggestions_off", "Suggestions are switched off for this workspace."],
    ["conflict", "The trip or the tree changed here or in Discord. Both are reloaded; check them and confirm again."],
  ])("shows the refusal %s in its fixed words and keeps the dialog open", async (code, words) => {
    world({ writes: { "POST /api/v1/planning/trees/:t/nodes/:n/accept": [{ status: 409, body: { error: code } }] } });
    show();
    const dialog = await open();
    await userEvent.click(within(dialog).getByRole("button", { name: "Add to trip" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(words);
    expect(screen.getByRole("dialog")).toBeInTheDocument();
  });

  it("shows the server's own sentence when it rejects the line", async () => {
    world({ writes: { "POST /api/v1/planning/trees/:t/nodes/:n/accept": [{ status: 400, body: { error: "rejected", message: "That hold cannot take this item." } }] } });
    show();
    const dialog = await open();
    await userEvent.click(within(dialog).getByRole("button", { name: "Add to trip" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("That hold cannot take this item.");
  });

  it("can be repeated: a second confirm after a success changes nothing it did not already change", async () => {
    const w = world({
      writes: { "POST /api/v1/planning/trees/:t/nodes/:n/accept": [{ status: 200, body: tree({ version: 5 }) }, { status: 200, body: tree({ version: 6 }) }] },
    });
    show();
    for (let i = 0; i < 2; i++) {
      const dialog = await open();
      await userEvent.click(within(dialog).getByRole("button", { name: "Add to trip" }));
      await waitFor(() => expect(writeCalls(w)).toHaveLength(i + 1));
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    }
    expect(writeCalls(w).map((c) => c.body)).toEqual([
      { trip: "t".repeat(32), trip_version: 7 },
      { trip: "t".repeat(32), trip_version: 7 },
    ]);
  });

  it("closes on Escape and returns focus to the button that opened it", async () => {
    world();
    show();
    const opener = within(await nodeRow("Item 34")).getByRole("button", { name: /Add to trip: Item 34 at hub 60003760/ });
    await userEvent.click(opener);
    await screen.findByRole("dialog");
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(opener).toHaveFocus();
  });

  it("says there is no trip to add to, and offers no confirm", async () => {
    world({ trips: { status: 200, body: { trips: [] } } });
    show();
    const dialog = await open();
    expect(within(dialog).getByText(/You have no open trip that takes a return line/)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Add to trip" })).toBeDisabled();
  });

  it("offers an add only for a part to buy that still has units to buy", async () => {
    const t = tree();
    t.nodes[1]!.position = { received: "6", needed_now: "6", expected_locally: "0", still_to_buy: "0", to_build: "0" };
    world({ tree: { status: 200, body: t } });
    show();
    expect(within(await nodeRow("Item 34")).queryByRole("button", { name: /Add to trip/ })).toBeNull();
  });

  it("points at the trip a committed purchase is missing from", async () => {
    const t = tree();
    t.nodes[1]!.committed_not_on_trip = true;
    world({ tree: { status: 200, body: t } });
    show();
    expect(await screen.findByText("You committed to buy this, but no trip carries it. Add it to a trip again to finish.")).toBeInTheDocument();
  });
});

describe("settings the tree needs", () => {
  it("explains a missing facility profile and a missing hub, with the way to fix them", async () => {
    const t = tree();
    t.nodes[0]!.build = unknown("no_facility_profile");
    t.nodes[0]!.verdict = { mark: null, hub_id: null, blocks: [{ side: "build", hub_id: null, why: "unknown" }] };
    t.nodes[1]!.offers = [offer({ buy: unknown("no_hub"), freshness: "unavailable", observed_at_unix_ms: null })];
    world({ tree: { status: 200, body: t } });
    show();
    const fix = await screen.findByRole("region", { name: "Settings this tree needs" });
    expect(within(fix).getByText(/No facility profile is chosen/)).toBeInTheDocument();
    expect(within(fix).getByText(/No trade hub is set/)).toBeInTheDocument();
    const links = within(fix).getAllByRole("link", { name: "Open Build planner settings" });
    expect(links[0]).toHaveAttribute("href", "/app/settings");
  });

  it("shows no settings notice when nothing needs fixing", async () => {
    world();
    show();
    await nodeRow("Item 5000");
    expect(screen.queryByRole("region", { name: "Settings this tree needs" })).toBeNull();
  });
});

describe("planning a new tree", () => {
  const fill = async (units = "2", root = "5000") => {
    await userEvent.clear(screen.getByLabelText("Item"));
    await userEvent.type(screen.getByLabelText("Item"), root);
    await userEvent.clear(screen.getByLabelText("Units"));
    await userEvent.type(screen.getByLabelText("Units"), units);
    await userEvent.clear(screen.getByLabelText("Build location"));
    await userEvent.type(screen.getByLabelText("Build location"), HUB_A);
  };

  it("refuses numbers that are not whole and in range before asking the server", async () => {
    const w = world({ list: { status: 200, body: { trees: [] } } });
    show();
    await screen.findByText("No build trees yet.");
    await fill("0");
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(await screen.findByText("Units must be a whole number from 1 to 2,147,483,647.")).toBeInTheDocument();
    await fill("2", "abc");
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(await screen.findByText("Choose an item from the list, or type its type id.")).toBeInTheDocument();
    expect(writeCalls(w)).toHaveLength(0);
  });

  it("previews without saving, and says nothing was saved", async () => {
    const w = world({
      list: { status: 200, body: { trees: [] } },
      writes: { "POST /api/v1/planning/trees/preview": [{ status: 200, body: tree({ id: null, version: null }) }] },
    });
    show();
    await screen.findByText("No build trees yet.");
    await fill();
    await userEvent.selectOptions(screen.getByLabelText("Take stock from"), "character:2");
    await userEvent.click(screen.getByLabelText("Build every part you own a blueprint for"));
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(await screen.findByText("Preview: nothing is saved yet.")).toBeInTheDocument();
    expect(writeCalls(w)[0]).toMatchObject({ body: { root_type_id: 5000, units: 2, source: "character:2", location_id: HUB_A, build_all: true } });
    // A preview has no write controls on its parts.
    expect(screen.queryByRole("button", { name: /Add to trip|Build this part|Use this stock/ })).toBeNull();
  });

  it("creates the tree and opens it", async () => {
    const w = world({
      list: { status: 200, body: { trees: [] } },
      writes: { "POST /api/v1/planning/trees": [{ status: 201, body: tree() }] },
    });
    show();
    await screen.findByText("No build trees yet.");
    await fill();
    await userEvent.click(screen.getByRole("button", { name: "Create tree" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(await nodeRow("Item 5000")).toBeInTheDocument();
  });

  it.each([
    [{ status: 400, body: { error: "tree_limit", limit: "depth" } }, "This build is more than 8 levels deep. Build fewer parts or plan it in two trees."],
    [{ status: 400, body: { error: "tree_limit", limit: "build_nodes" } }, "This tree would build more than 30 parts. Build fewer parts yourself and buy the rest."],
    [{ status: 400, body: { error: "tree_cycle" } }, "These parts need each other, so there is no order to build them in."],
    [{ status: 400, body: { error: "rejected", message: "You already have 10 active trees." } }, "You already have 10 active trees."],
  ])("explains a refusal in words: %j", async (reply, words) => {
    world({ list: { status: 200, body: { trees: [] } }, writes: { "POST /api/v1/planning/trees": [reply] } });
    show();
    await screen.findByText("No build trees yet.");
    await fill();
    await userEvent.click(screen.getByRole("button", { name: "Create tree" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(words);
  });
});

// ---- names instead of bare ids ------------------------------------------------------------------

const NAMES = {
  types: { "5000": "Synthetic Hull", "34": "Tritanium", "5200": "Rare Part" },
  stations: { [HUB_A]: "Jita IV - Moon 4", [HUB_B]: "Hek VIII - Moon 12" },
  regions: {},
};
const named = (over: Partial<typeof NAMES> = {}): Reply => ({ status: 200, body: { ...NAMES, ...over } });

describe("names instead of bare ids", () => {
  it("asks once for every id on the page and shows each name with its id as secondary text", async () => {
    const w = world({ names: named() });
    show();
    const hull = await nodeRow("Synthetic Hull");
    expect(within(hull).getByRole("heading", { level: 3, name: /Synthetic Hull/ })).toHaveTextContent("5000");
    const mineral = await nodeRow("Tritanium");
    expect(within(mineral).getByRole("heading", { level: 3 })).toHaveTextContent("Tritanium");
    const reads = w.calls.filter((c) => c.url.startsWith("/api/v1/planning/names?"));
    expect(reads).toHaveLength(1);
    const q = new URL(reads[0]!.url, "http://x").searchParams;
    expect(q.get("types")!.split(",").sort()).toEqual(["34", "5000", "5200"]);
    expect(q.get("stations")!.split(",").sort()).toEqual([HUB_A, HUB_B]);
  });

  it("names hubs in the offer table, in the verdicts and on the add buttons", async () => {
    world({ names: named() });
    show();
    const mineral = await nodeRow("Tritanium");
    const hubs = within(mineral).getByRole("group", { name: "Hubs for Tritanium" });
    expect(within(hubs).getByText("Jita IV - Moon 4")).toBeInTheDocument();
    expect(within(hubs).getByText("Hek VIII - Moon 12")).toBeInTheDocument();
    expect(within(hubs).getAllByText(HUB_A, { exact: false }).length).toBeGreaterThan(0);
    expect(within(mineral).getByRole("button", { name: "Add to trip: Tritanium at Jita IV - Moon 4" })).toBeInTheDocument();
  });

  it("names the stock locations", async () => {
    world({ names: named() });
    show();
    const mineral = await nodeRow("Tritanium");
    const stock = within(mineral).getByRole("list", { name: "Stock for Tritanium" });
    expect(within(stock).getByText(/Main Pilot's stock at Jita IV - Moon 4/)).toBeInTheDocument();
    expect(within(stock).getByText(/Manual stock at Hek VIII - Moon 12/)).toBeInTheDocument();
    expect(within(mineral).getByRole("button", { name: "Use this stock for Tritanium at Hek VIII - Moon 12" })).toBeInTheDocument();
  });

  it("names the tree in the list, its heading and the open button", async () => {
    world({ names: named() });
    show();
    const list = await screen.findByRole("list", { name: "Your trees" });
    await within(list).findByText(/Synthetic Hull/);
    expect(await screen.findByRole("heading", { level: 2, name: /Synthetic Hull × 2/ })).toBeInTheDocument();
  });

  it("names the part, the trip and the hub in the accept dialog and in the confirmation", async () => {
    world({
      names: named(),
      writes: { "POST /api/v1/planning/trees/:t/nodes/:n/accept": [{ status: 200, body: tree() }] },
    });
    show();
    const mineral = await nodeRow("Tritanium");
    await userEvent.click(within(mineral).getByRole("button", { name: "Add to trip: Tritanium at Jita IV - Moon 4" }));
    const dialog = await screen.findByRole("dialog", { name: "Add Tritanium to a trip" });
    expect(within(dialog).getByText(/Price seen at Jita IV - Moon 4/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Buy 4 × Tritanium/)).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole("button", { name: "Add to trip" }));
    expect(await screen.findByText(/Added 4 × Tritanium to the trip Jita run/)).toBeInTheDocument();
  });

  it("falls back to the id, never blank, for a name the catalog does not know", async () => {
    world({ names: named({ types: { ...NAMES.types, "34": null } as never, stations: { [HUB_A]: "Jita IV - Moon 4", [HUB_B]: null } as never }) });
    show();
    const mineral = await nodeRow("Item 34");
    expect(within(mineral).getByRole("heading", { level: 3 })).toHaveTextContent("Item 34");
    const hubs = within(mineral).getByRole("group", { name: "Hubs for Item 34" });
    expect(within(hubs).getByText(`Hub ${HUB_B}`)).toBeInTheDocument();
    expect(await within(hubs).findByText("Jita IV - Moon 4")).toBeInTheDocument();
    const stock = within(mineral).getByRole("list", { name: "Stock for Item 34" });
    expect(within(stock).getByText(new RegExp(`Manual stock at location ${HUB_B}`))).toBeInTheDocument();
  });

  it("falls back to ids everywhere when the names cannot be read, and the page still works", async () => {
    world({ names: { status: 503, body: { error: "unavailable" } } });
    show();
    expect(await nodeRow("Item 5000")).toBeInTheDocument();
    expect(await nodeRow("Item 34")).toBeInTheDocument();
    expect(screen.getAllByText(`Hub ${HUB_A}`).length).toBeGreaterThan(0);
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

describe("the item and build location boxes", () => {
  const search = (hits: Record<string, { id: string; name: string }[]>) => (u: URL): Reply => ({
    status: 200,
    body: { hits: hits[u.searchParams.get("kind") + ":" + u.searchParams.get("q")] ?? [] },
  });
  const STATIONS = [
    { id: HUB_A, name: "Jita IV - Moon 4" },
    { id: HUB_B, name: "Hek VIII - Moon 12" },
  ];

  it("is a combobox that lists matches, moves with the arrows and picks one with Enter", async () => {
    const w = world({ list: { status: 200, body: { trees: [] } }, search: search({ "station:hek": STATIONS.slice(1) }), writes: { "POST /api/v1/planning/trees/preview": [{ status: 200, body: tree({ id: null, version: null }) }] } });
    show();
    await screen.findByText("No build trees yet.");
    const box = screen.getByRole("combobox", { name: "Build location" });
    expect(box).toHaveAttribute("aria-expanded", "false");
    await userEvent.type(box, "hek");
    const list = await screen.findByRole("listbox", { name: "Build location" });
    expect(box).toHaveAttribute("aria-expanded", "true");
    const options = within(list).getAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual([`Hek VIII - Moon 12 ${HUB_B}`]);
    await userEvent.keyboard("{ArrowDown}");
    expect(box).toHaveAttribute("aria-activedescendant", options[0]!.id);
    await userEvent.keyboard("{Enter}");
    expect(box).toHaveValue("Hek VIII - Moon 12");
    expect(screen.queryByRole("listbox")).toBeNull();
    await userEvent.clear(screen.getByLabelText("Item"));
    await userEvent.type(screen.getByLabelText("Item"), "5000");
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ body: { root_type_id: 5000, location_id: HUB_B } });
  });

  it("picks with a click, and Escape closes the list without choosing", async () => {
    world({ list: { status: 200, body: { trees: [] } }, search: search({ "station:j": STATIONS.slice(0, 1) }) });
    show();
    await screen.findByText("No build trees yet.");
    const box = screen.getByRole("combobox", { name: "Build location" });
    await userEvent.type(box, "j");
    await screen.findByRole("listbox");
    await userEvent.keyboard("{Escape}");
    expect(screen.queryByRole("listbox")).toBeNull();
    expect(box).toHaveValue("j");
    await userEvent.type(box, "{ArrowDown}");
    await userEvent.click(await screen.findByRole("option", { name: /Jita IV - Moon 4/ }));
    expect(box).toHaveValue("Jita IV - Moon 4");
  });

  it("says when nothing matches, and still lets a pilot use a structure id they type", async () => {
    const w = world({ list: { status: 200, body: { trees: [] } }, search: search({}), writes: { "POST /api/v1/planning/trees/preview": [{ status: 200, body: tree({ id: null, version: null }) }] } });
    show();
    await screen.findByText("No build trees yet.");
    const box = screen.getByRole("combobox", { name: "Build location" });
    await userEvent.type(box, "1022734985679");
    const list = await screen.findByRole("listbox", { name: "Build location" });
    expect(screen.getByText("No station by that name. Stations are named system then owner, like Jita - Caldari Navy Assembly Plant. For a structure, type its id.")).toBeInTheDocument();
    await userEvent.click(within(list).getByRole("option", { name: "Use location id 1022734985679" }));
    await userEvent.clear(screen.getByLabelText("Item"));
    await userEvent.type(screen.getByLabelText("Item"), "5000");
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ body: { location_id: "1022734985679" } });
  });

  it("asks the pilot to choose when the text is neither a pick nor an id", async () => {
    const w = world({ list: { status: 200, body: { trees: [] } }, search: search({}) });
    show();
    await screen.findByText("No build trees yet.");
    await userEvent.type(screen.getByLabelText("Item"), "5000");
    await userEvent.type(screen.getByRole("combobox", { name: "Build location" }), "somewhere");
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    expect(await screen.findByText("Choose a build location from the list, or type its id.")).toBeInTheDocument();
    expect(writeCalls(w)).toHaveLength(0);
  });

  it("says the search is unavailable instead of showing an empty list as an answer", async () => {
    world({ list: { status: 200, body: { trees: [] } }, search: () => ({ status: 503, body: { error: "unavailable" } }) });
    show();
    await screen.findByText("No build trees yet.");
    await userEvent.type(screen.getByRole("combobox", { name: "Build location" }), "jita");
    expect(await screen.findByText("The search could not be read right now. You can still type an id.")).toBeInTheDocument();
  });

  it("searches items by name for the product", async () => {
    const w = world({
      list: { status: 200, body: { trees: [] } },
      search: search({ "type:hull": [{ id: "5000", name: "Synthetic Hull" }], "station:jita": STATIONS.slice(0, 1) }),
      writes: { "POST /api/v1/planning/trees/preview": [{ status: 200, body: tree({ id: null, version: null }) }] },
    });
    show();
    await screen.findByText("No build trees yet.");
    await userEvent.type(screen.getByRole("combobox", { name: "Item" }), "hull");
    await userEvent.click(await screen.findByRole("option", { name: /Synthetic Hull/ }));
    await userEvent.type(screen.getByRole("combobox", { name: "Build location" }), "jita");
    await userEvent.click(await screen.findByRole("option", { name: /Jita IV - Moon 4/ }));
    await userEvent.click(screen.getByRole("button", { name: "Preview" }));
    await waitFor(() => expect(writeCalls(w)).toHaveLength(1));
    expect(writeCalls(w)[0]).toMatchObject({ body: { root_type_id: 5000, location_id: HUB_A } });
  });
});

describe("the product and units handed over by the profit finder", () => {
  it("reads whole numbers in range and nothing else", () => {
    expect(parseBuildPrefill("?product=5000&units=100")).toEqual({ product: 5000, units: 100 });
    expect(parseBuildPrefill("product=5000&units=2147483647")).toEqual({ product: 5000, units: 2147483647 });
    expect(parseBuildPrefill("?product=5000")).toBeNull();
    expect(parseBuildPrefill("?units=5")).toBeNull();
    expect(parseBuildPrefill("?product=0&units=5")).toBeNull();
    expect(parseBuildPrefill("?product=5000&units=0")).toBeNull();
    expect(parseBuildPrefill("?product=5000&units=2147483648")).toBeNull();
    expect(parseBuildPrefill("?product=4294967296&units=5")).toBeNull();
    expect(parseBuildPrefill("?product=50.5&units=5")).toBeNull();
    expect(parseBuildPrefill("?product=abc&units=5")).toBeNull();
    expect(parseBuildPrefill("?product=-5&units=5")).toBeNull();
    expect(parseBuildPrefill("")).toBeNull();
  });

  it("fills the form with the product and units, shows the catalog name and creates nothing", async () => {
    const w = world({ list: { status: 200, body: { trees: [] } }, names: { status: 200, body: { types: { "5000": "Synthetic Hull" }, stations: {}, regions: {} } } });
    show({ prefill: { product: 5000, units: 100 } });
    expect(await screen.findByText(/Filled in from the profit finder/)).toBeInTheDocument();
    expect(await screen.findByRole("combobox", { name: "Item" })).toHaveValue("Synthetic Hull");
    expect(screen.getByLabelText("Units")).toHaveValue("100");
    expect(writeCalls(w)).toHaveLength(0);
  });

  it("keeps the plain id in the box when the name is unknown", async () => {
    world({ list: { status: 200, body: { trees: [] } }, names: { status: 503 } });
    show({ prefill: { product: 5000, units: 7 } });
    expect(await screen.findByRole("combobox", { name: "Item" })).toHaveValue("5000");
    expect(screen.getByLabelText("Units")).toHaveValue("7");
  });

  it("shows no notice and an empty form without a prefill", async () => {
    world({ list: { status: 200, body: { trees: [] } } });
    show();
    expect(await screen.findByRole("combobox", { name: "Item" })).toHaveValue("");
    expect(screen.queryByText(/Filled in from the profit finder/)).toBeNull();
  });
});
