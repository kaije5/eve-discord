import { afterEach, describe, expect, it, vi } from "vitest";
import {
  acceptBuy,
  cancelTree,
  clearPick,
  createTree,
  fetchOpenTrips,
  fetchPlanning,
  fetchPlannerSettings,
  fetchTree,
  fetchTreeList,
  flipNode,
  previewTree,
  savePlannerSettings,
  setPick,
} from "./api";
import { openTrips, settings, summary, tree, TREE_ID } from "./fixtures/planner";

const reply = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status });
const stub = (...answers: Response[]) => {
  const f = vi.fn(async () => answers.length > 1 ? (answers.shift() as Response) : (answers[0] as Response));
  vi.stubGlobal("fetch", f);
  return f;
};
afterEach(() => vi.unstubAllGlobals());
const csrf = "c".repeat(64);

describe("the tree list", () => {
  it("validates headers and keeps the order the server gave", async () => {
    stub(reply(200, { trees: [summary(), summary({ id: "e".repeat(32), state: "cancelled" })] }));
    const r = await fetchTreeList();
    expect(r.kind).toBe("ok");
    if (r.kind === "ok") expect(r.trees.map((t) => t.state)).toEqual(["active", "cancelled"]);
  });
  it("answers off for 404, signed-out for 401 and unavailable for a malformed body", async () => {
    stub(reply(404));
    expect((await fetchTreeList()).kind).toBe("off");
    stub(reply(401));
    expect((await fetchTreeList()).kind).toBe("signed-out");
    stub(reply(200, { trees: [{ ...summary(), state: "weird" }] }));
    expect((await fetchTreeList()).kind).toBe("unavailable");
  });
});

describe("one tree", () => {
  it("validates a tree with unknown figures that carry no amount", async () => {
    stub(reply(200, tree()));
    const r = await fetchTree(TREE_ID);
    expect(r.kind).toBe("ok");
    if (r.kind === "ok") expect(r.tree.nodes[2]?.offers[0]?.buy).toMatchObject({ state: "unknown", total: null });
  });
  it("refuses a complete figure with no total, and an unknown one with a total, instead of showing a guess", async () => {
    const t = tree();
    t.nodes[0]!.build = { ...t.nodes[0]!.build, total: null };
    stub(reply(200, t));
    expect((await fetchTree(TREE_ID)).kind).toBe("unavailable");
    const u = tree();
    u.nodes[2]!.build = { ...u.nodes[2]!.build, total: "0" };
    stub(reply(200, u));
    expect((await fetchTree(TREE_ID)).kind).toBe("unavailable");
  });
  it("tells a tree that is gone from a module that is off", async () => {
    stub(reply(404, { error: "not_found" }));
    expect((await fetchTree(TREE_ID)).kind).toBe("not-found");
  });
  it("accepts a preview with no id and no version", async () => {
    const f = stub(reply(200, tree({ id: null, version: null })));
    const r = await previewTree({ root_type_id: 5000, units: 2, source: "manual", location_id: "1", build_all: true }, csrf);
    expect(r.kind).toBe("ok");
    const init = (f.mock.calls[0] as unknown as [string, RequestInit])[1];
    expect(init.method).toBe("POST");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe(csrf);
  });
});

describe("tree writes", () => {
  it("send the version the page saw and return the new tree", async () => {
    const f = stub(reply(200, tree()));
    await flipNode(TREE_ID, 34, 4, "build", csrf);
    await setPick(TREE_ID, 34, 4, "manual", "60008494", csrf);
    await clearPick(TREE_ID, 34, 4, csrf);
    await cancelTree(TREE_ID, 4, csrf);
    await createTree({ root_type_id: 5000, units: 2, source: "manual", location_id: "1" }, csrf);
    const calls = f.mock.calls as unknown as [string, RequestInit][];
    expect(calls.map(([u, i]) => `${i.method} ${u}`)).toEqual([
      `PUT /api/v1/planning/trees/${TREE_ID}/nodes/34/mode`,
      `PUT /api/v1/planning/trees/${TREE_ID}/nodes/34/pick`,
      `DELETE /api/v1/planning/trees/${TREE_ID}/nodes/34/pick?version=4`,
      `POST /api/v1/planning/trees/${TREE_ID}/cancel`,
      "POST /api/v1/planning/trees",
    ]);
    expect(JSON.parse(String(calls[0]![1].body))).toEqual({ version: 4, mode: "build" });
    expect(JSON.parse(String(calls[1]![1].body))).toEqual({ version: 4, source: "manual", location_id: "60008494" });
  });
  it("sends the trip, its version and an optional hold when accepting", async () => {
    const f = stub(reply(200, tree()));
    await acceptBuy(TREE_ID, 34, { trip: "t1", trip_version: 7, hold: "h1" }, csrf);
    await acceptBuy(TREE_ID, 34, { trip: "t1", trip_version: 7 }, csrf);
    const calls = f.mock.calls as unknown as [string, RequestInit][];
    expect(calls[0]![0]).toBe(`/api/v1/planning/trees/${TREE_ID}/nodes/34/accept`);
    expect(JSON.parse(String(calls[0]![1].body))).toEqual({ trip: "t1", trip_version: 7, hold: "h1" });
    expect(JSON.parse(String(calls[1]![1].body))).toEqual({ trip: "t1", trip_version: 7 });
  });
  it("names every refusal: coded 409s, a rejected sentence, a limit, expiry, not found", async () => {
    for (const code of ["conflict", "plan_started", "suggestions_off", "dispatch_paused"]) {
      stub(reply(409, { error: code }));
      expect(await cancelTree(TREE_ID, 4, csrf)).toEqual({ kind: "refused", code });
    }
    stub(reply(400, { error: "rejected", message: "That part is built, not bought." }));
    expect(await cancelTree(TREE_ID, 4, csrf)).toEqual({ kind: "rejected", message: "That part is built, not bought." });
    stub(reply(400, { error: "tree_limit", limit: "depth" }));
    expect(await cancelTree(TREE_ID, 4, csrf)).toEqual({ kind: "refused", code: "tree_limit", limit: "depth" });
    stub(reply(400, { error: "tree_cycle" }));
    expect(await cancelTree(TREE_ID, 4, csrf)).toEqual({ kind: "refused", code: "tree_cycle" });
    stub(reply(401, { error: "unauthenticated" }));
    expect((await cancelTree(TREE_ID, 4, csrf)).kind).toBe("expired");
    stub(reply(404, { error: "not_found" }));
    expect((await cancelTree(TREE_ID, 4, csrf)).kind).toBe("not-found");
    stub(reply(503, { error: "unavailable" }));
    expect((await cancelTree(TREE_ID, 4, csrf)).kind).toBe("failed");
    stub(reply(200, { nonsense: true }));
    expect((await cancelTree(TREE_ID, 4, csrf)).kind).toBe("failed");
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("offline")));
    expect((await cancelTree(TREE_ID, 4, csrf)).kind).toBe("failed");
  });
});

describe("open trips and settings", () => {
  it("reads the trips that take a return line", async () => {
    stub(reply(200, { trips: openTrips() }));
    const r = await fetchOpenTrips();
    expect(r.kind === "ok" && r.trips[0]?.holds[0]?.name).toBe("Cargo");
  });
  it("reads settings and saves all of them, a missing profile as null", async () => {
    stub(reply(200, settings()));
    const r = await fetchPlannerSettings();
    expect(r.kind === "ok" && r.settings.facility_profiles).toEqual(["Home station"]);
    const f = stub(reply(200, settings({ facility_profile: "Home station" })));
    const saved = await savePlannerSettings({ hubs: ["1"], valuation_hub: "1", hauling_rate: null, facility_profile: "Home station" }, csrf);
    expect(saved.kind).toBe("ok");
    const init = (f.mock.calls[0] as unknown as [string, RequestInit])[1];
    expect(init.method).toBe("PUT");
    expect(JSON.parse(String(init.body))).toEqual({ hubs: ["1"], valuation_hub: "1", hauling_rate: null, facility_profile: "Home station" });
  });
});

describe("the goal page still reads goals that build", () => {
  it("accepts the build policy and to_build on a line", async () => {
    const goal = {
      id: "g".repeat(32), name: "Build 5000", product_type_id: 5000, units: "2", state: "active", version: 1, plan_id: null,
      inputs_consumed: false, delivered_output: null, surplus_exportable: "0", exported: "0",
      lines: [{ line_no: 1, revision: 1, type_id: 5100, quantity: "2", policy: "build", received: "0", needed_now: "0", expected_locally: "0", still_to_buy: "0", to_build: "2", blocked: false }],
      suggestions: [], exceptions: [],
    };
    stub(reply(200, { suggestions_enabled: true, goals: [goal] }));
    const r = await fetchPlanning();
    expect(r.kind).toBe("ok");
    if (r.kind === "ok") expect(r.planning.goals[0]?.lines[0]).toMatchObject({ policy: "build", to_build: "2" });
  });
});
